package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
)

func TestShowcase(t *testing.T) {
	ctx := context.Background()
	var out bytes.Buffer
	if err := run(ctx, &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	got := out.String()
	if got == "" {
		t.Fatal("expected non-empty showcase output")
	}

	for _, want := range []string{
		`sig_format=attestation-ed25519 signed=true valid=true signer="Provenance Builder <builder@example.com>"`,
		"extra_schema=slsa-provenance-v1",
		"packfiles=1",
		"fanout_sharded=true",
		"attestation_verified=true",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
}

func TestTamperDetectionAndMuxUnsupportedFormat(t *testing.T) {
	ctx := context.Background()
	attestFormat, err := signature.NewArmorFormat(formatName, signature.ArmorBlock{
		OpenMarker:  armorOpenMarker,
		CloseMarker: armorCloseMarker,
	})
	if err != nil {
		t.Fatal(err)
	}
	formats := append(signature.DefaultFormats(), attestFormat)

	seedA := sha256.Sum256([]byte("signer-a"))
	seedB := sha256.Sum256([]byte("signer-b"))
	privA := ed25519.NewKeyFromSeed(seedA[:])
	pubB := ed25519.NewKeyFromSeed(seedB[:]).Public().(ed25519.PublicKey)

	blob, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent("payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	ent, err := object.NewEntry("file.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := object.NewTree(ctx, object.SHA256, []object.Entry{ent})
	if err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{
		Name:  "Builder",
		Email: "builder@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	unsigned, err := object.NewCommit(ctx, object.SHA256, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("signed commit\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := signature.SignCommit(ctx, unsigned, newEd25519ArmorSigner(privA), formats...)
	if err != nil {
		t.Fatal(err)
	}

	// Wrong public key rejects signature cleanly (Valid == false).
	wrongKeyMux := signature.MuxVerifier(map[string]signature.Verifier{
		formatName: newEd25519ArmorVerifier(pubB, "Wrong Key"),
	})
	verdict, err := signature.Verify(ctx, signed, wrongKeyMux, formats...)
	if err != nil {
		t.Fatalf("Verify with wrong key returned unexpected error: %v", err)
	}
	if !verdict.Signed || verdict.Valid {
		t.Fatalf("expected Signed=true Valid=false on wrong key, got %+v", verdict)
	}

	// Empty MuxVerifier surfaces ErrUnsupportedFormat for unregistered custom envelope.
	emptyMux := signature.MuxVerifier(nil)
	if _, err := signature.Verify(ctx, signed, emptyMux, formats...); !errors.Is(err, signature.ErrUnsupportedFormat) {
		t.Fatalf("expected ErrUnsupportedFormat, got %v", err)
	}
}
