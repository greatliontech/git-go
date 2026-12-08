package files

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// Wire framing constants and filename markers for files-layout reference
// transfer crash-recovery temporaries.
const (
	TransferTempMagic      = "# git-go-transfer v1\n"
	TransferTempSeparator  = "---\n"
	TransferTempPrefix     = ".tmp-renamed-log-"
	NativeTransferTempName = ".tmp-renamed-log"
)

// TransferTempRecord holds the framed header and opaque reflog byte payload of
// a retained reference-transfer recovery temporary.
type TransferTempRecord struct {
	Format          object.Format
	Copy            bool
	PrefixConflict  bool
	Source          reference.Name
	Destination     reference.Name
	SourceRoot      string
	DestinationRoot string
	Tip             object.ID
	HadSourceLog    bool
	AdoptedAtNanos  opt.Val[int64]
	LogPayload      []byte
}

// IsTransferTempName reports whether name is a non-lock transfer temporary
// basename (NativeTransferTempName or prefixed with TransferTempPrefix).
func IsTransferTempName(name string) bool {
	if name == "" || strings.HasSuffix(name, ".lock") || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	return name == NativeTransferTempName || strings.HasPrefix(name, TransferTempPrefix)
}

// IsManagedTransferTempName reports whether name is a non-lock transfer
// temporary basename prefixed with TransferTempPrefix.
func IsManagedTransferTempName(name string) bool {
	if name == "" || strings.HasSuffix(name, ".lock") || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	return strings.HasPrefix(name, TransferTempPrefix)
}

// IsSafeRelativeRefPath reports whether raw is a confined slash-separated
// relative reference path free of reserved files-layout metadata names, dot
// components, backslashes, and .lock suffixes.
func IsSafeRelativeRefPath(raw string) bool {
	if raw == "" || raw[0] == '/' || raw[len(raw)-1] == '/' || strings.IndexByte(raw, 0) >= 0 || strings.IndexByte(raw, '\\') >= 0 {
		return false
	}
	if raw == "packed-refs" || raw == "packed-refs.new" || raw == "logs" || strings.HasPrefix(raw, "logs/") {
		return false
	}
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i == len(raw) || raw[i] == '/' {
			comp := raw[start:i]
			if comp == "" || comp[0] == '.' || strings.HasSuffix(comp, ".lock") {
				return false
			}
			start = i + 1
		}
	}
	return true
}

// EncodeTransferTemp encodes rec in the "# git-go-transfer v1\n" recovery wire format.
func EncodeTransferTemp(rec TransferTempRecord) ([]byte, error) {
	if !rec.Format.Valid() {
		return nil, &object.InvalidIDError{Format: rec.Format}
	}
	srcStr := rec.Source.String()
	if _, err := reference.NewName(srcStr); err != nil || !IsSafeRelativeRefPath(srcStr) {
		return nil, &reference.InvalidNameError{Name: srcStr, Reason: "unsafe transfer source path"}
	}
	dstStr := rec.Destination.String()
	if _, err := reference.NewName(dstStr); err != nil || !IsSafeRelativeRefPath(dstStr) {
		return nil, &reference.InvalidNameError{Name: dstStr, Reason: "unsafe transfer destination path"}
	}
	if !rec.Tip.IsSet() || rec.Tip.IsNull() || rec.Tip.Format() != rec.Format {
		return nil, &reference.InvalidNewValueError{Reason: "transfer temporary requires non-null tip matching format"}
	}
	if (rec.SourceRoot == "") != (rec.DestinationRoot == "") {
		return nil, &reference.CorruptError{Location: TransferTempPrefix, Detail: "incomplete cross-brick transfer roots"}
	}
	if strings.IndexByte(rec.SourceRoot, 0) >= 0 || strings.IndexByte(rec.DestinationRoot, 0) >= 0 {
		return nil, &reference.CorruptError{Location: TransferTempPrefix, Detail: "transfer root contains NUL"}
	}

	mode := "rename"
	if rec.Copy {
		mode = "copy"
	}
	var b bytes.Buffer
	b.WriteString(TransferTempMagic)
	fmt.Fprintf(&b, "format %s\n", rec.Format.String())
	fmt.Fprintf(&b, "mode %s\n", mode)
	fmt.Fprintf(&b, "prefix_conflict %t\n", rec.PrefixConflict)
	fmt.Fprintf(&b, "source %s\n", srcStr)
	fmt.Fprintf(&b, "destination %s\n", dstStr)
	if rec.SourceRoot != "" {
		fmt.Fprintf(&b, "source_root %s\n", hex.EncodeToString([]byte(rec.SourceRoot)))
	}
	if rec.DestinationRoot != "" {
		fmt.Fprintf(&b, "destination_root %s\n", hex.EncodeToString([]byte(rec.DestinationRoot)))
	}
	fmt.Fprintf(&b, "tip %s\n", rec.Tip.String())
	fmt.Fprintf(&b, "had_source_log %t\n", rec.HadSourceLog)
	if ns, ok := rec.AdoptedAtNanos.Get(); ok {
		fmt.Fprintf(&b, "adopted_at %d\n", ns)
	}
	b.WriteString(TransferTempSeparator)
	b.Write(rec.LogPayload)
	return b.Bytes(), nil
}

// DecodeTransferTemp decodes a "# git-go-transfer v1\n" recovery temporary and
// enforces hash-format agreement with expectedFormat.
func DecodeTransferTemp(expectedFormat object.Format, location string, data []byte) (TransferTempRecord, error) {
	if !expectedFormat.Valid() {
		return TransferTempRecord{}, &object.InvalidIDError{Format: expectedFormat}
	}
	if !bytes.HasPrefix(data, []byte(TransferTempMagic)) {
		return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "invalid transfer temporary magic"}
	}
	rest := data[len(TransferTempMagic):]
	var hdrBytes, rawPayload []byte
	if bytes.HasPrefix(rest, []byte(TransferTempSeparator)) {
		rawPayload = rest[len(TransferTempSeparator):]
	} else if nlSepIdx := bytes.Index(rest, []byte("\n"+TransferTempSeparator)); nlSepIdx >= 0 {
		hdrBytes = rest[:nlSepIdx]
		rawPayload = rest[nlSepIdx+1+len(TransferTempSeparator):]
	} else {
		return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "missing transfer temporary separator"}
	}
	hdrLines := strings.Split(string(hdrBytes), "\n")
	logPayload := slices.Clone(rawPayload)

	var out TransferTempRecord
	var gotMode, gotSrc, gotDst, gotTip bool
	for _, line := range hdrLines {
		if line == "" {
			continue
		}
		sp := strings.IndexByte(line, ' ')
		if sp <= 0 {
			return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "malformed transfer temporary header line"}
		}
		key, val := line[:sp], line[sp+1:]
		switch key {
		case "format":
			switch val {
			case "sha1":
				out.Format = object.SHA1
			case "sha256":
				out.Format = object.SHA256
			default:
				return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "unknown transfer temporary hash format"}
			}
		case "mode":
			switch val {
			case "rename":
				out.Copy = false
			case "copy":
				out.Copy = true
			default:
				return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "invalid transfer temporary mode"}
			}
			gotMode = true
		case "prefix_conflict":
			b, err := strconv.ParseBool(val)
			if err != nil {
				return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "invalid prefix_conflict boolean"}
			}
			out.PrefixConflict = b
		case "source":
			n, err := reference.NewName(val)
			if err != nil || !IsSafeRelativeRefPath(val) {
				return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "invalid transfer source name"}
			}
			out.Source = n
			gotSrc = true
		case "destination":
			n, err := reference.NewName(val)
			if err != nil || !IsSafeRelativeRefPath(val) {
				return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "invalid transfer destination name"}
			}
			out.Destination = n
			gotDst = true
		case "source_root":
			raw, err := hex.DecodeString(val)
			if err != nil || len(raw) == 0 || bytes.IndexByte(raw, 0) >= 0 {
				return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "invalid transfer source_root"}
			}
			out.SourceRoot = string(raw)
		case "destination_root":
			raw, err := hex.DecodeString(val)
			if err != nil || len(raw) == 0 || bytes.IndexByte(raw, 0) >= 0 {
				return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "invalid transfer destination_root"}
			}
			out.DestinationRoot = string(raw)
		case "tip":
			id, err := object.ParseID(expectedFormat, val)
			if err != nil || id.IsNull() {
				return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "invalid transfer tip ID"}
			}
			out.Tip = id
			gotTip = true
		case "had_source_log":
			b, err := strconv.ParseBool(val)
			if err != nil {
				return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "invalid had_source_log boolean"}
			}
			out.HadSourceLog = b
		case "adopted_at":
			ns, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "invalid adopted_at timestamp"}
			}
			out.AdoptedAtNanos = opt.Of(ns)
		}
	}
	if !out.Format.Valid() || out.Format != expectedFormat || !gotMode || !gotSrc || !gotDst || !gotTip {
		return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "incomplete or mismatched transfer temporary header"}
	}
	if (out.SourceRoot == "") != (out.DestinationRoot == "") {
		return TransferTempRecord{}, &reference.CorruptError{Location: location, Detail: "incomplete cross-brick transfer roots"}
	}
	out.LogPayload = logPayload
	return out, nil
}
