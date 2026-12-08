package filetree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/greatliontech/git-go/lib/fsio"
)

func TestOpenOSAdmissionAndCreateRoot(t *testing.T) {
	t.Parallel()

	for _, badRoot := range []string{"", "bad\x00root"} {
		_, err := OpenOS(badRoot, OSOptions{})
		if !errors.Is(err, ErrStorageFailure) || !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("OpenOS(%q) = %v, want ErrStorageFailure wrapping os.ErrInvalid", badRoot, err)
		}
	}

	dir := t.TempDir()
	nestedRoot := filepath.Join(dir, "a", "b", "root")
	if _, err := OpenOS(nestedRoot, OSOptions{}); !errors.Is(err, ErrStorageFailure) {
		t.Fatalf("OpenOS(missing root, CreateRoot=false) = %v, want ErrStorageFailure", err)
	}

	tr, err := OpenOS(nestedRoot, OSOptions{CreateRoot: true, Perm: fsio.SharedPerm{Kind: fsio.SharedPermGroup}})
	if err != nil {
		// On non-Unix platforms OpenOS returns errUnsupportedPlatform after creating root.
		if !errors.Is(err, ErrStorageFailure) {
			t.Fatalf("OpenOS(CreateRoot=true) = %v, want nil or ErrStorageFailure", err)
		}
	} else {
		t.Cleanup(func() { _ = tr.Close() })
		if tr.RootPath() == "" {
			t.Fatal("expected non-empty RootPath")
		}
	}
	if st, stErr := os.Stat(nestedRoot); stErr != nil || !st.IsDir() {
		t.Fatalf("expected CreateRoot=true to create directory %q: %v", nestedRoot, stErr)
	}

	regRoot := filepath.Join(dir, "existing-regular")
	if err := os.WriteFile(regRoot, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, openErr := OpenOS(regRoot, OSOptions{CreateRoot: true})
	if !errors.Is(openErr, ErrStorageFailure) || errors.Is(openErr, fsio.ErrBrokenFence) {
		t.Fatalf("OpenOS(regFile, CreateRoot=true) = %v, want ErrStorageFailure without fsio.ErrBrokenFence", openErr)
	}

	if runtime.GOOS != "windows" && tr != nil {
		ctx := context.Background()
		if err := tr.PublishFile(ctx, "creds", []byte("secret\n"), WriteOptions{OwnerOnly: true}); err != nil {
			t.Fatalf("PublishFile(OwnerOnly=true): %v", err)
		}
		st, err := tr.Lstat(ctx, "creds")
		if err != nil || st.Mode.Perm() != 0o600 {
			t.Fatalf("OSTree OwnerOnly Lstat = (%+v, %v), want 0600", st, err)
		}
	}
}
