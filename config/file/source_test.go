package file_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestLoadFileAndLoadTreeFile(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-file-read",
		"REQ-config-optional-sources",
		"REQ-config-origin",
		"REQ-config-read-outcomes",
		"REQ-config-read-live",
	)

	dir := t.TempDir()
	missingPath := filepath.Join(dir, "missing-config")

	// Absent optional file contributes no entries and does not create the file.
	src, found, err := cfgfile.Load(context.Background(), missingPath, config.ScopeGlobal, true)
	if err != nil {
		t.Fatalf("LoadFile optional missing: %v", err)
	}
	if found || len(src.Entries) != 0 {
		t.Fatalf("found=%v entries=%+v, want false and empty", found, src.Entries)
	}
	if _, statErr := os.Stat(missingPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("optional LoadFile created %s", missingPath)
	}

	// Absent required file fails with ErrStorageFailure.
	_, _, err = cfgfile.Load(context.Background(), missingPath, config.ScopeLocal, false)
	if !errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("LoadFile required missing err = %v, want ErrStorageFailure", err)
	}

	// Present valid file parses with Scope, OriginKindFile, Name, and physical lines.
	cfgPath := writeTempConfigFile(t, dir, "config", "[core]\n\tbare = false\n\trepositoryformatversion = 0\n")
	src, found, err = cfgfile.Load(context.Background(), cfgPath, config.ScopeLocal, false)
	if err != nil || !found {
		t.Fatalf("LoadFile valid: found=%v err=%v", found, err)
	}
	if len(src.Entries) != 2 || src.Entries[0].Origin.Line != 2 || src.Entries[1].Origin.Line != 3 {
		t.Fatalf("LoadFile entries = %+v", src.Entries)
	}

	// Reading os.DevNull and a symlink to os.DevNull succeeds with found=true and empty entries.
	src, found, err = cfgfile.Load(context.Background(), os.DevNull, config.ScopeGlobal, false)
	if err != nil || !found || len(src.Entries) != 0 {
		t.Fatalf("LoadFile(os.DevNull): found=%v entries=%+v err=%v, want found=true empty nil", found, src.Entries, err)
	}
	if runtime.GOOS != "windows" {
		nullLink := filepath.Join(dir, "gitconfig-null-link")
		if err := os.Symlink(os.DevNull, nullLink); err == nil {
			src, found, err = cfgfile.Load(context.Background(), nullLink, config.ScopeGlobal, false)
			if err != nil || !found || len(src.Entries) != 0 {
				t.Fatalf("LoadFile(symlink->os.DevNull): found=%v entries=%+v err=%v, want found=true empty nil", found, src.Entries, err)
			}
		}
	}

	// Reading a directory fails with ErrStorageFailure.
	_, _, err = cfgfile.Load(context.Background(), dir, config.ScopeLocal, true)
	if !errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("LoadFile on directory err = %v, want ErrStorageFailure", err)
	}

	// Malformed syntax fails with ErrInvalidConfig.
	badPath := writeTempConfigFile(t, dir, "bad", "[core\n\tbare = true\n")
	_, _, err = cfgfile.Load(context.Background(), badPath, config.ScopeLocal, false)
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("LoadFile malformed err = %v, want ErrInvalidConfig", err)
	}

	// Cancelled context fails before touching storage.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = cfgfile.Load(cancelCtx, cfgPath, config.ScopeLocal, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("LoadFile cancelled err = %v, want context.Canceled", err)
	}

	// LoadTreeFile over MemTree.
	memTree := filetree.NewMem(filetree.MemOptions{})
	src, found, err = cfgfile.LoadTreeFile(context.Background(), memTree, "config", "/repo/.git/config", config.ScopeLocal, true)
	if err != nil || found || len(src.Entries) != 0 {
		t.Fatalf("LoadTreeFile optional missing: found=%v entries=%+v err=%v", found, src.Entries, err)
	}
	_, _, err = cfgfile.LoadTreeFile(context.Background(), memTree, "config", "/repo/.git/config", config.ScopeLocal, false)
	if !errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("LoadTreeFile required missing err = %v, want ErrStorageFailure", err)
	}
	if err := memTree.AddFile(context.Background(), "config", []byte("[user]\n\tname = Alice\n"), filetree.WriteOptions{}); err != nil {
		t.Fatalf("AddFile: %v", err)
	}
	src, found, err = cfgfile.LoadTreeFile(context.Background(), memTree, "config", "/repo/.git/config", config.ScopeLocal, false)
	if err != nil || !found || len(src.Entries) != 1 || src.Entries[0].Value != "Alice" || src.Entries[0].Origin.Name != "/repo/.git/config" {
		t.Fatalf("LoadTreeFile valid: found=%v src=%+v err=%v", found, src, err)
	}

	// LoadTreeFile accepts a narrow filetree.Opener without full Tree write capabilities.
	narrowOpener := filetree.OpenerFunc(func(_ context.Context, path string) (io.ReadCloser, error) {
		if path == "narrow.cfg" {
			return io.NopCloser(strings.NewReader("[user]\n\temail = alice@example.com\n")), nil
		}
		return nil, &filetree.NoEntryError{Path: path, Reason: "missing"}
	})
	src, found, err = cfgfile.LoadTreeFile(context.Background(), narrowOpener, "narrow.cfg", "", config.ScopeLocal, false)
	if err != nil || !found || len(src.Entries) != 1 || src.Entries[0].Value != "alice@example.com" || src.Entries[0].Origin.Name != "narrow.cfg" {
		t.Fatalf("LoadTreeFile narrow Opener: found=%v src=%+v err=%v", found, src, err)
	}

	// Context cancellation raised during stream Read passes through unwrapped (not ErrStorageFailure).
	cancelReadOpener := filetree.OpenerFunc(func(_ context.Context, _ string) (io.ReadCloser, error) {
		return io.NopCloser(errReader{err: context.Canceled}), nil
	})
	_, _, err = cfgfile.LoadTreeFile(context.Background(), cancelReadOpener, "cancel.cfg", "", config.ScopeLocal, false)
	if !errors.Is(err, context.Canceled) || errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("LoadTreeFile stream cancel err = %v, want context.Canceled without ErrStorageFailure", err)
	}
}

type errReader struct {
	err error
}

func (r errReader) Read(_ []byte) (int, error) {
	return 0, r.err
}
