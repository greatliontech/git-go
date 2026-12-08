package objpack_test

import (
	"context"
	"os"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func TestPackVerifyPhysicalValidAndCorrupt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	ps, err := objpack.Open(context.Background(), dir, object.SHA1, objpack.Options{WriteReverseIndex: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("verify-pack\n"))
	if err := ps.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}
	rep, err := ps.VerifyPhysical(ctx)
	if err != nil || !rep.OK() || len(rep.CheckedPacks) != 1 {
		t.Fatalf("VerifyPhysical(valid) = (%+v, %v)", rep, err)
	}
	var gotPacked int
	repOpts, err := ps.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{
		OnRawCopy: func(_ context.Context, _ string, _ uint64, id object.ID, decl []byte, payload []byte) error {
			if id == b.ID() && string(decl) == "blob" && string(payload) == "verify-pack\n" {
				gotPacked++
			}
			return nil
		},
	})
	if err != nil || !repOpts.OK() || gotPacked != 1 {
		t.Fatalf("VerifyPhysicalWithOptions(valid) = (%+v, %v), gotPacked=%d", repOpts, err, gotPacked)
	}

	pf := ps.Packfiles()[0]
	_ = os.Chmod(pf.PackPath(), 0o644)
	_ = os.WriteFile(pf.PackPath(), []byte("corrupt-pack"), 0o444)
	badRep, err := ps.VerifyPhysical(ctx)
	if err != nil || badRep.OK() {
		t.Fatalf("VerifyPhysical(corrupt) = (%+v, %v)", badRep, err)
	}
}
