// Package translate implements cross-hash object conversion (SHA-1 <-> SHA-256),
// bidirectional mapping table seams, the loose-object-idx wire codec
// ([ParseLooseObjectIdx], [FormatLooseObjectIdx]), translating object readers
// and stores, and dual-format commit and tag signing.
//
// [TranslatingReader] and [TranslatingStore] implement [object.StoreUnwrapper]
// alongside [object.CapabilityInterceptor]. Unwrapping preserves orthogonal
// backend capabilities such as physical verification ([object.PhysicalVerifier])
// and object age queries, while interception scopes [pack.StoredEntrySource] to
// the store's native hash format—preserving raw delta reuse during native
// repacks while blocking cross-hash raw pack-entry reuse that would emit
// untranslated bytes.
package translate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
)

type (
	// LookupFunc maps srcID into dstFormat during cross-hash object conversion.
	LookupFunc func(ctx context.Context, srcID object.ID, dstFormat object.Format) (object.ID, error)
	// UnknownCommitHeaderFunc optionally rewrites an unknown commit header during cross-hash conversion.
	UnknownCommitHeaderFunc func(ctx context.Context, line, continuation []byte, srcFormat, dstFormat object.Format, lookup LookupFunc) ([]byte, error)
	// ConvertOptions configures signature formats and unknown-header handling for [ConvertObjectWithOptions].
	ConvertOptions struct {
		Formats             []signature.Format
		UnknownCommitHeader UnknownCommitHeaderFunc
	}
	// ConvertResult holds the converted object kind, raw payload bytes, and derived ID in dstFormat.
	ConvertResult struct {
		Kind    object.Kind
		Content []byte
		ID      object.ID
	}
)

// DefaultConvertOptions returns standard [ConvertOptions].
func DefaultConvertOptions() ConvertOptions {
	return ConvertOptions{}
}

func must(ok bool) {
	if !ok {
		panic("translate: nil or invalid argument is misuse")
	}
}
func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func errIf(c bool, e error) error { return pick(c, e, nil) }

// ConvertObject converts an object payload of kind from srcFormat to dstFormat using lookup and optional signature formats.
func ConvertObject(ctx context.Context, kind object.Kind, content []byte, srcFormat, dstFormat object.Format, lookup LookupFunc, formats ...signature.Format) (ConvertResult, error) {
	return ConvertObjectWithOptions(ctx, kind, content, srcFormat, dstFormat, lookup, ConvertOptions{Formats: formats})
}

// ConvertObjectWithOptions converts an object payload of kind from srcFormat to dstFormat under opts.
func ConvertObjectWithOptions(ctx context.Context, kind object.Kind, content []byte, srcFormat, dstFormat object.Format, lookup LookupFunc, opts ConvertOptions) (ConvertResult, error) {
	return convertObject(ctx, kind, content, srcFormat, dstFormat, lookup, opts)
}

func convertObject(ctx context.Context, kind object.Kind, content []byte, srcFormat, dstFormat object.Format, lookup LookupFunc, opts ConvertOptions) (ConvertResult, error) {
	must(ctx != nil)
	if err := cmp.Or(checkFormat(srcFormat), checkFormat(dstFormat), object.ValidateKind(kind), signature.ValidateFormats(opts.Formats...), ctx.Err()); err != nil {
		return ConvertResult{}, err
	}
	converted := bytes.Clone(content)
	var err error
	if srcFormat != dstFormat && kind != object.KindBlob {
		switch kind {
		case object.KindTree:
			converted, err = convertTreeBytes(ctx, content, srcFormat, dstFormat, lookup)
		case object.KindCommit:
			converted, err = convertCommitBytes(ctx, content, srcFormat, dstFormat, lookup, opts)
		case object.KindTag:
			converted, err = convertTagBytes(ctx, content, srcFormat, dstFormat, lookup, opts.Formats...)
		}
		if err != nil {
			return ConvertResult{}, err
		}
	}
	id, err := object.HashObject(ctx, dstFormat, kind, int64(len(converted)), bytes.NewReader(converted))
	return ConvertResult{Kind: kind, Content: converted, ID: id}, err
}
func mapEmbeddedID(ctx context.Context, srcID object.ID, dstFormat object.Format, lookup LookupFunc) (object.ID, error) {
	if srcID.IsNull() {
		return dstFormat.NullID()
	}
	if err := ctx.Err(); err != nil || lookup == nil {
		return object.ID{}, cmp.Or(err, error(&UnmappedIDError{ID: srcID, TargetFormat: dstFormat}))
	}
	mapped, err := lookup(ctx, srcID, dstFormat)
	if err != nil || !mapped.IsSet() {
		return object.ID{}, cmp.Or(AttachUnmappedErrorInfo(srcID, dstFormat, err), error(&UnmappedIDError{ID: srcID, TargetFormat: dstFormat}))
	}
	return mapped, checkIDFormat(mapped, dstFormat)
}
func convertTreeBytes(ctx context.Context, content []byte, srcFormat, dstFormat object.Format, lookup LookupFunc) ([]byte, error) {
	srcRawSize := srcFormat.RawSize()
	var out bytes.Buffer
	out.Grow(len(content) + len(content)/24*max(dstFormat.RawSize()-srcRawSize, 0))
	var rawID [object.SHA256RawSize]byte
	for offset := 0; offset < len(content); {
		recOffset := uint64(offset)
		beforeNul, afterNul, hasNul := bytes.Cut(content[offset:], []byte{0})
		modeBytes, nameBytes, hasSpace := bytes.Cut(beforeNul, []byte{' '})
		if !hasNul || !hasSpace || len(modeBytes) == 0 || len(nameBytes) == 0 || len(afterNul) < srcRawSize || slices.ContainsFunc(modeBytes, func(b byte) bool { return b < '0' || b > '7' }) {
			return nil, untranslatableAt(object.KindTree, recOffset, "undecodable tree entry framing")
		}
		srcID, _ := object.IDFromRawBytes(srcFormat, afterNul[:srcRawSize])
		mappedID, err := mapEmbeddedID(ctx, srcID, dstFormat, lookup)
		if err != nil {
			return nil, err
		}
		out.Write(modeBytes)
		out.WriteByte(' ')
		out.Write(nameBytes)
		out.WriteByte(0)
		out.Write(mappedID.AppendRawBytes(rawID[:0]))
		offset = len(content) - len(afterNul) + srcRawSize
	}
	return out.Bytes(), nil
}
func convertCommitBytes(ctx context.Context, content []byte, srcFormat, dstFormat object.Format, lookup LookupFunc, opts ConvertOptions) ([]byte, error) {
	srcHexSize := srcFormat.HexSize()
	var out bytes.Buffer
	out.Grow(len(content) + 64)
	var rawID [object.SHA256RawSize]byte
	var hexID [object.SHA256HexSize]byte
	pos := 0
	readCont := func(strip int, reason string) ([]byte, error) {
		if pos >= len(content) || content[pos] != ' ' {
			return nil, nil
		}
		var buf bytes.Buffer
		for pos < len(content) && content[pos] == ' ' {
			cLine, cAfter, ok := bytes.Cut(content[pos:], []byte{'\n'})
			if !ok {
				return nil, untranslatableAt(object.KindCommit, uint64(pos), reason)
			}
			buf.Write(content[pos+strip : pos+len(cLine)+1])
			pos = len(content) - len(cAfter)
		}
		return buf.Bytes(), nil
	}
	for pos < len(content) && content[pos] != '\n' {
		lineOffset := uint64(pos)
		line, after, hasNL := bytes.Cut(content[pos:], []byte{'\n'})
		if !hasNL {
			return nil, untranslatableAt(object.KindCommit, lineOffset, "commit header line missing LF")
		}
		pos = len(content) - len(after)
		switch {
		case bytes.HasPrefix(line, []byte("tree ")), bytes.HasPrefix(line, []byte("parent ")):
			prefix := pick(line[0] == 'p', "parent ", "tree ")
			if len(line)-len(prefix) != srcHexSize {
				return nil, untranslatableAt(object.KindCommit, lineOffset, "malformed commit header id width")
			}
			srcID, err := object.ParseIDBytes(srcFormat, line[len(prefix):])
			if err != nil {
				return nil, untranslatableAt(object.KindCommit, lineOffset, "invalid hexadecimal commit header id")
			}
			dstID, err := mapEmbeddedID(ctx, srcID, dstFormat, lookup)
			if err != nil {
				return nil, err
			}
			out.WriteString(prefix)
			out.Write(hex.AppendEncode(hexID[:0], dstID.AppendRawBytes(rawID[:0])))
			out.WriteByte('\n')
		case bytes.HasPrefix(line, []byte("author ")), bytes.HasPrefix(line, []byte("committer ")), bytes.HasPrefix(line, []byte("encoding ")), bytes.HasPrefix(line, []byte("gpgsig")):
			out.Write(line)
			out.WriteByte('\n')
		case bytes.HasPrefix(line, []byte("mergetag ")):
			cont, err := readCont(1, "mergetag continuation missing LF")
			if err != nil {
				return nil, err
			}
			convTag, err := convertTagBytes(ctx, slices.Concat(line[9:], []byte{'\n'}, cont), srcFormat, dstFormat, lookup, opts.Formats...)
			if err != nil {
				var ut *UntranslatableObjectError
				if errors.As(err, &ut) {
					return nil, untranslatableAt(object.KindCommit, lineOffset+ut.Offset, "untranslatable mergetag: "+ut.Reason)
				}
				return nil, err
			}
			out.WriteString("mergetag")
			for _, ln := range bytes.SplitAfter(convTag, []byte("\n")) {
				if len(ln) > 0 || len(convTag) == 0 {
					out.Write(append([]byte{' '}, ln...))
					if !bytes.HasSuffix(ln, []byte("\n")) {
						out.WriteByte('\n')
					}
				}
			}
			continue
		default:
			if opts.UnknownCommitHeader != nil && len(line) > 0 && line[0] != ' ' && bytes.Contains(line, []byte{' '}) {
				cont, err := readCont(0, "commit header continuation missing LF")
				if err != nil {
					return nil, err
				}
				rewritten, err := opts.UnknownCommitHeader(ctx, bytes.Clone(line), cont, srcFormat, dstFormat, lookup)
				if err != nil {
					var ut *UntranslatableObjectError
					if errors.As(err, &ut) && !ut.HasOffset {
						return nil, untranslatableAt(object.KindCommit, lineOffset, ut.Reason)
					}
					return nil, err
				}
				out.Write(rewritten)
				continue
			}
			return nil, untranslatableAt(object.KindCommit, lineOffset, "unsupported or malformed commit header")
		}
		cont, err := readCont(0, "commit header continuation missing LF")
		if err != nil {
			return nil, err
		}
		out.Write(cont)
	}
	out.Write(content[pos:])
	return out.Bytes(), nil
}
func isProperNonEmptyPrefixOfAny(line []byte, targets ...[]byte) bool {
	return len(line) > 0 && slices.ContainsFunc(targets, func(t []byte) bool { return len(line) < len(t) && bytes.HasPrefix(t, line) })
}

var defaultOpeningMarkers = [][]byte{
	[]byte("-----BEGIN PGP SIGNATURE-----"),
	[]byte("-----BEGIN PGP MESSAGE-----"),
	[]byte("-----BEGIN SIGNED MESSAGE-----"),
	[]byte("-----BEGIN SSH SIGNATURE-----"),
}

func openingMarkersForFormats(formats []signature.Format) [][]byte {
	if len(formats) == 0 {
		return defaultOpeningMarkers
	}
	var markers [][]byte
	for _, f := range formats {
		for _, b := range f.ArmorBlocks() {
			markers = append(markers, []byte(b.OpenMarker))
		}
	}
	return markers
}

func convertTagBytes(ctx context.Context, content []byte, srcFormat, dstFormat object.Format, lookup LookupFunc, formats ...signature.Format) ([]byte, error) {
	srcHexSize := srcFormat.HexSize()
	if len(content) < 8+srcHexSize || !bytes.HasPrefix(content, []byte("object ")) || content[7+srcHexSize] != '\n' {
		return nil, untranslatableAt(object.KindTag, 0, "malformed tag object line")
	}
	srcID, err := object.ParseIDBytes(srcFormat, content[7:7+srcHexSize])
	if err != nil {
		return nil, untranslatableAt(object.KindTag, 7, "invalid hexadecimal tag object id")
	}
	dstID, err := mapEmbeddedID(ctx, srcID, dstFormat, lookup)
	if err != nil {
		return nil, err
	}
	prefix := []byte("object " + dstID.String() + "\n")
	restOffset := uint64(8 + srcHexSize)
	rest := content[restOffset:]
	if len(rest) == 0 {
		return prefix, nil
	}
	if last := bytes.LastIndexByte(rest, '\n') + 1; last < len(rest) && isProperNonEmptyPrefixOfAny(rest[last:], openingMarkersForFormats(formats)...) {
		return nil, untranslatableAt(object.KindTag, restOffset+uint64(last), "unterminated signature opening marker prefix at end of tag buffer")
	}
	beforeSuffix, detachedSuffix := rest, []byte(nil)
	if sigOffset, found := signature.FindTagBoundary(string(rest), formats...); found {
		beforeSuffix, detachedSuffix = rest[:sigOffset], rest[sigOffset:]
	}
	srcHeader, dstHeaderPrefix := signature.HeaderName(srcFormat), []byte(signature.HeaderName(dstFormat)+" ")
	var kept, collectedDstSig, discard bytes.Buffer
	for p := 0; p < len(beforeSuffix); {
		line, after, hasNL := bytes.Cut(beforeSuffix[p:], []byte{'\n'})
		nextP := len(beforeSuffix) - len(after)
		rawLine := beforeSuffix[p:nextP]
		if !hasNL && len(detachedSuffix) == 0 && isProperNonEmptyPrefixOfAny(line, dstHeaderPrefix) {
			return nil, untranslatableAt(object.KindTag, restOffset+uint64(p), "unterminated signature header prefix at end of tag buffer")
		}
		if hasNL && len(line) == 0 {
			kept.Write(beforeSuffix[p:])
			break
		}
		if bytes.HasPrefix(line, []byte("gpgsig")) {
			dst := pick(bytes.HasPrefix(line, dstHeaderPrefix), &collectedDstSig, &discard)
			dst.Write(rawLine[min(len(rawLine), len(dstHeaderPrefix)):])
			for p = nextP; p < len(beforeSuffix) && beforeSuffix[p] == ' '; {
				_, cAfter, _ := bytes.Cut(beforeSuffix[p:], []byte{'\n'})
				cEnd := len(beforeSuffix) - len(cAfter)
				dst.Write(beforeSuffix[p+1 : cEnd])
				p = cEnd
			}
			continue
		}
		kept.Write(rawLine)
		p = nextP
	}
	out := append(prefix, kept.Bytes()...)
	if len(detachedSuffix) > 0 {
		suf, _, _ := bytes.Cut(detachedSuffix, []byte{0})
		formatted := []byte(srcHeader + " ")
		if len(suf) > 0 {
			formatted = append(append(formatted, bytes.ReplaceAll(suf[:len(suf)-1], []byte("\n"), []byte("\n "))...), suf[len(suf)-1])
		}
		searchArea, _, _ := bytes.Cut(out, []byte{0})
		if idx := bytes.Index(searchArea, []byte("\n\n")); idx >= 0 {
			out = slices.Concat(out[:idx+1], formatted, out[idx+1:])
		} else {
			out = append(out, formatted...)
		}
	}
	return append(out, collectedDstSig.Bytes()...), nil
}
