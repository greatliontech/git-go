//go:build gitgo_oracle

package reffiles_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
)

func TestGitFilesBackendOracleInterop(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)

	for _, tc := range []struct {
		name   string
		format object.Format
		flag   string
	}{
		{name: "sha1", format: object.SHA1, flag: "--object-format=sha1"},
		{name: "sha256", format: object.SHA256, flag: "--object-format=sha256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			oracle := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
				AuthorName:     "Git Interop",
				AuthorEmail:    "interop@example.com",
				AuthorDate:     "1700000050 +0000",
				CommitterName:  "Git Interop",
				CommitterEmail: "interop@example.com",
				CommitterDate:  "1700000050 +0000",
			}))
			workDir := t.TempDir()

			oracle.Run(ctx, workDir, "init", "--ref-format=files", tc.flag, "-b", "main")
			if err := os.WriteFile(filepath.Join(workDir, "hello.txt"), []byte("hello\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, workDir, "add", "hello.txt")
			oracle.Run(ctx, workDir, "commit", "-m", "first commit")
			commitHex := oracle.RunTrimmed(ctx, workDir, "rev-parse", "HEAD")
			commitID, err := object.ParseID(tc.format, commitHex)
			if err != nil {
				t.Fatal(err)
			}
			oracle.Run(ctx, workDir, "tag", "-a", "-m", "annotated v1", "v1.0.0")
			oracle.Run(ctx, workDir, "pack-refs", "--all")

			gitDir := filepath.Join(workDir, ".git")
			opts := reffiles.DefaultOptions()
			opts.MemberFilter = testIsGitDirMember
			opts.SymlinkTargetMatcher = testIsSymlinkRefTarget
			opts.ExcludePackedNames = isWorktreePrivateName
			opts.RetainEmptyDir = func(rel string) bool {
				return rel == "refs" || (strings.HasPrefix(rel, "refs/") && strings.IndexByte(rel[len("refs/"):], '/') < 0)
			}
			s, err := reffiles.Open(ctx, gitDir, tc.format, opts)
			if err != nil {
				t.Fatalf("Open(.git): %v", err)
			}

			// REQ-reference-files-git-write: read native Git's HEAD, packed refs, peeled annotated tag, and reflog.
			res, err := reference.Resolve(ctx, s, reference.MustNewName("HEAD"))
			if err != nil || res.ID != commitID {
				t.Fatalf("Resolve(HEAD) = (%+v, %v), want %s", res, err, commitID)
			}
			var foundPeeled bool
			if err := s.Each(ctx, "refs/tags/", func(r reference.Ref) error {
				if r.Name == "refs/tags/v1.0.0" {
					p, ok := r.Value.PeeledID()
					foundPeeled = ok && p == commitID
				}
				return nil
			}); err != nil || !foundPeeled {
				t.Fatalf("Each(refs/tags/) failed to read native peeled tag: foundPeeled=%v err=%v", foundPeeled, err)
			}
			mainHist, err := s.History(ctx, reference.MustNewName("refs/heads/main"))
			if err != nil || len(mainHist) == 0 || mainHist[0].NewID != commitID {
				t.Fatalf("History(refs/heads/main) = (%+v, %v)", mainHist, err)
			}

			// REQ-reference-files-git-read: write loose branch, reflog, and repacked packed-refs from git-go,
			// then verify `git rev-parse`, `git reflog show`, and `git refs verify` succeed cleanly.
			feat := reference.MustNewName("refs/heads/feature")
			if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
				Name: feat,
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(commitID),
				Log:  opt.Of(reflog.Input{Committer: testIdent(1_700_000_100), Message: "branch: Created from HEAD"}),
			}); err != nil {
				t.Fatalf("Apply feature: %v", err)
			}
			if _, err := s.PackRefs(ctx, reffiles.PackOptions{Prune: true}); err != nil {
				t.Fatalf("PackRefs: %v", err)
			}

			if got := oracle.RunTrimmed(ctx, workDir, "rev-parse", "refs/heads/feature"); got != commitHex {
				t.Fatalf("git rev-parse feature = %q, want %q", got, commitHex)
			}
			if gotLog := oracle.RunTrimmed(ctx, workDir, "reflog", "show", "refs/heads/feature", "-n", "1"); !strings.Contains(gotLog, "Created from HEAD") {
				t.Fatalf("git reflog show feature = %q", gotLog)
			}
			oracle.Run(ctx, workDir, "refs", "verify")

			// Native lock interop (REQ-reference-files-native-lock, REQ-reference-interop-locks): holding refs/heads/feature.lock
			// via lockfile causes native `git update-ref` to fail cleanly without corrupting the ref.
			featLock, err := lockfile.Acquire(ctx, filepath.Join(gitDir, "refs", "heads", "feature"), lockfile.AcquireOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, gErr := oracle.Execute(ctx, testoracle.RunRequest{
				Dir:  workDir,
				Args: []string{"update-ref", "-d", "refs/heads/feature"},
			}); gErr == nil {
				_ = featLock.Rollback()
				t.Fatalf("expected git update-ref to fail while feature.lock is held")
			}
			_ = featLock.Rollback()
		})
	}
}

func TestGitFilesPartitionAndNamespaceOracleInterop(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			oracle := testoracle.NewHarness(t,
				testoracle.WithConfig("protocol.file.allow", "always"),
				testoracle.WithIdentity(testoracle.StepIdentity{
					AuthorName:     "Git Files Partition Interop",
					AuthorEmail:    "files-part@example.com",
					AuthorDate:     "1700000100 +0000",
					CommitterName:  "Git Files Partition Interop",
					CommitterEmail: "files-part@example.com",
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

			oracle.Run(ctx, mainWork, "init", "--initial-branch=main", "--object-format="+format.String(), "--ref-format=files")
			oracle.Run(ctx, serverBare, "init", "--bare", "--initial-branch=main", "--object-format="+format.String(), "--ref-format=files")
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
			fOpts := reffiles.DefaultOptions()
			fOpts.IgnorePath = func(rel string, _ bool) bool { return isGitDirMetadataPath(rel) }
			fOpts.MemberFilter = testIsGitDirMember
			fOpts.SymlinkTargetMatcher = testIsSymlinkRefTarget
			fOpts.VerifyRefName = testVerifyRefName

			mainStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
				SharedDir:    commonGitDir,
				Format:       format,
				Files:        fOpts,
				PrivateNames: isWorktreePrivateName,
			})
			if err != nil {
				t.Fatalf("OpenPartition main: %v", err)
			}
			wtStore, err := reffiles.OpenPeer(ctx, mainStore, reffiles.PeerOptions{
				PrivateDir:     wtGitDir,
				AccessBoundary: commonGitDir,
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

			srvOpts := fOpts
			srvOpts.Validator = testDefaultValidator{}
			srvStore, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
				SharedDir: serverBare,
				Format:    format,
				Files:     srvOpts,
			})
			if err != nil {
				t.Fatalf("OpenPartition serverBare: %v", err)
			}
			nsAcme := reference.WrapValidator(
				namespace.Wrap(srvStore, namespace.MustNewPrefix("refs/namespaces/acme")),
				testDefaultValidator{},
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
