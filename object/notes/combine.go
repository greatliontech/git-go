package notes

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
)

// CombineFunc combines an existing note blob (cur) with an incoming note blob
// (incoming) for the same annotated object and returns the resulting note blob,
// or nil to delete the annotation.
type CombineFunc func(ctx context.Context, format object.Format, cur, incoming object.Blob) (object.Blob, error)

func validateNoteBlob(format object.Format, blob object.Blob) error {
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if blob == nil {
		return nil
	}
	if blob.Format() != format {
		return &object.FormatMismatchError{Expected: format, Actual: blob.Format(), ID: blob.ID()}
	}
	if blob.ID().Format().Valid() && blob.ID().Format() != format {
		return &object.FormatMismatchError{Expected: format, Actual: blob.ID().Format(), ID: blob.ID()}
	}
	if blob.Kind() != object.KindBlob {
		return &object.UnexpectedObjectTypeError{ID: blob.ID(), Expected: object.KindBlob, Actual: blob.Kind()}
	}
	if !blob.ID().IsSet() || blob.ID().IsNull() {
		return &object.InvalidLookupArgumentError{ID: blob.ID()}
	}
	return nil
}

func readNoteBlobBytes(ctx context.Context, format object.Format, blob object.Blob) ([]byte, error) {
	if err := validateNoteBlob(format, blob); err != nil {
		return nil, err
	}
	return object.ReadAll(ctx, blob)
}

// CombineOverwrite replaces cur with incoming (removing the annotation when
// incoming is nil).
func CombineOverwrite(ctx context.Context, format object.Format, cur, incoming object.Blob) (object.Blob, error) {
	assertContext(ctx)
	if err := validateNoteBlob(format, cur); err != nil {
		return nil, err
	}
	if err := validateNoteBlob(format, incoming); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return incoming, nil
}

// CombineIgnore retains cur unchanged and ignores incoming.
func CombineIgnore(ctx context.Context, format object.Format, cur, incoming object.Blob) (object.Blob, error) {
	assertContext(ctx)
	if err := validateNoteBlob(format, cur); err != nil {
		return nil, err
	}
	if err := validateNoteBlob(format, incoming); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return cur, nil
}

// CombineConcatenate implements Git's concatenate / union note resolver:
// it retains cur when incoming is nil or empty, adopts incoming when cur is nil
// or empty, and otherwise removes at most one trailing LF from cur and
// concatenates cur, "\n\n", and incoming verbatim, propagating any blob read
// errors.
func CombineConcatenate(ctx context.Context, format object.Format, cur, incoming object.Blob) (object.Blob, error) {
	assertContext(ctx)
	if err := validateNoteBlob(format, cur); err != nil {
		return nil, err
	}
	if err := validateNoteBlob(format, incoming); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if cur == nil && incoming == nil {
		return nil, nil
	}
	if incoming == nil {
		if _, err := readNoteBlobBytes(ctx, format, cur); err != nil {
			return nil, err
		}
		return cur, nil
	}
	newBytes, err := readNoteBlobBytes(ctx, format, incoming)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return incoming, nil
	}
	curBytes, err := readNoteBlobBytes(ctx, format, cur)
	if err != nil {
		return nil, err
	}
	if len(newBytes) == 0 {
		return cur, nil
	}
	if len(curBytes) == 0 {
		return incoming, nil
	}
	trimmedCur := bytes.TrimSuffix(curBytes, []byte{'\n'})
	buf := make([]byte, 0, len(trimmedCur)+2+len(newBytes))
	buf = append(buf, trimmedCur...)
	buf = append(buf, '\n', '\n')
	buf = append(buf, newBytes...)
	return object.NewBlob(ctx, format, object.NewBytesContent(buf))
}

// CombineCatSortUniq implements Git's cat_sort_uniq note resolver: it truncates
// each present side at its first NUL byte, splits on LF, discards empty lines,
// sorts non-empty lines by unsigned byte value, deduplicates equal lines, and
// terminates each retained line with LF.
func CombineCatSortUniq(ctx context.Context, format object.Format, cur, incoming object.Blob) (object.Blob, error) {
	assertContext(ctx)
	if err := validateNoteBlob(format, cur); err != nil {
		return nil, err
	}
	if err := validateNoteBlob(format, incoming); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if cur == nil && incoming == nil {
		return nil, nil
	}
	var lines []string
	if cur != nil {
		curBytes, err := readNoteBlobBytes(ctx, format, cur)
		if err != nil {
			return nil, err
		}
		lines = appendCatSortUniqLines(lines, curBytes)
	}
	if incoming != nil {
		newBytes, err := readNoteBlobBytes(ctx, format, incoming)
		if err != nil {
			return nil, err
		}
		lines = appendCatSortUniqLines(lines, newBytes)
	}
	slices.Sort(lines)
	lines = slices.Compact(lines)

	var buf []byte
	for _, line := range lines {
		buf = append(buf, line...)
		buf = append(buf, '\n')
	}
	return object.NewBlob(ctx, format, object.NewBytesContent(buf))
}

func appendCatSortUniqLines(dst []string, data []byte) []string {
	if nul := bytes.IndexByte(data, 0); nul >= 0 {
		data = data[:nul]
	}
	if len(data) == 0 {
		return dst
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if line != "" {
			dst = append(dst, line)
		}
	}
	return dst
}

// ParseCombineMode resolves a Git notes rewrite/combine mode name
// ("overwrite", "ignore", "concatenate", or "cat_sort_uniq", matched
// case-insensitively) to its [CombineFunc].
func ParseCombineMode(name string) (CombineFunc, error) {
	switch strings.ToLower(name) {
	case "overwrite":
		return CombineOverwrite, nil
	case "ignore":
		return CombineIgnore, nil
	case "concatenate":
		return CombineConcatenate, nil
	case "cat_sort_uniq":
		return CombineCatSortUniq, nil
	default:
		return nil, &InvalidOptionsError{
			Field:  "CombineMode",
			Reason: fmt.Sprintf("unknown notes combine mode %q", name),
		}
	}
}

// StripspaceMode controls whitespace cleanup during [PrepareMessage].
type StripspaceMode uint8

const (
	// StripspaceNever disables whitespace cleanup for all items.
	StripspaceNever StripspaceMode = iota
	// StripspaceDefault cleans accumulated bytes after each literal-bytes item
	// while leaving reused blob items uncleaned.
	StripspaceDefault
	// StripspaceAlways cleans accumulated bytes after every item, including
	// reused blob items.
	StripspaceAlways
)

// Valid reports whether m is a defined [StripspaceMode].
func (m StripspaceMode) Valid() bool {
	return m <= StripspaceAlways
}

// String returns the canonical name of m.
func (m StripspaceMode) String() string {
	switch m {
	case StripspaceDefault:
		return "default"
	case StripspaceNever:
		return "never"
	case StripspaceAlways:
		return "always"
	default:
		return fmt.Sprintf("StripspaceMode(%d)", m)
	}
}

// MessageItemKind discriminates literal byte inputs from reused blob inputs in
// [MessageItem].
type MessageItemKind uint8

const (
	// MessageLiteral denotes caller-supplied literal message bytes.
	MessageLiteral MessageItemKind = iota
	// MessageReuseBlob denotes an existing blob object whose raw content is reused.
	MessageReuseBlob
)

// Valid reports whether k is a defined [MessageItemKind].
func (k MessageItemKind) Valid() bool {
	return k <= MessageReuseBlob
}

// String returns the canonical name of k.
func (k MessageItemKind) String() string {
	switch k {
	case MessageLiteral:
		return "literal"
	case MessageReuseBlob:
		return "reuse_blob"
	default:
		return fmt.Sprintf("MessageItemKind(%d)", k)
	}
}

// MessageItem represents one ordered message fragment passed to
// [PrepareMessage], constructed via [LiteralMessage] or [ReuseBlobMessage].
type MessageItem struct {
	kind MessageItemKind
	data []byte
	blob object.Blob
}

// Kind returns whether m holds literal bytes or a reused blob reference.
func (m MessageItem) Kind() MessageItemKind { return m.kind }

// Data returns a defensive copy of m's literal bytes when Kind is
// [MessageLiteral], or nil otherwise.
func (m MessageItem) Data() []byte {
	if m.kind != MessageLiteral {
		return nil
	}
	return bytes.Clone(m.data)
}

// Blob returns m's reused blob reference when Kind is [MessageReuseBlob], or
// nil otherwise.
func (m MessageItem) Blob() object.Blob {
	if m.kind != MessageReuseBlob {
		return nil
	}
	return m.blob
}

// LiteralMessage constructs a literal-bytes [MessageItem].
func LiteralMessage(data []byte) MessageItem {
	return MessageItem{
		kind: MessageLiteral,
		data: bytes.Clone(data),
	}
}

// ReuseBlobMessage constructs a blob-reuse [MessageItem]. Non-blob objects are
// rejected by [PrepareMessage] with [*object.UnexpectedObjectTypeError].
func ReuseBlobMessage(blob object.Blob) MessageItem {
	return MessageItem{
		kind: MessageReuseBlob,
		blob: blob,
	}
}

// MessageOptions configures paragraph-separator insertion and whitespace
// cleanup in [PrepareMessage]. The zero value inserts no separator and disables
// whitespace cleanup ([StripspaceNever]); use [DefaultMessageOptions] for
// standard git notes defaults.
type MessageOptions struct {
	Separator  string
	Stripspace StripspaceMode
}

// DefaultMessageOptions returns the default [MessageOptions] (LF separator and
// [StripspaceDefault]).
func DefaultMessageOptions() MessageOptions {
	return MessageOptions{
		Separator:  "\n",
		Stripspace: StripspaceDefault,
	}
}

// NormalizeSeparator returns the effective separator bytes inserted between
// non-empty message fragments: empty when sep is "", sep verbatim when sep
// already ends in '\n', and sep+"\n" otherwise.
func NormalizeSeparator(sep string) string {
	if sep == "" || strings.HasSuffix(sep, "\n") {
		return sep
	}
	return sep + "\n"
}

// PrepareMessage concatenates ordered literal-byte and reused-blob message
// items with separator and stripspace rules matching git notes.
func PrepareMessage(ctx context.Context, format object.Format, items []MessageItem, opts MessageOptions) ([]byte, error) {
	assertContext(ctx)
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if !opts.Stripspace.Valid() {
		return nil, &InvalidOptionsError{
			Field:  "Stripspace",
			Reason: fmt.Sprintf("unknown stripspace mode %d", opts.Stripspace),
		}
	}
	for i, item := range items {
		if item.kind == MessageReuseBlob {
			if item.blob == nil {
				return nil, &InvalidOptionsError{
					Field:  fmt.Sprintf("items[%d]", i),
					Reason: "nil object for reused blob message item",
				}
			}
			if err := validateNoteBlob(format, item.blob); err != nil {
				return nil, err
			}
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	sep := NormalizeSeparator(opts.Separator)
	var buf []byte
	for _, item := range items {
		var part []byte
		isLiteral := item.kind == MessageLiteral
		if isLiteral {
			part = item.data
		} else {
			var err error
			part, err = readNoteBlobBytes(ctx, format, item.blob)
			if err != nil {
				return nil, err
			}
		}
		if len(buf) > 0 {
			buf = append(buf, sep...)
		}
		buf = append(buf, part...)
		if (opts.Stripspace == StripspaceDefault && isLiteral) || opts.Stripspace == StripspaceAlways {
			buf = whitespace.Stripspace(buf)
		}
	}
	return buf, nil
}
