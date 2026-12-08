package credfile_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/stores/credential/file"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestFileStorePrecedencePermissionsAndTrees(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-store-format",
		"REQ-credential-store-files",
		"REQ-credential-store-get",
		"REQ-credential-store-store",
		"REQ-credential-store-erase",
		"REQ-credential-store-lock",
		"REQ-credential-redirect-path",
	)

	ctx := context.Background()
	dir := t.TempDir()
	homeFile := filepath.Join(dir, ".git-credentials")
	xdgFile := filepath.Join(dir, "xdg", "git", "credentials")

	// Case 1: When ONLY the XDG file exists, Approval writes into the XDG file rather than creating ~/.git-credentials!
	if err := os.MkdirAll(filepath.Dir(xdgFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xdgFile, []byte("# xdg header\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := credfile.OpenAll(context.Background(), []string{homeFile, xdgFile}, credfile.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	dest, _ := credential.NewDestination("https", "git.example.com:8443", "org/repo.git")
	redirectDest, _ := credential.NewDestination("https", "git.example.com:8443", "other/repo.git")
	c1, _ := credential.NewBasic(dest, "alice", "pw-xdg", credential.BasicOptions{})
	if err := store.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  c1,
	}); err != nil {
		t.Fatalf("ReportOutcome(Approve into XDG): %v", err)
	}
	if _, err := os.Stat(homeFile); !os.IsNotExist(err) {
		t.Fatalf("homeFile should not have been created when xdgFile already existed")
	}
	st, err := os.Stat(xdgFile)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("xdgFile perm = %#o, want 0600", st.Mode().Perm())
	}

	// Host-wide `.git-credentials` entry (`UseHTTPPath == false`, `entry.Path == ""`)
	// returns a Credential bound to `Path() == ""` so same-origin path redirects remain covered!
	got, found, err := store.Get(ctx, credential.Request{Destination: dest})
	if err != nil || !found || got.Username() != "alice" || got.Password() != "pw-xdg" {
		t.Fatalf("Store.Get from XDG = (%v, %v, %v)", got, found, err)
	}
	if got.Destination().Path() != "" {
		t.Fatalf("host-wide Store.Get credential Path = %q, want empty", got.Destination().Path())
	}
	if err := got.CheckSendScope(redirectDest, false); err != nil {
		t.Fatalf("host-wide stored credential rejected on same-origin path redirect: %v", err)
	}

	// Case 2: When neither file exists, Approval creates the FIRST file with 0600 permissions!
	dir2 := t.TempDir()
	primary := filepath.Join(dir2, "sub", ".git-credentials")
	secondary := filepath.Join(dir2, "xdg", "credentials")
	store2, err := credfile.OpenAll(context.Background(), []string{primary, secondary}, credfile.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store2.Close() }()

	if err := store2.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  c1,
	}); err != nil {
		t.Fatalf("ReportOutcome(create primary): %v", err)
	}
	st2, err := os.Stat(primary)
	if err != nil || (runtime.GOOS != "windows" && st2.Mode().Perm() != 0o600) {
		t.Fatalf("primary stat = (%v, %v), want 0600", st2, err)
	}

	// Case 3: Confined `filetree.OSTree` via `OpenTrees` enforces `0600` owner-only permissions
	// and cleans up `.lock` files!
	osRoot := t.TempDir()
	osTree, err := filetree.OpenOS(osRoot, filetree.OSOptions{Perm: fsio.SharedPerm{Kind: fsio.SharedPermEverybody}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = osTree.Close() }()

	osTreeStore, err := credfile.OpenTree(context.Background(), osTree, "nested/creds", credfile.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := osTreeStore.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  c1,
		UseHTTPPath: true,
	}); err != nil {
		t.Fatalf("OpenTrees(OSTree) ReportOutcome: %v", err)
	}
	osTreeStat, err := os.Stat(filepath.Join(osRoot, "nested", "creds"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && osTreeStat.Mode().Perm() != 0o600 {
		t.Fatalf("OpenTrees(OSTree) file perm = %#o, want 0600 even with SharedPerm=0664", osTreeStat.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(osRoot, "nested", "creds.lock")); !os.IsNotExist(err) {
		t.Fatalf("creds.lock leaked after OpenTrees ReportOutcome: %v", err)
	}

	// Case 4: Confined in-memory `filetree.MemTree` via `OpenTrees`!
	mem1 := filetree.NewMem(filetree.MemOptions{})
	mem2 := filetree.NewMem(filetree.MemOptions{})
	treeStore, err := credfile.OpenTrees(context.Background(), []credfile.TreeTarget{
		{Tree: mem1, Path: "creds"},
		{Tree: mem2, Path: "creds"},
	}, credfile.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := treeStore.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  c1,
		UseHTTPPath: true,
	}); err != nil {
		t.Fatal(err)
	}
	gotMem, found, err := treeStore.Get(ctx, credential.Request{Destination: dest, UseHTTPPath: true})
	if err != nil || !found || gotMem.Password() != "pw-xdg" || gotMem.Destination().Path() != "org/repo.git" {
		t.Fatalf("OpenTrees.Get = (%v, %v, %v)", gotMem, found, err)
	}
	// Querying with `UseHTTPPath: false` against a path-bearing stored entry (`org/repo.git`)
	// from another path on the same origin (`other/repo.git`) succeeds in `Select` and `AuthorizationHeader`!
	selAns, selOK, selErr := credential.Select(ctx, credential.Request{
		Destination: redirectDest,
		UseHTTPPath: false,
	}, true, treeStore)
	if selErr != nil || !selOK {
		t.Fatalf("Select(UseHTTPPath=false) against path-stored entry = (%v, %v, %v)", selAns, selOK, selErr)
	}
	if _, hErr := selAns.Credential().AuthorizationHeader(redirectDest, false); hErr != nil {
		t.Fatalf("AuthorizationHeader after UseHTTPPath=false store match failed: %v", hErr)
	}
	if err := treeStore.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeRejected,
		Destination: dest,
		Credential:  c1,
		UseHTTPPath: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := treeStore.Get(ctx, credential.Request{Destination: dest, UseHTTPPath: true}); err != nil || found {
		t.Fatalf("expected entry erased from MemTree, got (%v, %v)", found, err)
	}

	// Case 5: Inaccessible (`0000`) first directory is skipped when a readable second file exists (non-root).
	if os.Geteuid() != 0 {
		permDir := t.TempDir()
		lockedDir := filepath.Join(permDir, "locked")
		if err := os.MkdirAll(lockedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		fallbackPath := filepath.Join(permDir, "fallback-creds")
		if err := os.WriteFile(fallbackPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(lockedDir, 0o700) }()

		permStore, err := credfile.OpenAll(context.Background(), []string{filepath.Join(lockedDir, "creds"), fallbackPath}, credfile.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = permStore.Close() }()

		if err := permStore.ReportOutcome(ctx, credential.Outcome{
			Kind:        credential.OutcomeApproved,
			Destination: dest,
			Credential:  c1,
		}); err != nil {
			t.Fatalf("ReportOutcome with permission-denied primary slot failed: %v", err)
		}
		if _, ok, err := permStore.Get(ctx, credential.Request{Destination: dest}); err != nil || !ok {
			t.Fatalf("Get with permission-denied primary slot = (%v, %v)", ok, err)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		mt := filetree.NewMem(filetree.MemOptions{})
		st, err := credfile.OpenTrees(context.Background(), []credfile.TreeTarget{{Tree: mt, Path: "c"}}, credfile.DefaultOptions())
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		user := rapid.StringMatching(`[a-z]{2,8}`).Draw(rt, "user")
		pass := rapid.StringMatching(`[a-zA-Z0-9:@]{2,10}`).Draw(rt, "pass")
		d, _ := credential.NewDestination("https", "prop.example.com:8443", "")
		c, err := credential.NewBasic(d, user, pass, credential.BasicOptions{})
		if err != nil {
			rt.Fatal(err)
		}
		if err := st.ReportOutcome(ctx, credential.Outcome{Kind: credential.OutcomeApproved, Destination: d, Credential: c}); err != nil {
			rt.Fatal(err)
		}
		gotC, ok, err := st.Get(ctx, credential.Request{Destination: d, Username: user})
		if err != nil || !ok || gotC.Password() != pass {
			rt.Fatalf("Get = (%v, %v, %v), want %q", gotC, ok, err, pass)
		}
	})
}

type failReadSlotTree struct {
	filetree.Tree
	readErr error
}

func (t *failReadSlotTree) ReadFile(ctx context.Context, rel string) ([]byte, error) {
	if rel == "creds" && t.readErr != nil {
		return nil, t.readErr
	}
	return t.Tree.ReadFile(ctx, rel)
}

func TestCredentialStoreUnreadableSlotRedactionClosedAndTeardown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dest, err := credential.NewDestination("https", "vault.example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	secretPass := "super-secret-token-value-999"
	credNew, err := credential.NewBasic(dest, "bob", secretPass, credential.BasicOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Fault-injected ReadFile under lock reports PhaseApprove/PhaseReject, redacts secrets, and preserves existing file!
	mem := filetree.NewMem(filetree.MemOptions{})
	if err := mem.PublishFile(ctx, "creds", []byte("https://alice:keepme@vault.example.com\n"), filetree.WriteOptions{OwnerOnly: true}); err != nil {
		t.Fatal(err)
	}
	ft := &failReadSlotTree{
		Tree:    mem,
		readErr: fmt.Errorf("read failed for %s: %w", secretPass, os.ErrPermission),
	}
	treeSt, err := credfile.OpenTrees(ctx, []credfile.TreeTarget{{Tree: ft, Path: "creds"}}, credfile.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = treeSt.Close() }()

	appErr := treeSt.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  credNew,
	})
	var sfErr *credential.SourceFailedError
	if !errors.As(appErr, &sfErr) || sfErr.Phase != credential.PhaseApprove {
		t.Fatalf("ReportOutcome(Approve) on unreadable slot = %+v (%v), want SourceFailedError{Phase: PhaseApprove}", sfErr, appErr)
	}
	if strings.Contains(appErr.Error(), secretPass) {
		t.Fatalf("ReportOutcome(Approve) leaked secret in error: %v", appErr)
	}

	rejErr := treeSt.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeRejected,
		Destination: dest,
		Credential:  credNew,
	})
	sfErr = nil
	if !errors.As(rejErr, &sfErr) || sfErr.Phase != credential.PhaseReject {
		t.Fatalf("ReportOutcome(Reject) on unreadable slot = %+v (%v), want SourceFailedError{Phase: PhaseReject}", sfErr, rejErr)
	}
	if strings.Contains(rejErr.Error(), secretPass) {
		t.Fatalf("ReportOutcome(Reject) leaked secret in error: %v", rejErr)
	}

	ft.readErr = nil
	preserved, err := mem.ReadFile(ctx, "creds")
	if err != nil || string(preserved) != "https://alice:keepme@vault.example.com\n" {
		t.Fatalf("existing credential file wiped on unreadable slot error: (%q, %v)", preserved, err)
	}

	// 2. Non-root 0o000 host credential file is preserved across ReportOutcome failure.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		roDir := filepath.Join(t.TempDir(), "ro-slot")
		if err := os.MkdirAll(roDir, 0o700); err != nil {
			t.Fatal(err)
		}
		roPath := filepath.Join(roDir, ".git-credentials")
		const origLine = "https://alice:keepme@vault.example.com\n"
		if err := os.WriteFile(roPath, []byte(origLine), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roPath, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(roPath, 0o600) }()

		roStore, err := credfile.Open(ctx, roPath, credfile.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = roStore.Close() }()
		if err := roStore.ReportOutcome(ctx, credential.Outcome{
			Kind:        credential.OutcomeApproved,
			Destination: dest,
			Credential:  credNew,
		}); err == nil {
			t.Fatal("expected ReportOutcome on 0o000 credential file to fail rather than overwrite")
		}
		_ = roStore.Close()
		if err := os.Chmod(roPath, 0o600); err != nil {
			t.Fatal(err)
		}
		gotBytes, err := os.ReadFile(roPath)
		if err != nil || string(gotBytes) != origLine {
			t.Fatalf("0o000 credential file contents after failed ReportOutcome = (%q, %v), want %q", gotBytes, err, origLine)
		}
	}

	// 3. Explicit Close() + os.RemoveAll(dir) teardown and fs.ErrClosed error chain.
	tdDir := filepath.Join(t.TempDir(), "teardown")
	tdPath := filepath.Join(tdDir, "sub", "credentials")
	tdStore, err := credfile.Open(ctx, tdPath, credfile.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := tdStore.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  credNew,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tdStore.Get(ctx, credential.Request{Destination: dest}); err != nil || !ok {
		t.Fatalf("tdStore.Get = (%v, %v), want found", ok, err)
	}
	if err := tdStore.Close(); err != nil {
		t.Fatalf("tdStore.Close(): %v", err)
	}
	if _, _, err := tdStore.Get(ctx, credential.Request{Destination: dest}); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed Get err = %v, want fs.ErrClosed", err)
	}
	if err := tdStore.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  credNew,
	}); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed ReportOutcome err = %v, want fs.ErrClosed", err)
	}
	if err := os.RemoveAll(tdDir); err != nil {
		t.Fatalf("os.RemoveAll after Close(): %v", err)
	}
}
