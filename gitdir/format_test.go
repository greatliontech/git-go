package gitdir_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseRefStorageURI(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-ref-uri",
		"REQ-repository-directory-format-refs",
	)

	cases := []struct {
		raw         string
		wantBackend gitdir.RefBackend
		wantPayload string
		wantHas     bool
		wantErr     bool
	}{
		{raw: "files", wantBackend: gitdir.RefBackendFiles, wantPayload: "", wantHas: false},
		{raw: "reftable", wantBackend: gitdir.RefBackendReftable, wantPayload: "", wantHas: false},
		{raw: "files://", wantBackend: gitdir.RefBackendFiles, wantPayload: "", wantHas: true},
		{raw: "reftable://", wantBackend: gitdir.RefBackendReftable, wantPayload: "", wantHas: true},
		{raw: "files:///abs/path%20literal://more", wantBackend: gitdir.RefBackendFiles, wantPayload: "/abs/path%20literal://more", wantHas: true},
		{raw: "reftable://~/unexpanded/../rel", wantBackend: gitdir.RefBackendReftable, wantPayload: "~/unexpanded/../rel", wantHas: true},
		{raw: "FILES", wantErr: true},
		{raw: "sqlite:///tmp/db", wantErr: true},
		{raw: "", wantErr: true},
	}

	for _, tc := range cases {
		b, p, has, err := gitdir.ParseRefStorageURI(tc.raw)
		if tc.wantErr {
			if !errors.Is(err, repository.ErrUnsupportedFormat) {
				t.Fatalf("ParseRefStorageURI(%q) = %v, want ErrUnsupportedFormat", tc.raw, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseRefStorageURI(%q) unexpected error: %v", tc.raw, err)
		}
		if b != tc.wantBackend || p != tc.wantPayload || has != tc.wantHas {
			t.Fatalf("ParseRefStorageURI(%q) = (%v, %q, %v), want (%v, %q, %v)",
				tc.raw, b, p, has, tc.wantBackend, tc.wantPayload, tc.wantHas)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		backendStr := rapid.SampledFrom([]string{"files", "reftable"}).Draw(rt, "backend")
		payload := rapid.String().Draw(rt, "payload")
		raw := backendStr + "://" + payload
		gotB, gotP, gotHas, err := gitdir.ParseRefStorageURI(raw)
		if err != nil {
			rt.Fatalf("ParseRefStorageURI(%q): %v", raw, err)
		}
		if !gotHas || gotP != payload {
			rt.Fatalf("ParseRefStorageURI(%q) payload = (%q, %v), want (%q, true) verbatim", raw, gotP, gotHas, payload)
		}
		if (backendStr == "files") != (gotB == gitdir.RefBackendFiles) {
			rt.Fatalf("backend mismatch: %v", gotB)
		}
	})
}

func TestReadRepositoryFormatRulesAndExtensions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-format-source",
		"REQ-repository-directory-format-versions",
		"REQ-repository-directory-format-version-invalid",
		"REQ-repository-directory-format-v0",
		"REQ-repository-directory-format-v1",
		"REQ-repository-directory-format-hash",
		"REQ-repository-directory-format-refs",
		"REQ-repository-directory-format-bools",
		"REQ-repository-directory-format-submodules",
		"REQ-repository-directory-format-precious",
		"REQ-repository-directory-format-partial",
		"REQ-repository-directory-format-noop",
		"REQ-repository-directory-format-values",
	)

	// Absent config file yields legacy defaults.
	absentCfg := filepath.Join(t.TempDir(), "absent-config")
	gotAbsent, err := gitdir.ReadRepositoryFormat(absentCfg)
	if err != nil {
		t.Fatalf("ReadRepositoryFormat(absent): %v", err)
	}
	if gotAbsent != gitdir.DefaultRepositoryFormat() || gotAbsent.HasVersion {
		t.Fatalf("ReadRepositoryFormat(absent) = %+v, want DefaultRepositoryFormat()", gotAbsent)
	}

	// Absent core.repositoryformatversion leaves extension effects unset and ignores includes!
	dir := t.TempDir()
	includedCfg := filepath.Join(dir, "included.cfg")
	if err := os.WriteFile(includedCfg, []byte("[core]\n\trepositoryformatversion = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noVerCfg := filepath.Join(dir, "no-ver-config")
	if err := os.WriteFile(noVerCfg, []byte("[include]\n\tpath = included.cfg\n[extensions]\n\tobjectFormat = sha256\n\tpreciousObjects = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotNoVer, err := gitdir.ReadRepositoryFormat(noVerCfg)
	if err != nil {
		t.Fatalf("ReadRepositoryFormat(no version, with include): %v", err)
	}
	if gotNoVer.HasVersion || gotNoVer.ObjectFormat != object.SHA1 || gotNoVer.PreciousObjects {
		t.Fatalf("absent repositoryformatversion must leave extensions unset: %+v", gotNoVer)
	}

	// Invalid signed 32-bit integer fails with config.ErrInvalidConfig naming file & line.
	for _, badVer := range []string{"abc", "99999999999999999999"} {
		cfgPath := filepath.Join(t.TempDir(), "config")
		content := "# comment line 1\n[core]\n\trepositoryformatversion = " + badVer + "\n"
		if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := gitdir.ReadRepositoryFormat(cfgPath)
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("bad version %q: got %v, want config.ErrInvalidConfig", badVer, err)
		}
		var vErr *config.ConversionError
		if !errors.As(err, &vErr) || vErr.Origin.Name != cfgPath || vErr.Origin.Line != 3 {
			t.Fatalf("expected ConversionError at %s:3, got %T (%+v)", cfgPath, err, err)
		}
	}

	// Valid signed 32-bit integers outside {0, 1} (including negative!) fail with UnsupportedFormatError.
	for _, ver := range []string{"-1", "2", "99"} {
		cfgPath := filepath.Join(t.TempDir(), "config")
		if err := os.WriteFile(cfgPath, []byte("[core]\n\trepositoryformatversion = "+ver+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := gitdir.ReadRepositoryFormat(cfgPath)
		var uErr *repository.UnsupportedFormatError
		if !errors.Is(err, repository.ErrUnsupportedFormat) || !errors.As(err, &uErr) || uErr.Location != cfgPath {
			t.Fatalf("version %s: got %v, want UnsupportedFormatError naming %q", ver, err, cfgPath)
		}
	}

	// Last core.repositoryformatversion wins.
	lastWinsCfg := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(lastWinsCfg, []byte("[core]\n\trepositoryformatversion = 9\n\trepositoryformatversion = 1\n[extensions]\n\tobjectFormat = sha256\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotLast, err := gitdir.ReadRepositoryFormat(lastWinsCfg)
	if err != nil || gotLast.Version != 1 || gotLast.ObjectFormat != object.SHA256 {
		t.Fatalf("last version wins = (%+v, %v)", gotLast, err)
	}

	// Version 0: honours noop, preciousObjects, partialClone, worktreeConfig, ignores unknown extensions,
	// and rejects v1-only extensions with UnsupportedFormatError.
	v0ValidCfg := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(v0ValidCfg, []byte(`[core]
	repositoryformatversion = 0
[extensions]
	noop
	preciousObjects = yes
	partialClone = origin
	worktreeConfig
	totallyUnknownExtension = anything
`), 0o644); err != nil {
		t.Fatal(err)
	}
	gotV0, err := gitdir.ReadRepositoryFormat(v0ValidCfg)
	if err != nil {
		t.Fatalf("v0 valid extensions: %v", err)
	}
	if !gotV0.HasVersion || gotV0.Version != 0 || !gotV0.PreciousObjects || !gotV0.HasPartialClone || gotV0.PartialClone != "origin" || !gotV0.WorktreeConfig {
		t.Fatalf("unexpected v0 format: %+v", gotV0)
	}

	for _, v1Only := range []string{
		"objectFormat = sha256",
		"refStorage = reftable",
		"compatObjectFormat = sha256",
		"relativeWorktrees = true",
		"submodulePathConfig = true",
		"noop-v1",
	} {
		cfgPath := filepath.Join(t.TempDir(), "config")
		if err := os.WriteFile(cfgPath, []byte("[core]\n\trepositoryformatversion = 0\n[extensions]\n\t"+v1Only+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := gitdir.ReadRepositoryFormat(cfgPath); !errors.Is(err, repository.ErrUnsupportedFormat) {
			t.Fatalf("v0 with %q = %v, want repository.ErrUnsupportedFormat", v1Only, err)
		}
	}

	// Version 1: honours all supported extensions, compatObjectFormat order-independently,
	// rejects unknown extensions with UnknownExtensionError carrying ALL unknown names,
	// and rejects invalid typed values with UnsupportedFormatError.
	v1ValidCfg := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(v1ValidCfg, []byte(`[core]
	repositoryformatversion = 1
[extensions]
	noop
	noop-v1
	compatObjectFormat = sha1
	objectFormat = sha256
	refStorage = reftable://alt/refs
	preciousObjects = 1
	partialClone = promisor-remote
	worktreeConfig = true
	relativeWorktrees = on
	submodulePathConfig
`), 0o644); err != nil {
		t.Fatal(err)
	}
	gotV1, err := gitdir.ReadRepositoryFormat(v1ValidCfg)
	if err != nil {
		t.Fatalf("v1 valid extensions: %v", err)
	}
	if gotV1.Version != 1 ||
		gotV1.ObjectFormat != object.SHA256 ||
		gotV1.CompatObjectFormat != object.SHA1 ||
		gotV1.RefBackend != gitdir.RefBackendReftable ||
		!gotV1.HasRefStoragePayload ||
		gotV1.RefStoragePayload != "alt/refs" ||
		!gotV1.PreciousObjects ||
		!gotV1.HasPartialClone ||
		gotV1.PartialClone != "promisor-remote" ||
		!gotV1.WorktreeConfig ||
		!gotV1.RelativeWorktrees ||
		!gotV1.SubmodulePathConfig {
		t.Fatalf("unexpected v1 format: %+v", gotV1)
	}

	// Version 1 unknown extensions collected together.
	v1UnknownCfg := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(v1UnknownCfg, []byte(`[core]
	repositoryformatversion = 1
[extensions]
	objectFormat = sha256
	alphaExt = 1
	betaExt = true
	alphaExt = 2
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = gitdir.ReadRepositoryFormat(v1UnknownCfg)
	var unkErr *gitdir.UnknownExtensionError
	if !errors.Is(err, gitdir.ErrUnknownExtension) || !errors.As(err, &unkErr) {
		t.Fatalf("v1 unknown extensions = %v, want UnknownExtensionError", err)
	}
	if unkErr.Path != v1UnknownCfg || unkErr.Version != 1 || !slices.Equal(unkErr.Extensions, []string{"alphaext", "betaext"}) {
		t.Fatalf("UnknownExtensionError = %+v", unkErr)
	}

	// Invalid extension values fail with UnsupportedFormatError.
	for _, badExt := range []string{
		"objectFormat",
		"objectFormat = md5",
		"compatObjectFormat = sha1", // equal to default sha1 objectFormat
		"compatObjectFormat = sha256\n\tcompatObjectFormat = sha256",
		"refStorage",
		"refStorage = bogus",
		"preciousObjects = notabool",
		"partialClone",
		"worktreeConfig = notabool",
		"relativeWorktrees = notabool",
		"submodulePathConfig = notabool",
	} {
		cfgPath := filepath.Join(t.TempDir(), "config")
		if err := os.WriteFile(cfgPath, []byte("[core]\n\trepositoryformatversion = 1\n[extensions]\n\t"+badExt+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := gitdir.ReadRepositoryFormat(cfgPath); !errors.Is(err, repository.ErrUnsupportedFormat) {
			t.Fatalf("v1 invalid extension %q = %v, want ErrUnsupportedFormat", badExt, err)
		}
	}
}
