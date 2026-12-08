package files_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestLooseCodec(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-reference-files-direct-write",
		"REQ-reference-files-symbolic-write",
		"REQ-reference-files-direct-read",
		"REQ-reference-files-symbolic-read",
	)

	ctx := context.Background()
	c1 := hexID(t, object.SHA1, 'a')

	// Direct round-trip + uppercase + trailing suffix leniency on read.
	raw, err := files.FormatLoose(object.SHA1, reference.MustDirect(c1))
	if err != nil || string(raw) != c1.String()+"\n" {
		t.Fatalf("FormatLoose direct = (%q, %v)", raw, err)
	}
	upperPayload := []byte(strings.ToUpper(c1.String()) + " extra suffix\n")
	got, err := files.ParseLoose(ctx, object.SHA1, "refs/heads/main", upperPayload, nil)
	if err != nil || !got.IsDirect() || got.TargetID() != c1 {
		t.Fatalf("ParseLoose uppercase+suffix = (%v, %v)", got, err)
	}

	// Symbolic round-trip + whitespace trimming.
	symRaw, err := files.FormatLoose(object.SHA1, reference.MustSymbolic(reference.MustNewName("refs/heads/main")))
	if err != nil || string(symRaw) != "ref: refs/heads/main\n" {
		t.Fatalf("FormatLoose symbolic = (%q, %v)", symRaw, err)
	}
	symGot, err := files.ParseLoose(ctx, object.SHA1, "HEAD", []byte("ref:\t  refs/heads/main\r\n"), nil)
	if err != nil || !symGot.IsSymbolic() || symGot.Target().String() != "refs/heads/main" {
		t.Fatalf("ParseLoose symbolic = (%v, %v)", symGot, err)
	}

	// Null ID, empty/NUL symbolic target, and validator-rejected symbolic target fail
	// ordinary ParseLoose as corrupt, while wire-valid custom symbolic targets succeed
	// when v == nil and ParseLooseLexical preserves raw IDs, suffixes, and symbolic targets.
	nullPayload := []byte(strings.Repeat("0", 40) + "\n")
	if _, err := files.ParseLoose(ctx, object.SHA1, "refs/heads/main", nullPayload, nil); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("ParseLoose null ID = %v, want ErrCorrupt", err)
	}
	customSym, err := files.ParseLoose(ctx, object.SHA1, "MAIN", []byte("ref: channels/stable\n"), nil)
	if err != nil || !customSym.IsSymbolic() || customSym.Target().String() != "channels/stable" {
		t.Fatalf("ParseLoose zero-validator custom symbolic = (%v, %v)", customSym, err)
	}
	if _, err := files.ParseLoose(ctx, object.SHA1, "HEAD", []byte("ref: a\x00b\n"), nil); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("ParseLoose wire-invalid symbolic = %v, want ErrCorrupt", err)
	}
	denyFOO := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.StoredTarget == "FOO" {
			return &reference.InvalidNameError{Name: "FOO", Reason: "denied"}
		}
		return nil
	})
	if _, err := files.ParseLoose(ctx, object.SHA1, "HEAD", []byte("ref: FOO\n"), denyFOO); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("ParseLoose validator-denied symbolic = %v, want ErrCorrupt", err)
	}
	lexNull, ok := files.ParseLooseLexical(object.SHA1, nullPayload)
	if !ok || lexNull.IsSymbolic || !lexNull.DirectID.IsNull() || string(lexNull.DirectSuffix) != "\n" {
		t.Fatalf("ParseLooseLexical null ID = (%+v, %v)", lexNull, ok)
	}
	lexSym, ok := files.ParseLooseLexical(object.SHA1, []byte("ref: refs/heads/a\x00b  "))
	if !ok || !lexSym.IsSymbolic || lexSym.SymTarget != "refs/heads/a\x00b" || lexSym.SymTrimmedTrailing != 2 || lexSym.SymLastByte != ' ' {
		t.Fatalf("ParseLooseLexical symbolic = (%+v, %v)", lexSym, ok)
	}
}

func FuzzFilesCodecsRoundTripAndDamage(f *testing.F) {
	f.Add([]byte("ref: refs/heads/main\n"))
	f.Add([]byte("# pack-refs with: sorted \n"))
	f.Add([]byte("corrupt-bytes"))

	f.Fuzz(func(t *testing.T, raw []byte) {
		ctx := context.Background()

		// Arbitrary bytes never panic in loose, packed, or transfer-temp parsers.
		_, _ = files.ParseLoose(ctx, object.SHA1, "HEAD", raw, nil)
		_, _ = files.ParseLooseLexical(object.SHA1, raw)
		_, _ = files.ParsePackedRefs(ctx, object.SHA1, raw, nil)
		_, _ = files.DecodeTransferTemp(object.SHA1, ".tmp-renamed-log-fuzz", raw)
	})
}

func TestLooseCodecRapidProperties(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		format := object.SHA1
		if rapid.Bool().Draw(rt, "sha256") {
			format = object.SHA256
		}
		var val reference.Value
		if rapid.Bool().Draw(rt, "symbolic") {
			branch := rapid.StringMatching(`[a-z0-9_-]{1,16}`).Draw(rt, "branch")
			val = reference.MustSymbolic(reference.MustNewName("refs/heads/" + branch))
		} else {
			ch := byte('1' + rapid.IntRange(0, 8).Draw(rt, "digit"))
			id, err := object.ParseID(format, strings.Repeat(string(ch), format.HexSize()))
			if err != nil {
				rt.Fatal(err)
			}
			val = reference.MustDirect(id)
		}

		encoded, err := files.FormatLoose(format, val)
		if err != nil {
			rt.Fatalf("FormatLoose: %v", err)
		}
		decoded, err := files.ParseLoose(ctx, format, "HEAD", encoded, nil)
		if err != nil || decoded != val {
			rt.Fatalf("ParseLoose round-trip = (%v, %v), want %v", decoded, err, val)
		}
	})
}
