package objpack_test

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/stores/object/pack"
)

type fixedExportClock struct {
	now  time.Time
	step time.Duration
}

func (c fixedExportClock) Now() time.Time      { return c.now }
func (c fixedExportClock) Step() time.Duration { return c.step }

func TestExportPacksWithInjectedClock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilExportErr *objpack.ExportPacksError
	if nilExportErr.Error() != "<nil>" || nilExportErr.Unwrap() != nil {
		t.Fatalf("nil ExportPacksError = (%q, %v)", nilExportErr.Error(), nilExportErr.Unwrap())
	}
	defExp := objpack.DefaultExportOptions()
	if defExp.IndexVersion != 2 || defExp.WriteOptions.Window != 10 || defExp.WriteOptions.CompressionLevel == 0 {
		t.Fatalf("DefaultExportOptions() = %+v", defExp)
	}

	src, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("export-pack payload 1\n")))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("export-pack payload 2\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Persist(ctx, b1, b2); err != nil {
		t.Fatal(err)
	}

	injectedNow := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)
	outDir := t.TempDir()
	expRes, err := objpack.ExportPacks(ctx, src, objpack.ExportOptions{
		DestPrefix:        filepath.Join(outDir, "pack"),
		IDs:               []object.ID{b1.ID(), b2.ID()},
		Clock:             fixedExportClock{now: injectedNow, step: time.Second},
		WriteReverseIndex: true,
		WriteMtimes:       true,
		Keep:              true,
		KeepNote:          "exported test pack",
	})
	if err != nil {
		t.Fatalf("ExportPacks: %v", err)
	}
	if len(expRes.Packs) != 1 {
		t.Fatalf("ExportPacks count = %d, want 1", len(expRes.Packs))
	}
	rec := expRes.Packs[0]
	for _, p := range []string{rec.PackPath, rec.IndexPath, rec.ReversePath, rec.MtimesPath, rec.KeepPath} {
		fi, statErr := os.Stat(p)
		if statErr != nil {
			t.Fatalf("stat %s: %v", p, statErr)
		}
		if !fi.ModTime().Truncate(time.Second).Equal(injectedNow) {
			t.Fatalf("%s ModTime = %v, want %v", p, fi.ModTime(), injectedNow)
		}
	}

	idxBytes, err := os.ReadFile(rec.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	decodedIdx, err := pack.DecodeIndex(object.SHA1, idxBytes)
	if err != nil {
		t.Fatal(err)
	}
	mtimesBytes, err := os.ReadFile(rec.MtimesPath)
	if err != nil {
		t.Fatal(err)
	}
	epochs, err := pack.DecodeMtimes(decodedIdx, mtimesBytes)
	if err != nil {
		t.Fatalf("DecodeMtimes: %v", err)
	}
	wantEpoch := uint32(injectedNow.Unix())
	if !slices.Equal(epochs, []uint32{wantEpoch, wantEpoch}) {
		t.Fatalf("DecodeMtimes = %v, want [%d, %d]", epochs, wantEpoch, wantEpoch)
	}

	// WriteOptions.MaxPackSize = math.MaxInt64 exports cleanly as a single pack.
	clampDir := t.TempDir()
	wMaxOpts := pack.DefaultWriteOptions()
	wMaxOpts.MaxPackSize = math.MaxInt64
	clampRes, err := objpack.ExportPacks(ctx, src, objpack.ExportOptions{
		DestPrefix:   filepath.Join(clampDir, "pack"),
		IDs:          []object.ID{b1.ID(), b2.ID()},
		WriteOptions: wMaxOpts,
	})
	if err != nil {
		t.Fatalf("ExportPacks(MaxPackSize=MaxInt64) failed: %v", err)
	}
	if len(clampRes.Packs) != 1 {
		t.Fatalf("ExportPacks(MaxPackSize=MaxInt64) packs = %d, want 1", len(clampRes.Packs))
	}
}
