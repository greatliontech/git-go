package objpack_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func TestIndexPackStandalone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("expected IndexPack with nil context to panic")
			}
			if msg, ok := r.(string); !ok || !strings.Contains(msg, "nil context.Context in IndexPack") {
				t.Fatalf("unexpected panic value: %v", r)
			}
		}()
		var nilCtx context.Context
		_, _ = objpack.IndexPack(nilCtx, objpack.StandaloneIndexOptions{})
	}()

	src, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("index-pack payload 1\n")))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("index-pack payload 2\n")))
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Persist(ctx, b1, b2); err != nil {
		t.Fatal(err)
	}
	pf := src.Packfiles()[0]

	outDir := t.TempDir()
	customIdxPath := filepath.Join(outDir, "standalone.idx")
	packSum, err := objpack.IndexPack(ctx, objpack.StandaloneIndexOptions{
		PackPath:          pf.PackPath(),
		Format:            object.SHA1,
		IndexPath:         customIdxPath,
		WriteReverseIndex: true,
	})
	if err != nil {
		t.Fatalf("IndexPack: %v", err)
	}
	if packSum != pf.PackChecksum() {
		t.Fatalf("IndexPack checksum = %s, want %s", packSum, pf.PackChecksum())
	}
	if _, err := os.Stat(customIdxPath); err != nil {
		t.Fatalf("stat customIdxPath: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "standalone.rev")); err != nil {
		t.Fatalf("stat standalone.rev: %v", err)
	}

	if _, err := objpack.IndexPack(ctx, objpack.StandaloneIndexOptions{
		PackPath: filepath.Join(outDir, "not-a-pack-ext"),
		Format:   object.SHA1,
	}); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("IndexPack without .pack suffix = %v, want ErrInvalidOptions", err)
	}
}
