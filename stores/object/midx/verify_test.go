package objmidx_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/object/midx"
)

func TestMIDXVerifyPhysicalAbsentAndCorrupt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	ms, err := objmidx.Open(context.Background(), dir, object.SHA1, nil, objmidx.Options{SharedPerm: fsio.SharedPerm{}})
	if err != nil {
		t.Fatal(err)
	}

	repAbsent, err := object.VerifyPhysical(ctx, ms)
	if err != nil || !repAbsent.OK() || len(repAbsent.Findings) != 1 || repAbsent.Findings[0].Status != object.StatusUnavailable {
		t.Fatalf("VerifyPhysical(absent) = (%+v, %v)", repAbsent, err)
	}
	repMIDXAbsent, err := ms.VerifyMIDX(ctx)
	if err != nil || len(repMIDXAbsent.Findings) != 1 {
		t.Fatalf("VerifyMIDX(absent) = (%+v, %v)", repMIDXAbsent, err)
	}
	repCompAbsent, err := ms.VerifyCompositePhysical(ctx)
	if err != nil || len(repCompAbsent.Findings) != 0 {
		t.Fatalf("VerifyCompositePhysical(absent) = (%+v, %v), want 0 findings", repCompAbsent, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "multi-pack-index"), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	repCorrupt, err := ms.VerifyPhysical(ctx)
	if err != nil || repCorrupt.OK() {
		t.Fatalf("VerifyPhysical(corrupt) = (%+v, %v)", repCorrupt, err)
	}
}
