package static

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
)

// AdvertisedRef represents one direct reference advertisement (and its optional
// peeled non-tag target ID) decoded from `info/refs`.
type AdvertisedRef struct {
	Name      reference.Name
	ID        object.ID
	PeeledID  object.ID
	HasPeeled bool
}

// DecodedInfoRefs holds the decoded references, resolved hash format, and
// repository recognition status produced by [DecodeInfoRefs].
type DecodedInfoRefs struct {
	Format     object.Format
	Recognized bool
	Refs       []AdvertisedRef
}

// ReferenceSource combines the read-only lookup and prefix-scan capabilities
// required by [EncodeInfoRefs] (satisfied by every [reference.Store]).
type ReferenceSource interface {
	reference.Reader
	reference.Scanner
}

func otherHashFormat(f object.Format) object.Format {
	switch f {
	case object.SHA1:
		return object.SHA256
	case object.SHA256:
		return object.SHA1
	default:
		return object.FormatUnset
	}
}

func parseInfoRefHexID(suppliedFormat, activeFormat object.Format, rawHex []byte, file string, idOffset int64) (object.ID, object.Format, error) {
	if suppliedFormat.Valid() {
		if id, err := object.ParseIDBytes(suppliedFormat, rawHex); err == nil {
			if id.IsNull() {
				return object.ID{}, activeFormat, &CorruptError{
					File:   file,
					Offset: idOffset,
					Field:  "id",
					Reason: "null object id",
				}
			}
			return id, suppliedFormat, nil
		}
		otherFmt := otherHashFormat(suppliedFormat)
		if otherID, err := object.ParseIDBytes(otherFmt, rawHex); err == nil {
			return object.ID{}, activeFormat, &object.FormatMismatchError{
				Expected: suppliedFormat,
				Actual:   otherFmt,
				ID:       otherID,
			}
		}
		return object.ID{}, activeFormat, &CorruptError{
			File:   file,
			Offset: idOffset,
			Field:  "id",
			Reason: "invalid hexadecimal object id",
		}
	}

	if activeFormat.Valid() {
		if id, err := object.ParseIDBytes(activeFormat, rawHex); err == nil {
			if id.IsNull() {
				return object.ID{}, activeFormat, &CorruptError{
					File:   file,
					Offset: idOffset,
					Field:  "id",
					Reason: "null object id",
				}
			}
			return id, activeFormat, nil
		}
		otherFmt := otherHashFormat(activeFormat)
		if _, err := object.ParseIDBytes(otherFmt, rawHex); err == nil {
			return object.ID{}, activeFormat, &CorruptError{
				File:   file,
				Offset: idOffset,
				Field:  "id",
				Reason: "mixed inferred object id widths",
			}
		}
		return object.ID{}, activeFormat, &CorruptError{
			File:   file,
			Offset: idOffset,
			Field:  "id",
			Reason: "invalid hexadecimal object id",
		}
	}

	for _, candidateFmt := range []object.Format{object.SHA1, object.SHA256} {
		if id, err := object.ParseIDBytes(candidateFmt, rawHex); err == nil {
			if id.IsNull() {
				return object.ID{}, object.FormatUnset, &CorruptError{
					File:   file,
					Offset: idOffset,
					Field:  "id",
					Reason: "null object id",
				}
			}
			return id, candidateFmt, nil
		}
	}
	return object.ID{}, object.FormatUnset, &CorruptError{
		File:   file,
		Offset: idOffset,
		Field:  "id",
		Reason: "invalid hexadecimal object id",
	}
}

func isValidAdvertisedRefName(raw string) bool {
	if _, err := reference.NewName(raw); err != nil {
		return false
	}
	if !files.IsSafeRelativeRefPath(raw) {
		return false
	}
	if raw == "@" || strings.HasSuffix(raw, ".") || strings.IndexByte(raw, '/') <= 0 {
		return false
	}
	for i := range len(raw) {
		ch := raw[i]
		if ch <= 0x20 || ch == 0x7f {
			return false
		}
		switch ch {
		case ':', '?', '[', '\\', '^', '~', '*':
			return false
		case '.':
			if i > 0 && raw[i-1] == '.' {
				return false
			}
		case '{':
			if i > 0 && raw[i-1] == '@' {
				return false
			}
		}
	}
	return true
}

// DecodeInfoRefs decodes an `info/refs` advertisement (`<oid>\t<name>\n` and
// optional immediately following `<peeled-oid>\t<name>^{}\n` lines) under
// format and bounds. When format is [object.FormatUnset], the hash format is
// inferred from the first record's ID width (or defaults to [object.SHA1] on
// empty input). When format is explicitly supplied and a record carries a valid
// hex ID of the other hash format, [*object.FormatMismatchError] is returned
// ahead of [*CorruptError].
func DecodeInfoRefs(ctx context.Context, format object.Format, r io.Reader, bounds DecodeBounds) (DecodedInfoRefs, error) {
	if ctx == nil {
		panic("static: nil context.Context in DecodeInfoRefs is misuse")
	}
	if r == nil {
		panic("static: nil io.Reader in DecodeInfoRefs is misuse")
	}
	if format != object.FormatUnset && !format.Valid() {
		return DecodedInfoRefs{}, &object.InvalidIDError{Format: format}
	}
	if err := validateDecodeBounds(bounds); err != nil {
		return DecodedInfoRefs{}, err
	}
	if err := ctx.Err(); err != nil {
		return DecodedInfoRefs{}, err
	}

	data, err := readBounded(ctx, r, "info/refs", bounds.MaxBytes)
	if err != nil {
		return DecodedInfoRefs{}, err
	}
	if len(data) == 0 {
		return DecodedInfoRefs{
			Format:     cmp.Or(format, object.SHA1),
			Recognized: true,
		}, nil
	}

	activeFormat := format
	var (
		refs        []AdvertisedRef
		seenNames   = make(map[string]struct{})
		lineCount   int
		recordCount int
	)

	for pos := 0; pos < len(data); {
		if err := ctx.Err(); err != nil {
			return DecodedInfoRefs{}, err
		}
		lineOffset := int64(pos)
		lineCount++
		if lineCount > bounds.MaxLines {
			return DecodedInfoRefs{}, &CorruptError{
				File:   "info/refs",
				Offset: lineOffset,
				Field:  "MaxLines",
				Reason: fmt.Sprintf("advertisement exceeds MaxLines (%d)", bounds.MaxLines),
			}
		}

		nlRel := bytes.IndexByte(data[pos:], '\n')
		if nlRel < 0 {
			return DecodedInfoRefs{}, &CorruptError{
				File:   "info/refs",
				Offset: int64(len(data)),
				Field:  "line",
				Reason: "missing final LF",
			}
		}
		line := data[pos : pos+nlRel]
		pos += nlRel + 1

		if nulIdx := bytes.IndexByte(line, 0); nulIdx >= 0 {
			return DecodedInfoRefs{}, &CorruptError{
				File:   "info/refs",
				Offset: lineOffset + int64(nulIdx),
				Field:  "line",
				Reason: "contains NUL byte",
			}
		}

		tabIdx := bytes.IndexByte(line, '\t')
		if tabIdx < 0 {
			return DecodedInfoRefs{}, &CorruptError{
				File:   "info/refs",
				Offset: lineOffset,
				Field:  "line",
				Reason: "missing TAB separator",
			}
		}

		rawHex := line[:tabIdx]
		parsedID, resolvedFmt, idErr := parseInfoRefHexID(format, activeFormat, rawHex, "info/refs", lineOffset)
		if idErr != nil {
			return DecodedInfoRefs{}, idErr
		}
		activeFormat = resolvedFmt

		nameOffset := lineOffset + int64(tabIdx) + 1
		rawName := string(line[tabIdx+1:])
		if strings.HasSuffix(rawName, "^{}") {
			baseRaw := strings.TrimSuffix(rawName, "^{}")
			if len(refs) == 0 || refs[len(refs)-1].Name.String() != baseRaw || refs[len(refs)-1].HasPeeled {
				return DecodedInfoRefs{}, &CorruptError{
					File:   "info/refs",
					Offset: nameOffset,
					Field:  "name",
					Reason: "orphan or duplicate peeled record",
				}
			}
			refs[len(refs)-1].PeeledID = parsedID
			refs[len(refs)-1].HasPeeled = true
			continue
		}

		if !isValidAdvertisedRefName(rawName) {
			return DecodedInfoRefs{}, &CorruptError{
				File:   "info/refs",
				Offset: nameOffset,
				Field:  "name",
				Reason: fmt.Sprintf("invalid reference name %q", rawName),
			}
		}
		if _, dup := seenNames[rawName]; dup {
			return DecodedInfoRefs{}, &CorruptError{
				File:   "info/refs",
				Offset: nameOffset,
				Field:  "name",
				Reason: fmt.Sprintf("duplicate reference name %q", rawName),
			}
		}

		recordCount++
		if recordCount > bounds.MaxRecords {
			return DecodedInfoRefs{}, &CorruptError{
				File:   "info/refs",
				Offset: lineOffset,
				Field:  "MaxRecords",
				Reason: fmt.Sprintf("advertisement exceeds MaxRecords (%d)", bounds.MaxRecords),
			}
		}

		seenNames[rawName] = struct{}{}
		refs = append(refs, AdvertisedRef{
			Name: reference.MustNewName(rawName),
			ID:   parsedID,
		})
	}

	return DecodedInfoRefs{
		Format:     activeFormat,
		Recognized: true,
		Refs:       refs,
	}, nil
}

// EncodeInfoRefs generates the canonical `info/refs` advertisement from refs
// and objs: enumerating references under `refs/` (via [reference.RawView] when
// refs is a [reference.Store]), sorting by unsigned name-byte order, silently
// omitting dangling symbolic references, reading each resolved target and full
// annotated-tag peel chain with promisor fetching suppressed
// ([promisor.WithoutFetch]), and failing with [*MissingTargetError] if any
// required target object is absent or unhydrated.
func EncodeInfoRefs(ctx context.Context, refs ReferenceSource, objs object.Reader) ([]byte, error) {
	if ctx == nil {
		panic("static: nil context.Context in EncodeInfoRefs is misuse")
	}
	if refs == nil {
		panic("static: nil ReferenceSource in EncodeInfoRefs is misuse")
	}
	if objs == nil {
		panic("static: nil object.Reader in EncodeInfoRefs is misuse")
	}

	var refsFmt, objsFmt object.Format
	if rf, ok := reference.UnwrapAs[object.Formatter](refs); ok {
		refsFmt = rf.Format()
	}
	if of, ok := object.UnwrapAs[object.Formatter](objs); ok {
		objsFmt = of.Format()
	}
	if refsFmt.Valid() && objsFmt.Valid() && refsFmt != objsFmt {
		return nil, &object.FormatMismatchError{Expected: objsFmt, Actual: refsFmt}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	source := refs
	if st, ok := reference.UnwrapAs[reference.Store](refs); ok {
		if raw := reference.RawView(st); raw != nil {
			source = raw
		}
	}

	var listed []reference.Ref
	if err := source.Each(ctx, "refs/", func(r reference.Ref) error {
		if !strings.HasPrefix(r.Name, "refs/") {
			return nil
		}
		if r.Broken {
			return &reference.CorruptError{Location: r.Name, Detail: r.BrokenDetail}
		}
		if _, nErr := reference.NewName(r.Name); nErr != nil {
			return &reference.CorruptError{Location: r.Name, Detail: nErr.Error(), Cause: nErr}
		}
		listed = append(listed, r)
		return nil
	}); err != nil {
		return nil, err
	}

	slices.SortFunc(listed, func(a, b reference.Ref) int {
		return strings.Compare(a.Name, b.Name)
	})

	noFetchCtx := promisor.WithoutFetch(ctx)
	var buf bytes.Buffer

	for _, r := range listed {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		refName := reference.MustNewName(r.Name)

		var targetID object.ID
		switch {
		case r.Value.IsDirect():
			targetID = r.Value.TargetID()
			if !targetID.IsSet() || targetID.IsNull() {
				return nil, &reference.CorruptError{Location: r.Name, Detail: "null or unset direct reference target"}
			}
		case r.Value.IsSymbolic():
			res, err := reference.ResolveWithOptions(ctx, source, refName, reference.ResolveOptions{Validator: reference.AllowAllValidator()})
			if err != nil {
				if errors.Is(err, reference.ErrNotExist) {
					continue
				}
				return nil, err
			}
			if res.Unborn {
				continue
			}
			targetID = res.ID
		default:
			return nil, &reference.CorruptError{Location: r.Name, Detail: "unset reference value"}
		}

		obj, err := readRequiredTarget(noFetchCtx, objs, refName, targetID)
		if err != nil {
			return nil, err
		}

		buf.WriteString(targetID.String())
		buf.WriteByte('\t')
		buf.WriteString(r.Name)
		buf.WriteByte('\n')

		if obj.Kind() == object.KindTag {
			peeledID, err := peelTagChainStrict(noFetchCtx, objs, refName, obj)
			if err != nil {
				return nil, err
			}
			buf.WriteString(peeledID.String())
			buf.WriteByte('\t')
			buf.WriteString(r.Name)
			buf.WriteString("^{}\n")
		}
	}

	if buf.Len() == 0 {
		return []byte{}, nil
	}
	return buf.Bytes(), nil
}

func readRequiredTarget(noFetchCtx context.Context, objs object.Reader, refName reference.Name, id object.ID) (object.Object, error) {
	obj, err := objs.Object(noFetchCtx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return nil, &MissingTargetError{
				Ref:       refName,
				MissingID: id,
				Cause:     err,
			}
		}
		return nil, err
	}
	return obj, nil
}

func peelTagChainStrict(noFetchCtx context.Context, objs object.Reader, refName reference.Name, firstTag object.Object) (object.ID, error) {
	visited := map[object.ID]bool{firstTag.ID(): true}
	cur := firstTag
	for {
		if err := noFetchCtx.Err(); err != nil {
			return object.ID{}, err
		}
		tag, ok := cur.(object.Tag)
		if !ok {
			wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindTag, cur, objs)
			if wErr != nil {
				return object.ID{}, wErr
			}
			tag = wrapped.(object.Tag)
		}
		declaredTarget, err := tag.Target(noFetchCtx)
		if err != nil {
			return object.ID{}, err
		}
		nextID := declaredTarget.ID()
		declaredKind := declaredTarget.Kind()
		if visited[nextID] {
			return object.ID{}, &object.MalformedObjectError{
				ID:     cur.ID(),
				Field:  "object",
				Detail: "cyclic tag target chain",
			}
		}
		visited[nextID] = true

		actualNext, err := readRequiredTarget(noFetchCtx, objs, refName, nextID)
		if err != nil {
			return object.ID{}, err
		}
		if actualNext.Kind() != declaredKind {
			return object.ID{}, &object.UnexpectedObjectTypeError{
				ID:       nextID,
				Expected: declaredKind,
				Actual:   actualNext.Kind(),
			}
		}
		if actualNext.Kind() != object.KindTag {
			return actualNext.ID(), nil
		}
		cur = actualNext
	}
}
