package fsio

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"pgregory.net/rapid"
)

func TestSharedPermAndEnsureDir(t *testing.T) {
	t.Parallel()

	if !(SharedPerm{}).IsUmask() {
		t.Fatal("zero SharedPerm must report IsUmask() == true")
	}
	if (SharedPerm{Kind: SharedPermGroup}).IsUmask() {
		t.Fatal("SharedPermGroup must report IsUmask() == false")
	}

	if got := CalcSharedPerm(SharedPerm{}, 0o644, false); got != 0o644 {
		t.Fatalf("umask file mode = %o, want 0644", got)
	}
	if got := CalcSharedPerm(SharedPerm{Kind: SharedPermGroup}, 0o644, false); got != 0o664 {
		t.Fatalf("group file mode (0644) = %o, want 0664", got)
	}
	if got := CalcSharedPerm(SharedPerm{Kind: SharedPermGroup}, 0o444, false); got != 0o444 {
		t.Fatalf("group read-only file mode (0444) = %o, want 0444", got)
	}
	if got := CalcSharedPerm(SharedPerm{Kind: SharedPermEverybody}, 0o600, false); got != 0o664 {
		t.Fatalf("everybody file mode (0600) = %o, want 0664", got)
	}
	if got := CalcSharedPerm(SharedPerm{Kind: SharedPermExact, Mode: 0o640}, 0o444, false); got != 0o440 {
		t.Fatalf("exact 0640 read-only mode (0444) = %o, want 0440", got)
	}
	if got := CalcSharedPerm(SharedPerm{Kind: SharedPermExact, Mode: 0o640}, 0o755, false); got != 0o750 {
		t.Fatalf("exact 0640 executable mode (0755) = %o, want 0750", got)
	}
	if got := CalcSharedPerm(SharedPerm{Kind: 99}, 0o640, false); got != 0o640 {
		t.Fatalf("unknown SharedPermKind = %o, want unchanged 0640", got)
	}
	dirMode := CalcSharedPerm(SharedPerm{Kind: SharedPermGroup}, 0o755, true)
	if dirMode&os.ModeSetgid == 0 || (dirMode&0o777) != 0o775 {
		t.Fatalf("group dir mode = %v (%o), want setgid + 0775", dirMode, dirMode&0o777)
	}

	if err := EnsureDir("", SharedPerm{}); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("EnsureDir(\"\") = %v, want os.ErrInvalid", err)
	}
	if err := EnsureDir("bad\x00dir", SharedPerm{}); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("EnsureDir(nul) = %v, want os.ErrInvalid", err)
	}

	root := t.TempDir()
	nested := filepath.Join(root, "a", "b", "c")
	if err := EnsureDir(nested, SharedPerm{Kind: SharedPermEverybody}); err != nil {
		t.Fatalf("EnsureDir: %v", err)
	}
	// Idempotent second call on existing directory.
	if err := EnsureDir(nested, SharedPerm{Kind: SharedPermEverybody}); err != nil {
		t.Fatalf("EnsureDir existing: %v", err)
	}
	info, err := os.Stat(nested)
	if err != nil || !info.IsDir() {
		t.Fatalf("Stat(%q) = %v, %v", nested, info, err)
	}

	blocker := filepath.Join(root, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(blocker, SharedPerm{}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("EnsureDir on regular file = %v, want os.ErrExist", err)
	}
	if err := EnsureDir(filepath.Join(blocker, "child"), SharedPerm{}); err == nil {
		t.Fatal("EnsureDir under regular file succeeded, want error")
	}
	if err := ChmodCreatedDir("", SharedPerm{}); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("ChmodCreatedDir(\"\") = %v, want os.ErrInvalid", err)
	}
	if err := ChmodCreatedDir(blocker, SharedPerm{Kind: SharedPermGroup}); err == nil {
		t.Fatal("ChmodCreatedDir on regular file succeeded, want error")
	}
	mkCreated := filepath.Join(root, "mkdir-created")
	if err := os.Mkdir(mkCreated, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ChmodCreatedDir(mkCreated, SharedPerm{Kind: SharedPermGroup}); err != nil {
		t.Fatalf("ChmodCreatedDir(0700, group): %v", err)
	}
}

func TestRapidSharedPermProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		kind := rapid.SampledFrom([]SharedPermKind{
			SharedPermUmask,
			SharedPermGroup,
			SharedPermEverybody,
			SharedPermExact,
		}).Draw(t, "kind")
		exactMode := os.FileMode(rapid.IntRange(0, 0o777).Draw(t, "exactMode"))
		baseMode := os.FileMode(rapid.IntRange(0, 0o777).Draw(t, "baseMode"))
		isDir := rapid.Bool().Draw(t, "isDir")

		perm := SharedPerm{Kind: kind, Mode: exactMode}
		got := CalcSharedPerm(perm, baseMode, isDir)

		switch kind {
		case SharedPermUmask:
			if got != (baseMode & 0o777) {
				t.Fatalf("SharedPermUmask(%04o, dir=%v) = %v, want %04o", baseMode, isDir, got, baseMode&0o777)
			}
		case SharedPermGroup:
			if isDir && got&os.ModeSetgid == 0 {
				t.Fatalf("SharedPermGroup dir missing setgid: %v", got)
			}
			if !isDir && got&os.ModeSetgid != 0 {
				t.Fatalf("SharedPermGroup file must not set setgid: %v", got)
			}
			uR := (baseMode & 0o400) != 0
			uW := (baseMode & 0o200) != 0
			if uR && (got&0o040) == 0 {
				t.Fatalf("SharedPermGroup(%04o) missing group read: %04o", baseMode, got&0o777)
			}
			if uW && (got&0o020) == 0 {
				t.Fatalf("SharedPermGroup(%04o) missing group write: %04o", baseMode, got&0o777)
			}
			if !uW && (baseMode&0o020) == 0 && (got&0o020) != 0 {
				t.Fatalf("SharedPermGroup(%04o) invented group write on read-only base: %04o", baseMode, got&0o777)
			}
		case SharedPermEverybody:
			if (got&0o002) != 0 && (baseMode&0o002) == 0 {
				t.Fatalf("SharedPermEverybody(%04o) granted world write: %04o", baseMode, got&0o777)
			}
			if (baseMode&0o400) != 0 && (got&0o044) != 0o044 {
				t.Fatalf("SharedPermEverybody(%04o) missing group/other read: %04o", baseMode, got&0o777)
			}
		case SharedPermExact:
			if (got & 0o666 &^ exactMode) != 0 {
				t.Fatalf("SharedPermExact(exact=%04o, base=%04o) granted r/w bits outside exactMode: %04o", exactMode, baseMode, got&0o777)
			}
			if (baseMode&0o200) == 0 && (got&0o222) != 0 {
				t.Fatalf("SharedPermExact(exact=%04o, ro-base=%04o) granted write bits: %04o", exactMode, baseMode, got&0o777)
			}
			if !isDir && (baseMode&0o100) == 0 && (got&0o111) != 0 {
				t.Fatalf("SharedPermExact(exact=%04o, non-exec-base=%04o) granted exec bits: %04o", exactMode, baseMode, got&0o777)
			}
		}
	})
}
