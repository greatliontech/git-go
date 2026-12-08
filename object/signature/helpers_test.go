package signature_test

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
)

const (
	testPGPArmor = "-----BEGIN PGP SIGNATURE-----\nVersion: GnuPG v2\n\niQEzBAABCAAdFiEEexample==\n=abcd\n-----END PGP SIGNATURE-----\n"
	testPGPMsg   = "-----BEGIN PGP MESSAGE-----\n\niQEzBAABCAAdFiEEmsg==\n-----END PGP MESSAGE-----\n"
	testX509Sig  = "-----BEGIN SIGNED MESSAGE-----\nMIIDexampleX509==\n-----END SIGNED MESSAGE-----\n"
	testSSHSig   = "-----BEGIN SSH SIGNATURE-----\nU1NIU0lHAAAAAQAAADMAAAALc3NoLWVkMjU1MTk=\n-----END SSH SIGNATURE-----\n"
)

func sampleIdentity() object.Identity {
	return object.Identity{
		Name:  "Alice Developer",
		Email: "alice@example.com",
		When: object.RecordedTime{
			Seconds:       1700000000,
			OffsetMinutes: 120,
		},
	}
}

func mustTestBlob(t testing.TB, format object.Format, data string) object.Blob {
	t.Helper()
	b, err := object.NewBlob(context.Background(), format, object.NewStringContent(data))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	return b
}

func readAllObjectBytes(t testing.TB, ctx context.Context, obj object.Object) []byte {
	t.Helper()
	rc, err := obj.Open(ctx)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return data
}

func buildTestCommit(t testing.TB, format object.Format, msg string) object.Commit {
	t.Helper()
	ctx := context.Background()
	blob := mustTestBlob(t, format, "payload\n")
	entry, err := object.NewEntry("file.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	tree, err := object.NewTree(ctx, format, []object.Entry{entry})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	ident := sampleIdentity()
	commit, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	return commit
}

type customInvalidFormat struct {
	name   string
	blocks []signature.ArmorBlock
}

func (f customInvalidFormat) Name() string                        { return f.name }
func (f customInvalidFormat) ArmorBlocks() []signature.ArmorBlock { return f.blocks }

type testObjectStore struct {
	objs map[object.ID]object.Object
}

func (s *testObjectStore) Format() object.Format { return object.SHA1 }

func (s *testObjectStore) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := s.objs[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func assertHeaderSignaturesEqual(t testing.TB, got, want []signature.HeaderSignature) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("HeaderSignatures len = %d (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i].Header != want[i].Header || !bytes.Equal(got[i].Signature, want[i].Signature) {
			t.Fatalf("HeaderSignatures[%d] = (%q, %q), want (%q, %q)", i, got[i].Header, got[i].Signature, want[i].Header, want[i].Signature)
		}
	}
}
