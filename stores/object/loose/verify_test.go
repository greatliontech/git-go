package objloose

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/object"
)

func TestVerifyLooseFileAndVerifyPhysical(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "objects")
	s, err := Open(context.Background(), dir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("verify\n"))
	if err := s.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}
	rep, err := s.VerifyPhysical(ctx)
	if err != nil || !rep.OK() || len(rep.CheckedLoose) != 1 {
		t.Fatalf("VerifyPhysical = (%+v, %v)", rep, err)
	}
	var gotCopies int
	repOpts, err := s.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{
		OnRawCopy: func(_ context.Context, _ string, _ uint64, id object.ID, decl []byte, payload []byte) error {
			if id == b.ID() && string(decl) == "blob" && string(payload) == "verify\n" {
				gotCopies++
			}
			return nil
		},
	})
	if err != nil || !repOpts.OK() || gotCopies != 1 {
		t.Fatalf("VerifyPhysicalWithOptions = (%+v, %v), gotCopies=%d", repOpts, err, gotCopies)
	}
	missingPath := filepath.Join(dir, "00", "missing")
	var missingRep object.VerifyReport
	if err := VerifyLooseFile(ctx, object.SHA1, missingPath, b.ID(), &missingRep); err != nil {
		t.Fatalf("VerifyLooseFile(missing): %v", err)
	}
	if len(missingRep.Findings) != 1 || missingRep.Findings[0].Status != object.StatusConcurrentlyReplaced {
		t.Fatalf("expected StatusConcurrentlyReplaced finding, got %+v", missingRep.Findings)
	}
	p, _ := ObjectPath(dir, b.ID())
	_ = os.Chmod(p, 0o644)
	_ = os.WriteFile(p, []byte("corrupt"), 0o444)
	badRep, err := s.VerifyPhysical(ctx)
	if err != nil || badRep.OK() {
		t.Fatalf("VerifyPhysical on corrupt file = (%+v, %v)", badRep, err)
	}
}
