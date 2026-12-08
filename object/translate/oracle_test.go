//go:build gitgo_oracle

package translate

import (
	"bytes"
	"context"
	"github.com/greatliontech/git-go/lib/opt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
)

func sshKeygenSigner(sshKeygenBin, homeDir, keyPath string) signature.Signer {
	return signature.SignerFunc(func(ctx context.Context, payload []byte) ([]byte, error) {
		cmd := exec.CommandContext(ctx, sshKeygenBin, "-q", "-Y", "sign", "-f", keyPath, "-n", "git")
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + homeDir,
			"LC_ALL=C",
			"TZ=UTC",
		}
		cmd.Stdin = bytes.NewReader(payload)
		return cmd.Output()
	})
}

func TestGitCompatibilityAndDualSigningOracle(t *testing.T) {
	t.Parallel()
	_ = testoracle.RequireGit(t)
	sshKeygenBin := testoracle.RequireTool(t, "ssh-keygen", "/usr/bin/ssh-keygen", "/bin/ssh-keygen")

	for _, tc := range []struct {
		name       string
		storageFmt object.Format
		compatFmt  object.Format
	}{
		{name: "sha1_storage_sha256_compat", storageFmt: object.SHA1, compatFmt: object.SHA256},
		{name: "sha256_storage_sha1_compat", storageFmt: object.SHA256, compatFmt: object.SHA1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			oracle := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
				AuthorName:     "Alice Oracle",
				AuthorEmail:    "alice@example.com",
				AuthorDate:     "1700000500 +0000",
				CommitterName:  "Alice Oracle",
				CommitterEmail: "alice@example.com",
				CommitterDate:  "1700000500 +0000",
			}))

			tmp := t.TempDir()
			keyPath := filepath.Join(tmp, "id_ed25519")
			kg := exec.CommandContext(ctx, sshKeygenBin, "-t", "ed25519", "-N", "", "-f", keyPath, "-q")
			kg.Env = []string{
				"PATH=/usr/bin:/bin",
				"HOME=" + oracle.HomeDir(),
				"LC_ALL=C",
				"TZ=UTC",
			}
			if out, err := kg.CombinedOutput(); err != nil {
				t.Fatalf("ssh-keygen: %v (%s)", err, string(out))
			}

			repoDir := filepath.Join(tmp, "repo")
			if err := os.MkdirAll(repoDir, 0o755); err != nil {
				t.Fatalf("MkdirAll repo: %v", err)
			}

			oracle.Run(ctx, repoDir, "init", "--object-format="+tc.storageFmt.String())
			oracle.Run(ctx, repoDir, "config", "core.repositoryformatversion", "1")
			oracle.Run(ctx, repoDir, "config", "extensions.objectFormat", tc.storageFmt.String())
			oracle.Run(ctx, repoDir, "config", "extensions.compatObjectFormat", tc.compatFmt.String())
			oracle.Run(ctx, repoDir, "config", "gpg.format", "ssh")
			oracle.Run(ctx, repoDir, "config", "user.signingkey", keyPath)
			oracle.Run(ctx, repoDir, "config", "gpg.ssh.program", sshKeygenBin)

			// 1. Write blob and submodule-target commit so a 160000 gitlink has a mapped pair in Git's loose-object-idx.
			blobHex := strings.TrimSpace(string(oracle.RunStdin(ctx, repoDir, []byte("oracle blob payload\n"), "hash-object", "-w", "--stdin")))
			subBlobHex := strings.TrimSpace(string(oracle.RunStdin(ctx, repoDir, []byte("submod payload\n"), "hash-object", "-w", "--stdin")))
			subTreeInput := "100644 blob " + subBlobHex + "\tsub.txt\n"
			subTreeHex := strings.TrimSpace(string(oracle.RunStdin(ctx, repoDir, []byte(subTreeInput), "mktree")))
			subCommitHex := strings.TrimSpace(string(oracle.RunStdin(ctx, repoDir, []byte("Submodule commit\n"), "commit-tree", subTreeHex)))

			// 2. Build parent tree containing regular blob + mapped 160000 gitlink.
			treeInput := "100644 blob " + blobHex + "\tfile.txt\n" +
				"160000 commit " + subCommitHex + "\tsubmod\n"
			treeHex := strings.TrimSpace(string(oracle.RunStdin(ctx, repoDir, []byte(treeInput), "mktree")))

			// 3. Create SSH dual-signed commit via git commit-tree -S.
			signedCommitHex := strings.TrimSpace(string(oracle.RunStdin(ctx, repoDir, []byte("Oracle signed commit\n"), "commit-tree", "-S", treeHex)))

			// 4. Create SSH dual-signed annotated tag via git tag -s.
			oracle.Run(ctx, repoDir, "tag", "-s", "-m", "Oracle signed tag", "v1.0-oracle", signedCommitHex)
			signedTagHex := oracle.RunTrimmed(ctx, repoDir, "rev-parse", "refs/tags/v1.0-oracle")

			// 5. Create merge commit embedding the signed tag as a mergetag header.
			oracle.Run(ctx, repoDir, "update-ref", "HEAD", subCommitHex)
			rawTagBytes := oracle.Run(ctx, repoDir, "cat-file", "tag", signedTagHex)
			var mtCommit bytes.Buffer
			mtCommit.WriteString("tree " + treeHex + "\n")
			mtCommit.WriteString("parent " + subCommitHex + "\n")
			mtCommit.WriteString("parent " + signedCommitHex + "\n")
			mtCommit.WriteString("author Alice Oracle <alice@example.com> 1700000500 +0000\n")
			mtCommit.WriteString("committer Alice Oracle <alice@example.com> 1700000500 +0000\n")
			mtCommit.WriteString("mergetag")
			for _, line := range strings.Split(strings.TrimSuffix(string(rawTagBytes), "\n"), "\n") {
				mtCommit.WriteString(" " + line + "\n")
			}
			mtCommit.WriteString("\nMerge tag v1.0-oracle\n")
			mergetagCommitHex := strings.TrimSpace(string(oracle.RunStdin(ctx, repoDir, mtCommit.Bytes(), "hash-object", "-w", "-t", "commit", "--stdin")))

			// Parse the pinned Git oracle's `.git/objects/loose-object-idx` and verify location is objects/loose-object-idx.
			idxPath := filepath.Join(repoDir, ".git", "objects", "loose-object-idx")
			idxData, err := os.ReadFile(idxPath)
			if err != nil {
				t.Fatalf("expected oracle loose-object-idx at %s: %v", idxPath, err)
			}
			const idxHeader = "# loose-object-idx\n"
			if !strings.HasPrefix(string(idxData), idxHeader) {
				t.Fatalf("missing # loose-object-idx header in %s", idxPath)
			}
			var gitPairs []Pair
			for _, line := range strings.Split(strings.TrimSuffix(string(idxData)[len(idxHeader):], "\n"), "\n") {
				if line == "" {
					continue
				}
				sHex, cHex, ok := strings.Cut(line, " ")
				if !ok {
					t.Fatalf("malformed loose-object-idx line %q", line)
				}
				sID, sErr := object.ParseID(tc.storageFmt, sHex)
				cID, cErr := object.ParseID(tc.compatFmt, cHex)
				if sErr != nil || cErr != nil {
					t.Fatalf("invalid IDs in loose-object-idx line %q: (%v, %v)", line, sErr, cErr)
				}
				if !sID.IsNull() && !cID.IsNull() {
					gitPairs = append(gitPairs, Pair{StorageID: sID, CompatID: cID})
				}
			}
			tbl, err := NewMemoryTable(tc.storageFmt, idxPath, gitPairs...)
			if err != nil {
				t.Fatalf("NewMemoryTable: %v", err)
			}
			lookup := func(ctx context.Context, srcID object.ID, dstFmt object.Format) (object.ID, error) {
				if srcID.Format() == tc.storageFmt && dstFmt == tc.compatFmt {
					return tbl.LookupStorage(ctx, srcID)
				}
				return tbl.LookupCompat(ctx, srcID)
			}

			// Verify ConvertObject against `git rev-parse --output-object-format` and `git cat-file` for every object.
			checkTargets := []struct {
				kind object.Kind
				hex  string
			}{
				{kind: object.KindBlob, hex: blobHex},
				{kind: object.KindTree, hex: treeHex},
				{kind: object.KindCommit, hex: signedCommitHex},
				{kind: object.KindTag, hex: signedTagHex},
				{kind: object.KindCommit, hex: mergetagCommitHex},
			}
			for _, ct := range checkTargets {
				nativeID, err := object.ParseID(tc.storageFmt, ct.hex)
				if err != nil {
					t.Fatalf("ParseID(%s): %v", ct.hex, err)
				}
				wantCompatHex := oracle.RunTrimmed(ctx, repoDir, "rev-parse", "--output-object-format="+tc.compatFmt.String(), ct.hex)
				wantCompatID, err := object.ParseID(tc.compatFmt, wantCompatHex)
				if err != nil {
					t.Fatalf("ParseID compat(%s): %v", wantCompatHex, err)
				}

				nativeBytes := oracle.Run(ctx, repoDir, "cat-file", ct.kind.String(), ct.hex)
				compatBytes := oracle.Run(ctx, repoDir, "cat-file", ct.kind.String(), wantCompatHex)

				gotFwd, err := ConvertObject(ctx, ct.kind, nativeBytes, tc.storageFmt, tc.compatFmt, lookup)
				if err != nil {
					t.Fatalf("ConvertObject forward (%s %s): %v", ct.kind, ct.hex, err)
				}
				if gotFwd.ID != wantCompatID || !bytes.Equal(gotFwd.Content, compatBytes) {
					t.Fatalf("forward oracle mismatch for %s %s:\ngot ID:  %s\nwant ID: %s\ngot:\n%s\nwant:\n%s",
						ct.kind, ct.hex, gotFwd.ID, wantCompatID, string(gotFwd.Content), string(compatBytes))
				}

				gotRev, err := ConvertObject(ctx, ct.kind, compatBytes, tc.compatFmt, tc.storageFmt, lookup)
				if err != nil {
					t.Fatalf("ConvertObject reverse (%s %s): %v", ct.kind, wantCompatHex, err)
				}
				if gotRev.ID != nativeID || !bytes.Equal(gotRev.Content, nativeBytes) {
					t.Fatalf("reverse oracle mismatch for %s %s:\ngot ID:  %s\nwant ID: %s",
						ct.kind, wantCompatHex, gotRev.ID, nativeID)
				}
			}

			// Verify SignCommitTranslated and SignTagTranslated produce identical bytes & IDs to the pinned Git oracle.
			ident := object.Identity{
				Name:  "Alice Oracle",
				Email: "alice@example.com",
				When: object.RecordedTime{
					Seconds:       1700000500,
					OffsetMinutes: 0,
				},
			}
			treeNativeID, _ := object.ParseID(tc.storageFmt, treeHex)
			treeRaw := oracle.Run(ctx, repoDir, "cat-file", "tree", treeHex)
			treeLazy, err := object.NewLazyObject(treeNativeID, object.KindTree, object.NewBytesContent(treeRaw), nil)
			if err != nil {
				t.Fatalf("NewLazyObject tree: %v", err)
			}
			treeObj := treeLazy.(object.Tree)

			unsignedCommit, err := object.NewCommit(ctx, tc.storageFmt, object.CommitSpec{
				Tree:      treeObj,
				Author:    ident,
				Committer: ident,
				Message:   object.NewStringContent("Oracle signed commit\n"),
			})
			if err != nil {
				t.Fatalf("NewCommit: %v", err)
			}
			signer := sshKeygenSigner(sshKeygenBin, oracle.HomeDir(), keyPath)
			signedCommitRes, err := SignCommitTranslated(ctx, unsignedCommit, lookup, signer)
			if err != nil {
				t.Fatalf("SignCommitTranslated: %v", err)
			}

			gitSignedCommitCompatHex := oracle.RunTrimmed(ctx, repoDir, "rev-parse", "--output-object-format="+tc.compatFmt.String(), signedCommitHex)
			if signedCommitRes.NativeID.String() != signedCommitHex || signedCommitRes.CompatID.String() != gitSignedCommitCompatHex {
				t.Fatalf("SignCommitTranslated ID mismatch vs Git oracle:\ngot:  (%s, %s)\nwant: (%s, %s)",
					signedCommitRes.NativeID, signedCommitRes.CompatID, signedCommitHex, gitSignedCommitCompatHex)
			}

			unsignedTag, err := object.NewTag(ctx, tc.storageFmt, object.TagSpec{
				Target:  signedCommitRes.NativeCommit,
				Name:    "v1.0-oracle",
				Tagger:  opt.Of(ident),
				Message: object.NewStringContent("Oracle signed tag\n"),
			})
			if err != nil {
				t.Fatalf("NewTag: %v", err)
			}
			signedTagRes, err := SignTagTranslated(ctx, unsignedTag, lookup, signer)
			if err != nil {
				t.Fatalf("SignTagTranslated: %v", err)
			}
			gitSignedTagCompatHex := oracle.RunTrimmed(ctx, repoDir, "rev-parse", "--output-object-format="+tc.compatFmt.String(), signedTagHex)
			if signedTagRes.NativeID.String() != signedTagHex || signedTagRes.CompatID.String() != gitSignedTagCompatHex {
				t.Fatalf("SignTagTranslated ID mismatch vs Git oracle:\ngot:  (%s, %s)\nwant: (%s, %s)",
					signedTagRes.NativeID, signedTagRes.CompatID, signedTagHex, gitSignedTagCompatHex)
			}
		})
	}
}
