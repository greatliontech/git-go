//go:build gitgo_oracle

package refreftable_test

import (
	"context"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference/reftable"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/reftable"
)

func TestLiveGitReftableOracleInteropSHA1AndSHA256(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)

	for _, tc := range []struct {
		name   string
		format object.Format
		objFmt string
	}{
		{name: "sha1", format: object.SHA1, objFmt: "sha1"},
		{name: "sha256", format: object.SHA256, objFmt: "sha256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			oracle := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
				AuthorName:     "Ada",
				AuthorEmail:    "ada@example.com",
				AuthorDate:     "1700000100 +0000",
				CommitterName:  "Ada",
				CommitterEmail: "ada@example.com",
				CommitterDate:  "1700000100 +0000",
			}))
			repoDir := t.TempDir()

			oracle.Run(ctx, repoDir, "init", "--ref-format=reftable", "--object-format="+tc.objFmt, "--initial-branch=main")
			if err := os.WriteFile(filepath.Join(repoDir, "hello.txt"), []byte("v1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, repoDir, "add", "hello.txt")
			oracle.Run(ctx, repoDir, "commit", "-m", "initial commit")
			c1Hex := oracle.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
			c1, err := object.ParseID(tc.format, c1Hex)
			if err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(repoDir, "hello.txt"), []byte("v2\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, repoDir, "commit", "-am", "second commit")
			c2Hex := oracle.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
			c2, err := object.ParseID(tc.format, c2Hex)
			if err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, repoDir, "tag", "-a", "-m", "annotated v1", "v1.0", c1Hex)
			tagHex := oracle.RunTrimmed(ctx, repoDir, "rev-parse", "refs/tags/v1.0")
			tagID, err := object.ParseID(tc.format, tagHex)
			if err != nil {
				t.Fatal(err)
			}

			// 1. Read native Git's reftable stack via refreftable (REQ-reftable-git-write).
			stackDir := filepath.Join(repoDir, ".git", "reftable")
			store, err := refreftable.Open(ctx, stackDir, tc.format, refreftable.DefaultOptions())
			if err != nil {
				t.Fatalf("Open native git reftable stack: %v", err)
			}

			headVal, err := store.Lookup(ctx, reference.RawName("HEAD"))
			if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/main" {
				t.Fatalf("Lookup(HEAD) = %v, %v", headVal, err)
			}
			mainVal, err := store.Lookup(ctx, reference.MustNewName("refs/heads/main"))
			if err != nil || mainVal.TargetID() != c2 {
				t.Fatalf("Lookup(main) = %v, %v, want %s", mainVal, err, c2)
			}
			tagVal, err := store.Lookup(ctx, reference.MustNewName("refs/tags/v1.0"))
			if err != nil || tagVal.TargetID() != tagID {
				t.Fatalf("Lookup(v1.0) = %v, %v", tagVal, err)
			}
			if peeled, ok := tagVal.PeeledID(); !ok || peeled != c1 {
				t.Fatalf("tag v1.0 peeled = %s (%v), want %s", peeled, ok, c1)
			}
			mainHist, err := store.History(ctx, reference.MustNewName("refs/heads/main"))
			if err != nil || len(mainHist) != 2 {
				t.Fatalf("History(main) = %+v, err=%v", mainHist, err)
			}

			// 2. Mutate, transfer, append history, and compact via refreftable, then verify with native git (REQ-reftable-git-read).
			if err := reflog.Apply(ctx, store,
				reflog.BatchUpdate{
					Name: reference.MustNewName("refs/heads/feature"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(1700000200), Message: "branch: Created from c1"}),
				},
			); err != nil {
				t.Fatalf("create feature: %v", err)
			}
			headRef := reference.MustNewName("HEAD")
			mainRef := reference.MustNewName("refs/heads/main")
			trunkRef := reference.MustNewName("refs/heads/trunk")
			if _, err := store.TransferHistory(ctx, reflog.TransferRequest{
				Source:          mainRef,
				Destination:     trunkRef,
				OldSource:       reference.ExpectID(c2),
				OldDestination:  reference.ExpectNoRef(),
				Committer:       testIdent(1700000300),
				Message:         "Branch: renamed refs/heads/main to refs/heads/trunk",
				RetargetSymref:  opt.Of(headRef),
				RecordSymrefLog: true,
			}); err != nil {
				t.Fatalf("TransferHistory main->trunk: %v", err)
			}
			if _, err := store.Compact(ctx, reftable.CompactOptions{}); err != nil {
				t.Fatalf("Compact: %v", err)
			}

			if gotSym := oracle.RunTrimmed(ctx, repoDir, "symbolic-ref", "HEAD"); gotSym != "refs/heads/trunk" {
				t.Fatalf("git symbolic-ref HEAD = %q, want refs/heads/trunk", gotSym)
			}
			if gotTrunk := oracle.RunTrimmed(ctx, repoDir, "rev-parse", "refs/heads/trunk"); gotTrunk != c2Hex {
				t.Fatalf("git rev-parse trunk = %q, want %q", gotTrunk, c2Hex)
			}
			if gotFeat := oracle.RunTrimmed(ctx, repoDir, "rev-parse", "refs/heads/feature"); gotFeat != c1Hex {
				t.Fatalf("git rev-parse feature = %q, want %q", gotFeat, c1Hex)
			}
			reflogOut := oracle.RunTrimmed(ctx, repoDir, "reflog", "show", "refs/heads/trunk")
			if !strings.Contains(reflogOut, "Branch: renamed refs/heads/main to refs/heads/trunk") {
				t.Fatalf("git reflog show trunk missing rename entry:\n%s", reflogOut)
			}
			oracle.Run(ctx, repoDir, "refs", "verify")
		})
	}
}

func TestGitReftablePartitionAndNamespaceOracleInterop(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			oracle := testoracle.NewHarness(t,
				testoracle.WithConfig("protocol.file.allow", "always"),
				testoracle.WithIdentity(testoracle.StepIdentity{
					AuthorName:     "Git Reftable Partition Interop",
					AuthorEmail:    "reftable-part@example.com",
					AuthorDate:     "1700000100 +0000",
					CommitterName:  "Git Reftable Partition Interop",
					CommitterEmail: "reftable-part@example.com",
					CommitterDate:  "1700000100 +0000",
				}),
			)

			root := t.TempDir()
			mainWork := filepath.Join(root, "main")
			wtWork := filepath.Join(root, "wt1")
			serverBare := filepath.Join(root, "server.git")
			for _, d := range []string{mainWork, serverBare} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			oracle.Run(ctx, mainWork, "init", "--initial-branch=main", "--object-format="+format.String(), "--ref-format=reftable")
			oracle.Run(ctx, serverBare, "init", "--bare", "--initial-branch=main", "--object-format="+format.String(), "--ref-format=reftable")
			if err := os.WriteFile(filepath.Join(mainWork, "f.txt"), []byte("one\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, mainWork, "add", "f.txt")
			oracle.Run(ctx, mainWork, "commit", "-m", "c1")
			c1Hex := oracle.RunTrimmed(ctx, mainWork, "rev-parse", "HEAD")

			if err := os.WriteFile(filepath.Join(mainWork, "f.txt"), []byte("two\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, mainWork, "add", "f.txt")
			oracle.Run(ctx, mainWork, "commit", "-m", "c2")
			c2Hex := oracle.RunTrimmed(ctx, mainWork, "rev-parse", "HEAD")
			oracle.Run(ctx, mainWork, "worktree", "add", "-b", "wt-branch", wtWork, c1Hex)

			c1ID, err := object.ParseID(format, c1Hex)
			if err != nil {
				t.Fatal(err)
			}
			c2ID, err := object.ParseID(format, c2Hex)
			if err != nil {
				t.Fatal(err)
			}

			commonGitDir := filepath.Join(mainWork, ".git")
			wtGitDir := filepath.Join(commonGitDir, "worktrees", "wt1")

			mainStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
				SharedStackDir: filepath.Join(commonGitDir, "reftable"),
				Format:         format,
				Reftable:       refreftable.DefaultOptions(),
				PrivateNames:   isWorktreePrivateName,
			})
			if err != nil {
				t.Fatalf("OpenPartition main: %v", err)
			}
			wtStore, err := refreftable.OpenPeer(ctx, mainStore, refreftable.PeerOptions{
				PrivateStackDir:   filepath.Join(wtGitDir, "reftable"),
				QualifyPrivate:    func(raw string) string { return "worktrees/wt1/" + raw },
				PrivateStackLabel: "worktrees/wt1/reftable",
				SharedUnexamined:  "reftable/<merged-refs>",
			})
			if err != nil {
				t.Fatalf("OpenPeer wt1: %v", err)
			}

			res, err := reference.Resolve(ctx, wtStore, reference.MustNewName("HEAD"))
			if err != nil || res.ID != c1ID {
				t.Fatalf("Resolve linked HEAD = (%+v, %v), want %s", res, err, c1ID)
			}

			if _, err := mustLogStore(t, wtStore).UpdateWithLog(ctx, reflog.Batch{
				Updates: []reflog.BatchUpdate{
					{
						Name: reference.MustNewName("HEAD"),
						Old:  reference.ExpectID(c1ID),
						New:  reference.SetDirect(c2ID),
						Log:  opt.Of(reflog.Input{Committer: testIdent(1_700_000_200), Message: "advance from git-go"}),
					},
					{
						Name: reference.MustNewName("refs/worktree/marker"),
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(c1ID),
						Log:  opt.Of(reflog.Input{Committer: testIdent(1_700_000_200), Message: "wt private marker"}),
					},
				},
			}); err != nil {
				t.Fatalf("wtStore.UpdateWithLog: %v", err)
			}
			if got := oracle.RunTrimmed(ctx, wtWork, "rev-parse", "HEAD"); got != c2Hex {
				t.Fatalf("git -C wt1 rev-parse HEAD = %s, want %s", got, c2Hex)
			}
			if got := oracle.RunTrimmed(ctx, wtWork, "rev-parse", "refs/worktree/marker"); got != c1Hex {
				t.Fatalf("git -C wt1 rev-parse refs/worktree/marker = %s, want %s", got, c1Hex)
			}
			if _, _, err := oracle.Execute(ctx, testoracle.RunRequest{
				Dir:  mainWork,
				Args: []string{"rev-parse", "--verify", "refs/worktree/marker"},
			}); err == nil {
				t.Fatalf("main worktree unexpectedly saw wt1's private refs/worktree/marker")
			}
			oracle.Run(ctx, mainWork, "refs", "verify")
			oracle.Run(ctx, wtWork, "refs", "verify")

			// GIT_NAMESPACE interop over OpenPartition + namespace.Wrap.
			oracle.RunWith(ctx, testoracle.RunRequest{
				Dir:      mainWork,
				Args:     []string{"push", serverBare, c1Hex + ":refs/heads/main", c2Hex + ":refs/tags/seed-c2"},
				ExtraEnv: map[string]string{"GIT_NAMESPACE": "acme"},
			})
			oracle.Run(ctx, serverBare, "symbolic-ref", "refs/namespaces/acme/HEAD", "refs/namespaces/acme/refs/heads/main")

			srvOpts := refreftable.DefaultOptions()
			srvOpts.Validator = testPolicyValidator{}
			srvStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
				SharedStackDir: filepath.Join(serverBare, "reftable"),
				Format:         format,
				Reftable:       srvOpts,
			})
			if err != nil {
				t.Fatalf("OpenPartition serverBare: %v", err)
			}
			nsAcme := reference.WrapValidator(
				namespace.Wrap(srvStore, namespace.MustNewPrefix("refs/namespaces/acme")),
				testPolicyValidator{},
			)
			headRef := reference.MustNewName("HEAD")
			if _, err := mustLogStore(t, nsAcme).UpdateWithLog(ctx, reflog.Batch{
				TrackedSymref: opt.Of(headRef),
				Updates: []reflog.BatchUpdate{
					{
						Name: headRef,
						Old:  reference.ExpectID(c1ID),
						New:  reference.SetDirect(c2ID),
						Log:  opt.Of(reflog.Input{Committer: testIdent(1_700_000_300), Message: "acme advance"}),
					},
					{
						Name: reference.MustNewName("refs/tags/seed-c2"),
						Old:  reference.ExpectID(c2ID),
						New:  reference.Delete(),
					},
				},
			}); err != nil {
				t.Fatalf("nsAcme UpdateWithLog: %v", err)
			}
			lsAcme := strings.TrimSpace(string(oracle.RunWith(ctx, testoracle.RunRequest{
				Dir:      mainWork,
				Args:     []string{"ls-remote", "--symref", serverBare},
				ExtraEnv: map[string]string{"GIT_NAMESPACE": "acme"},
			})))
			if !strings.Contains(lsAcme, c2Hex+"\tHEAD") || !strings.Contains(lsAcme, c2Hex+"\trefs/heads/main") {
				t.Fatalf("ls-remote GIT_NAMESPACE=acme unexpected:\n%s", lsAcme)
			}
			oracle.Run(ctx, serverBare, "refs", "verify")
		})
	}
}
