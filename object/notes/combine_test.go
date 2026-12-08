package notes

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type brokenContent struct {
	size uint64
	err  error
}

func (b brokenContent) Size(context.Context) (uint64, error) { return b.size, nil }
func (b brokenContent) Open(context.Context) (io.ReadCloser, error) {
	return nil, b.err
}

func TestCombineFunctionsAndEdgeCases(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-concatenate", "REQ-notes-sort-uniq", "REQ-notes-duplicates")

	ctx := context.Background()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		emptyBlob := mustBlob(t, format, "")
		noteA := mustBlob(t, format, "z\na\n")
		noteB := mustBlob(t, format, "b\na\n")
		noteNoLF := mustBlob(t, format, "first without LF")
		noteDoubleLF := mustBlob(t, format, "two trailing\n\n")
		noteTailNoLF := mustBlob(t, format, "tail no LF")

		// CombineOverwrite & CombineIgnore.
		got, err := CombineOverwrite(ctx, format, noteA, noteB)
		if err != nil || got.ID() != noteB.ID() {
			t.Fatalf("%s CombineOverwrite = (%v, %v)", format, got, err)
		}
		got, err = CombineOverwrite(ctx, format, noteA, nil)
		if err != nil || got != nil {
			t.Fatalf("%s CombineOverwrite(nil) = (%v, %v)", format, got, err)
		}
		got, err = CombineIgnore(ctx, format, noteA, noteB)
		if err != nil || got.ID() != noteA.ID() {
			t.Fatalf("%s CombineIgnore = (%v, %v)", format, got, err)
		}

		// CombineConcatenate: spec probe z\na\n + b\na\n -> z\na\n\nb\na\n.
		catBlob, err := CombineConcatenate(ctx, format, noteA, noteB)
		if err != nil {
			t.Fatalf("%s CombineConcatenate: %v", format, err)
		}
		catData, err := object.ReadAll(ctx, catBlob)
		if err != nil {
			t.Fatal(err)
		}
		if string(catData) != "z\na\n\nb\na\n" {
			t.Fatalf("%s CombineConcatenate = %q, want %q", format, string(catData), "z\na\n\nb\na\n")
		}

		// CombineConcatenate removes at most ONE final LF from cur and appends incoming verbatim.
		cat2, err := CombineConcatenate(ctx, format, noteDoubleLF, noteTailNoLF)
		if err != nil {
			t.Fatal(err)
		}
		cat2Bytes, err := object.ReadAll(ctx, cat2)
		if err != nil {
			t.Fatal(err)
		}
		if string(cat2Bytes) != "two trailing\n\n\ntail no LF" {
			t.Fatalf("%s CombineConcatenate(doubleLF, tailNoLF) = %q", format, string(cat2Bytes))
		}
		cat3, err := CombineConcatenate(ctx, format, noteNoLF, noteTailNoLF)
		if err != nil {
			t.Fatal(err)
		}
		cat3Bytes, err := object.ReadAll(ctx, cat3)
		if err != nil {
			t.Fatal(err)
		}
		if string(cat3Bytes) != "first without LF\n\ntail no LF" {
			t.Fatalf("%s CombineConcatenate(noLF, tailNoLF) = %q", format, string(cat3Bytes))
		}

		// CombineConcatenate absent/empty matrix.
		if g, err := CombineConcatenate(ctx, format, nil, nil); err != nil || g != nil {
			t.Fatalf("nil+nil = (%v, %v)", g, err)
		}
		if g, err := CombineConcatenate(ctx, format, noteA, nil); err != nil || g.ID() != noteA.ID() {
			t.Fatalf("noteA+nil = (%v, %v)", g, err)
		}
		if g, err := CombineConcatenate(ctx, format, noteA, emptyBlob); err != nil || g.ID() != noteA.ID() {
			t.Fatalf("noteA+empty = (%v, %v)", g, err)
		}
		if g, err := CombineConcatenate(ctx, format, nil, noteB); err != nil || g.ID() != noteB.ID() {
			t.Fatalf("nil+noteB = (%v, %v)", g, err)
		}
		if g, err := CombineConcatenate(ctx, format, emptyBlob, noteB); err != nil || g.ID() != noteB.ID() {
			t.Fatalf("empty+noteB = (%v, %v)", g, err)
		}
		if g, err := CombineConcatenate(ctx, format, nil, emptyBlob); err != nil || g.ID() != emptyBlob.ID() {
			t.Fatalf("nil+empty = (%v, %v)", g, err)
		}
		if g, err := CombineConcatenate(ctx, format, emptyBlob, nil); err != nil || g.ID() != emptyBlob.ID() {
			t.Fatalf("empty+nil = (%v, %v)", g, err)
		}

		// CombineCatSortUniq: spec probe z\na\n + b\na\n -> a\nb\nz\n.
		csuBlob, err := CombineCatSortUniq(ctx, format, noteA, noteB)
		if err != nil {
			t.Fatal(err)
		}
		csuData, err := object.ReadAll(ctx, csuBlob)
		if err != nil {
			t.Fatal(err)
		}
		if string(csuData) != "a\nb\nz\n" {
			t.Fatalf("%s CombineCatSortUniq = %q, want %q", format, string(csuData), "a\nb\nz\n")
		}

		// CombineCatSortUniq truncates each side at its first NUL byte, drops empty lines,
		// and terminates last line with LF even when input lacked trailing LF.
		nulCur := mustBlob(t, format, "\ndelta\n\nbeta\x00ignored_after_nul\ngamma\n")
		nulInc := mustBlob(t, format, "alpha\n\nbeta\x00also_ignored")
		csuNul, err := CombineCatSortUniq(ctx, format, nulCur, nulInc)
		if err != nil {
			t.Fatal(err)
		}
		csuNulBytes, err := object.ReadAll(ctx, csuNul)
		if err != nil {
			t.Fatal(err)
		}
		if string(csuNulBytes) != "alpha\nbeta\ndelta\n" {
			t.Fatalf("%s CombineCatSortUniq(NUL) = %q, want %q", format, string(csuNulBytes), "alpha\nbeta\ndelta\n")
		}

		// All-blank / NUL-first inputs yield the canonical 0-byte empty blob.
		onlyBlank := mustBlob(t, format, "\n\n\x00nonempty_after_nul\n")
		csuEmpty, err := CombineCatSortUniq(ctx, format, onlyBlank, emptyBlob)
		if err != nil {
			t.Fatal(err)
		}
		if csuEmpty.ID() != format.EmptyBlobID() {
			t.Fatalf("%s CombineCatSortUniq(all-blank) ID = %s, want empty blob %s", format, csuEmpty.ID(), format.EmptyBlobID())
		}

		// Unreadable blob errors MUST propagate rather than silently discarding content.
		sentinelIOErr := errors.New("simulated storage read failure")
		unreadableObj, err := object.NewLazyObject(
			deterministicID(t, format, 99),
			object.KindBlob,
			brokenContent{size: 5, err: sentinelIOErr},
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := CombineConcatenate(ctx, format, unreadableObj, noteA); !errors.Is(err, sentinelIOErr) {
			t.Fatalf("CombineConcatenate(unreadable cur) = %v, want sentinelIOErr", err)
		}
		if _, err := CombineConcatenate(ctx, format, noteA, unreadableObj); !errors.Is(err, sentinelIOErr) {
			t.Fatalf("CombineConcatenate(unreadable incoming) = %v, want sentinelIOErr", err)
		}
		if _, err := CombineCatSortUniq(ctx, format, unreadableObj, noteA); !errors.Is(err, sentinelIOErr) {
			t.Fatalf("CombineCatSortUniq(unreadable cur) = %v, want sentinelIOErr", err)
		}
	}

	for _, mode := range []string{"overwrite", "OVERWRITE", "ignore", "Concatenate", "cat_sort_uniq"} {
		fn, err := ParseCombineMode(mode)
		if err != nil || fn == nil {
			t.Fatalf("ParseCombineMode(%q) = (%v, %v)", mode, fn, err)
		}
	}
	if _, err := ParseCombineMode("unknown"); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("ParseCombineMode(unknown) = %v, want ErrInvalidOptions", err)
	}
}

func TestStripspacePrepareMessageAndSeparatorRules(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-message-input", "REQ-notes-separator", "REQ-notes-stripspace")

	ctx := context.Background()

	// Stripspace treats only ' ', '\t', '\r', and '\n' as space, NOT '\v' or '\f'.
	vtLine := []byte("\n\n  keep\v\f  \t\r\n\n\nsecond\t \n\n")
	if got, want := string(whitespace.Stripspace(vtLine)), "  keep\v\f\n\nsecond\n"; got != want {
		t.Fatalf("Stripspace(VT/FF) = %q, want %q", got, want)
	}
	if got := whitespace.Stripspace([]byte("   \t\r\n\n  \n")); len(got) != 0 {
		t.Fatalf("Stripspace(all blank) = %q, want empty", string(got))
	}

	// Separator normalization rules (REQ-notes-separator): zero value "" means
	// literal empty separator; DefaultMessageOptions() / DefaultAppendOptions()
	// supply "\n".
	if got := NormalizeSeparator(""); got != "" {
		t.Fatalf("empty separator = %q, want empty", got)
	}
	if got := NormalizeSeparator("\n"); got != "\n" {
		t.Fatalf("LF separator = %q, want LF", got)
	}
	if got := NormalizeSeparator("---"); got != "---\n" {
		t.Fatalf("custom separator without LF = %q, want %q", got, "---\n")
	}
	if got := NormalizeSeparator("---\n"); got != "---\n" {
		t.Fatalf("custom separator with LF = %q, want %q", got, "---\n")
	}

	// Enum & MessageItem accessor coverage (StripspaceMode, MessageItemKind, defensive Data copy).
	if StripspaceNever != 0 || StripspaceNever.String() != "never" || !StripspaceNever.Valid() {
		t.Fatalf("StripspaceNever = (%d, %q, %v)", StripspaceNever, StripspaceNever.String(), StripspaceNever.Valid())
	}
	if StripspaceDefault.String() != "default" || !StripspaceDefault.Valid() {
		t.Fatalf("StripspaceDefault = (%q, %v)", StripspaceDefault.String(), StripspaceDefault.Valid())
	}
	if StripspaceAlways.String() != "always" || !StripspaceAlways.Valid() {
		t.Fatalf("StripspaceAlways = (%q, %v)", StripspaceAlways.String(), StripspaceAlways.Valid())
	}
	if badMode := StripspaceMode(99); badMode.Valid() || badMode.String() != "StripspaceMode(99)" {
		t.Fatalf("StripspaceMode(99) = (%q, %v)", badMode.String(), badMode.Valid())
	}
	if MessageLiteral.String() != "literal" || !MessageLiteral.Valid() {
		t.Fatalf("MessageLiteral = (%q, %v)", MessageLiteral.String(), MessageLiteral.Valid())
	}
	if MessageReuseBlob.String() != "reuse_blob" || !MessageReuseBlob.Valid() {
		t.Fatalf("MessageReuseBlob = (%q, %v)", MessageReuseBlob.String(), MessageReuseBlob.Valid())
	}
	if badKind := MessageItemKind(99); badKind.Valid() || badKind.String() != "MessageItemKind(99)" {
		t.Fatalf("MessageItemKind(99) = (%q, %v)", badKind.String(), badKind.Valid())
	}

	srcBuf := []byte("hello")
	litItem := LiteralMessage(srcBuf)
	srcBuf[0] = 'X'
	if litItem.Kind() != MessageLiteral || litItem.Blob() != nil || string(litItem.Data()) != "hello" {
		t.Fatalf("LiteralMessage accessors = (%v, %v, %q)", litItem.Kind(), litItem.Blob(), string(litItem.Data()))
	}
	mutData := litItem.Data()
	mutData[0] = 'Z'
	if string(litItem.Data()) != "hello" {
		t.Fatalf("MessageItem.Data() leaked internal buffer: %q", string(litItem.Data()))
	}

	reusedBlob := mustBlob(t, object.SHA1, "\n\nfirst-line\n\n\n\nsecond-line\n\n")
	reuseItem := ReuseBlobMessage(reusedBlob)
	if reuseItem.Kind() != MessageReuseBlob || reuseItem.Data() != nil || reuseItem.Blob().ID() != reusedBlob.ID() {
		t.Fatalf("ReuseBlobMessage accessors = (%v, %v, %v)", reuseItem.Kind(), reuseItem.Data(), reuseItem.Blob())
	}

	// Reuse alone defaults to no cleanup on reused blob.
	got, err := PrepareMessage(ctx, object.SHA1, []MessageItem{ReuseBlobMessage(reusedBlob)}, DefaultMessageOptions())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "\n\nfirst-line\n\n\n\nsecond-line\n\n" {
		t.Fatalf("PrepareMessage(-C default) = %q", string(got))
	}

	// Reuse followed by literal message cleans the whole accumulated buffer!
	got, err = PrepareMessage(ctx, object.SHA1, []MessageItem{
		ReuseBlobMessage(reusedBlob),
		LiteralMessage([]byte("third-line")),
	}, DefaultMessageOptions())
	if err != nil {
		t.Fatal(err)
	}
	if want := "first-line\n\nsecond-line\n\nthird-line\n"; string(got) != want {
		t.Fatalf("PrepareMessage(-C then -m) = %q, want %q", string(got), want)
	}

	// Literal message followed by reuse leaves the trailing reused fragment uncleaned!
	reusedTwo := mustBlob(t, object.SHA1, "\nsecond-line\n")
	got, err = PrepareMessage(ctx, object.SHA1, []MessageItem{
		LiteralMessage([]byte("first-line")),
		ReuseBlobMessage(reusedTwo),
	}, DefaultMessageOptions())
	if err != nil {
		t.Fatal(err)
	}
	if want := "first-line\n\n\nsecond-line\n"; string(got) != want {
		t.Fatalf("PrepareMessage(-m then -C) = %q, want %q", string(got), want)
	}

	// StripspaceAlways cleans reused blobs as well.
	got, err = PrepareMessage(ctx, object.SHA1, []MessageItem{ReuseBlobMessage(reusedBlob)}, MessageOptions{
		Stripspace: StripspaceAlways,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "first-line\n\nsecond-line\n"; string(got) != want {
		t.Fatalf("PrepareMessage(-C --stripspace) = %q, want %q", string(got), want)
	}

	// StripspaceNever + custom separator + NoSeparator.
	got, err = PrepareMessage(ctx, object.SHA1, []MessageItem{
		LiteralMessage([]byte("alpha")),
		LiteralMessage([]byte("beta")),
	}, MessageOptions{
		Separator:  "--",
		Stripspace: StripspaceNever,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "alpha--\nbeta"; string(got) != want {
		t.Fatalf("PrepareMessage(custom sep, no stripspace) = %q, want %q", string(got), want)
	}

	// Zero-value MessageOptions{} uses literal Separator "" and StripspaceNever!
	got, err = PrepareMessage(ctx, object.SHA1, []MessageItem{
		LiteralMessage([]byte("alpha")),
		LiteralMessage([]byte("beta")),
	}, MessageOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "alphabeta"; string(got) != want {
		t.Fatalf("PrepareMessage(zero MessageOptions) = %q, want %q", string(got), want)
	}

	// Reject non-blob reuse items (REQ-notes-message-input) and nil reuse items.
	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareMessage(ctx, object.SHA1, []MessageItem{ReuseBlobMessage(emptyTree)}, DefaultMessageOptions()); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("PrepareMessage(non-blob) = %v, want ErrUnexpectedObjectType", err)
	}
	if _, err := PrepareMessage(ctx, object.SHA1, []MessageItem{ReuseBlobMessage(nil)}, DefaultMessageOptions()); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("PrepareMessage(nil blob) = %v, want ErrInvalidOptions", err)
	}
	sha256Blob := mustBlob(t, object.SHA256, "mismatch")
	if _, err := PrepareMessage(ctx, object.SHA1, []MessageItem{ReuseBlobMessage(sha256Blob)}, DefaultMessageOptions()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("PrepareMessage(format mismatch) = %v, want ErrFormatMismatch", err)
	}
}

func TestRapidStripspaceAndCatSortUniqProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-notes-stripspace", "REQ-notes-sort-uniq")

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.SliceOfN(rapid.SampledFrom([]byte{'a', 'b', ' ', '\t', '\r', '\n', '\x00', 'z'}), 0, 64).Draw(rt, "raw")
		cleaned := whitespace.Stripspace(raw)

		// Stripspace is idempotent.
		if again := whitespace.Stripspace(cleaned); !bytes.Equal(cleaned, again) {
			rt.Fatalf("Stripspace not idempotent: %q vs %q", string(cleaned), string(again))
		}
		if len(cleaned) > 0 {
			if cleaned[0] == '\n' {
				rt.Fatalf("Stripspace left leading blank line: %q", string(cleaned))
			}
			if cleaned[len(cleaned)-1] != '\n' {
				rt.Fatalf("Stripspace missing trailing LF: %q", string(cleaned))
			}
			if bytes.Contains(cleaned, []byte("\n\n\n")) {
				rt.Fatalf("Stripspace left >1 consecutive blank line: %q", string(cleaned))
			}
			if len(cleaned) >= 2 && cleaned[len(cleaned)-2] == '\n' {
				rt.Fatalf("Stripspace left trailing blank line: %q", string(cleaned))
			}
		}

		// CombineCatSortUniq is commutative and idempotent!
		raw2 := rapid.SliceOfN(rapid.SampledFrom([]byte{'a', 'b', 'c', '\n', '\x00'}), 0, 48).Draw(rt, "raw2")
		b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(raw))
		if err != nil {
			rt.Fatal(err)
		}
		b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(raw2))
		if err != nil {
			rt.Fatal(err)
		}
		ab, err := CombineCatSortUniq(ctx, object.SHA1, b1, b2)
		if err != nil {
			rt.Fatal(err)
		}
		ba, err := CombineCatSortUniq(ctx, object.SHA1, b2, b1)
		if err != nil {
			rt.Fatal(err)
		}
		if ab.ID() != ba.ID() {
			rt.Fatalf("CombineCatSortUniq not commutative: %s vs %s", ab.ID(), ba.ID())
		}
		abab, err := CombineCatSortUniq(ctx, object.SHA1, ab, ab)
		if err != nil {
			rt.Fatal(err)
		}
		if abab.ID() != ab.ID() {
			rt.Fatalf("CombineCatSortUniq not idempotent: %s vs %s", abab.ID(), ab.ID())
		}
		outBytes, err := object.ReadAll(ctx, ab)
		if err != nil {
			rt.Fatal(err)
		}
		if bytes.IndexByte(outBytes, 0) >= 0 {
			rt.Fatalf("CombineCatSortUniq output retained NUL byte: %q", string(outBytes))
		}
		if len(outBytes) > 0 {
			lines := strings.Split(strings.TrimSuffix(string(outBytes), "\n"), "\n")
			for i, ln := range lines {
				if ln == "" {
					rt.Fatalf("CombineCatSortUniq retained empty line at %d", i)
				}
				if i > 0 && lines[i-1] >= ln {
					rt.Fatalf("CombineCatSortUniq lines not strictly sorted/unique: %q >= %q", lines[i-1], ln)
				}
			}
		}
	})
}
