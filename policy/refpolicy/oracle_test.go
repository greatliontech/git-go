//go:build gitgo_oracle

package refpolicy_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
)

func initOracleRepoWithObjects(t *testing.T, h *testoracle.Harness, refFormat string) (dir string, commitID, blobID object.ID, objs stubObjectReader) {
	t.Helper()
	ctx := context.Background()
	dir = t.TempDir()
	h.Run(ctx, dir, "init", "--bare", "--ref-format="+refFormat, "--initial-branch=main", dir)

	emptyTreeHex := strings.TrimSpace(string(h.RunStdin(ctx, dir, nil, "mktree")))
	commitHex := strings.TrimSpace(string(h.RunStdin(ctx, dir, []byte("oracle init\n"), "commit-tree", emptyTreeHex)))
	blobHex := strings.TrimSpace(string(h.RunStdin(ctx, dir, []byte("oracle blob\n"), "hash-object", "-w", "--stdin")))

	var err error
	commitID, err = object.ParseID(object.SHA1, commitHex)
	if err != nil {
		t.Fatalf("ParseID(commit): %v", err)
	}
	blobID, err = object.ParseID(object.SHA1, blobHex)
	if err != nil {
		t.Fatalf("ParseID(blob): %v", err)
	}

	blobObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("oracle blob\n"))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	treeObj, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	ident := object.Identity{
		Name:  "GitGo Oracle",
		Email: "oracle@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	commitObj, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      treeObj,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("oracle init\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}

	objs = stubObjectReader{
		blobID:   blobObj,
		commitID: commitObj,
	}
	return dir, commitID, blobID, objs
}

func TestOracleSymbolicRefAdmissionParity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := testoracle.NewHarness(t)
	symVal := refpolicy.NewValidator(refpolicy.NativeSymbolicRefOptions())

	for _, refFormat := range []string{"files", "reftable"} {
		t.Run(refFormat, func(t *testing.T) {
			t.Parallel()
			repoDir, _, _, _ := initOracleRepoWithObjects(t, h, refFormat)

			// 1. Symbolic write admission: git symbolic-ref <src> <target> vs ProfileNativeSymbolicRef.
			writeCases := []struct {
				src    string
				target string
				wantOK bool
			}{
				// HEAD symbolic-ref writes require a "refs/" target prefix.
				{src: "HEAD", target: "refs/heads/main", wantOK: true},
				{src: "HEAD", target: "refs/tags/v1", wantOK: true},
				{src: "HEAD", target: "refs/custom", wantOK: true},
				{src: "HEAD", target: "ORIG_HEAD", wantOK: false},
				{src: "HEAD", target: "FOO", wantOK: false},
				{src: "HEAD", target: "foo", wantOK: false},
				{src: "HEAD", target: "@", wantOK: false},
				{src: "HEAD", target: "refs/heads/bad..name", wantOK: false},
				{src: "HEAD", target: "refs/heads/branch.lock", wantOK: false},
				{src: "HEAD", target: "refs/heads/a@{0}", wantOK: false},

				// Non-HEAD sources allow one-level targets outside "refs/" under --allow-onelevel reference-name syntax.
				{src: "SYMBOLIC_REF", target: "refs/heads/main", wantOK: true},
				{src: "SYMBOLIC_REF", target: "ORIG_HEAD", wantOK: true},
				{src: "SYMBOLIC_REF", target: "foo", wantOK: true},
				{src: "ORIG_HEAD", target: "foo", wantOK: true},
				{src: "refs/heads/sym", target: "foo", wantOK: true},
				{src: "refs/alias", target: "ORIG_HEAD", wantOK: true},

				// Invalid target syntax on non-HEAD sources.
				{src: "SYMBOLIC_REF", target: "@", wantOK: false},
				{src: "SYMBOLIC_REF", target: "refs/heads/bad..name", wantOK: false},
				{src: "SYMBOLIC_REF", target: "refs/heads/x.lock", wantOK: false},
				{src: "SYMBOLIC_REF", target: "refs/heads/a@{0}", wantOK: false},
				{src: "SYMBOLIC_REF", target: "/refs/heads/main", wantOK: false},
				{src: "SYMBOLIC_REF", target: "refs/heads/main/", wantOK: false},

				// Pseudorefs / protected metadata and invalid source paths rejected by both git symbolic-ref and refpolicy.
				{src: "FETCH_HEAD", target: "refs/heads/main", wantOK: false},
				{src: "MERGE_HEAD", target: "refs/heads/main", wantOK: false},
				{src: "config", target: "refs/heads/main", wantOK: false},
				{src: "packed-refs", target: "refs/heads/main", wantOK: false},
				{src: "index", target: "refs/heads/main", wantOK: false},
				{src: "@", target: "refs/heads/main", wantOK: false},
				{src: "/refs/heads/main", target: "refs/heads/main", wantOK: false},
				{src: "refs//heads/main", target: "refs/heads/main", wantOK: false},
				{src: "refs/heads/main/", target: "refs/heads/main", wantOK: false},
				{src: "refs/a/../../b", target: "refs/heads/main", wantOK: false},
			}

			for _, tc := range writeCases {
				_, stderr, gitErr := h.Execute(ctx, testoracle.RunRequest{
					Dir:  repoDir,
					Args: []string{"symbolic-ref", tc.src, tc.target},
				})
				gitOK := gitErr == nil
				if gitOK != tc.wantOK {
					t.Fatalf("[%s] git symbolic-ref %q %q ok=%v (err=%v, stderr=%q), want ok=%v",
						refFormat, tc.src, tc.target, gitOK, gitErr, string(stderr), tc.wantOK)
				}

				valErr := symVal.Validate(ctx, reference.ValidationRequest{
					Op:           reference.ValidateOpUpdateOperand,
					OriginalName: reference.RawName(tc.src),
					New:          reference.SetSymbolic(reference.RawName(tc.target)),
				})
				if valErr == nil {
					valErr = symVal.Validate(ctx, reference.ValidationRequest{
						Op:           reference.ValidateOpUpdateTarget,
						OriginalName: reference.RawName(tc.src),
						TargetName:   reference.RawName(tc.src),
						New:          reference.SetSymbolic(reference.RawName(tc.target)),
					})
				}
				valOK := valErr == nil
				if valOK != gitOK {
					t.Fatalf("[%s] symbolic-ref parity mismatch on (%q -> %q): gitOK=%v (stderr=%q) vs valOK=%v (valErr=%v)",
						refFormat, tc.src, tc.target, gitOK, string(stderr), valOK, valErr)
				}
			}

			// 2. Symbolic read admission: git symbolic-ref <name> vs ValidateOpLookup.
			h.Run(ctx, repoDir, "symbolic-ref", "HEAD", "refs/heads/main")
			h.Run(ctx, repoDir, "symbolic-ref", "SYMBOLIC_READ", "foo")
			h.Run(ctx, repoDir, "symbolic-ref", "refs/heads/symread", "refs/heads/main")

			for _, readTC := range []struct {
				name   string
				wantOK bool
			}{
				{name: "HEAD", wantOK: true},
				{name: "SYMBOLIC_READ", wantOK: true},
				{name: "refs/heads/symread", wantOK: true},
				{name: "@", wantOK: false},
				{name: "refs/heads/bad..name", wantOK: false},
				{name: "refs/heads/x.lock", wantOK: false},
				{name: "/refs/heads/main", wantOK: false},
			} {
				_, stderr, gitErr := h.Execute(ctx, testoracle.RunRequest{
					Dir:  repoDir,
					Args: []string{"symbolic-ref", readTC.name},
				})
				gitOK := gitErr == nil
				valErr := symVal.Validate(ctx, reference.ValidationRequest{
					Op:           reference.ValidateOpLookup,
					OriginalName: reference.RawName(readTC.name),
				})
				valOK := valErr == nil
				if gitOK != readTC.wantOK || valOK != gitOK {
					t.Fatalf("[%s] symbolic-ref read %q: gitOK=%v (stderr=%q) valOK=%v (valErr=%v), want %v",
						refFormat, readTC.name, gitOK, string(stderr), valOK, valErr, readTC.wantOK)
				}
			}

			// 3. Symbolic delete admission: git symbolic-ref -d <name> refuses HEAD ("deleting 'HEAD' is not allowed")
			// and pseudorefs, while deleting non-HEAD symbolic refs cleanly.
			h.Run(ctx, repoDir, "symbolic-ref", "SYMBOLIC_DEL", "refs/heads/main")
			h.Run(ctx, repoDir, "symbolic-ref", "refs/heads/symdel", "refs/heads/main")

			for _, delTC := range []struct {
				name   string
				wantOK bool
			}{
				{name: "HEAD", wantOK: false},
				{name: "SYMBOLIC_DEL", wantOK: true},
				{name: "refs/heads/symdel", wantOK: true},
				{name: "FETCH_HEAD", wantOK: false},
				{name: "MERGE_HEAD", wantOK: false},
				{name: "@", wantOK: false},
				{name: "refs/heads/bad..del", wantOK: false},
			} {
				_, stderr, gitErr := h.Execute(ctx, testoracle.RunRequest{
					Dir:  repoDir,
					Args: []string{"symbolic-ref", "-d", delTC.name},
				})
				gitOK := gitErr == nil
				valErr := symVal.Validate(ctx, reference.ValidationRequest{
					Op:           reference.ValidateOpUpdateOperand,
					OriginalName: reference.RawName(delTC.name),
					New:          reference.Delete(),
				})
				if valErr == nil {
					valErr = symVal.Validate(ctx, reference.ValidationRequest{
						Op:           reference.ValidateOpUpdateTarget,
						OriginalName: reference.RawName(delTC.name),
						TargetName:   reference.RawName(delTC.name),
						New:          reference.Delete(),
					})
				}
				valOK := valErr == nil
				if gitOK != delTC.wantOK || valOK != gitOK {
					t.Fatalf("[%s] symbolic-ref -d %q: gitOK=%v (stderr=%q) valOK=%v (valErr=%v), want %v",
						refFormat, delTC.name, gitOK, string(stderr), valOK, valErr, delTC.wantOK)
				}
			}
		})
	}
}

func TestOracleUpdateRefAndCheckRefFormatParity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	// 1. Verify git check-ref-format (default vs --allow-onelevel) matches refpolicy.IsValidNativeRefSyntax(raw, false/true)
	// and refpolicy.IsValidRefName.
	checkDir := t.TempDir()
	for _, tc := range []struct {
		raw        string
		twoLevelOK bool
		onelevOK   bool
		validRefOK bool
	}{
		{raw: "refs/heads/main", twoLevelOK: true, onelevOK: true, validRefOK: true},
		{raw: "refs/tags/v1.0.0", twoLevelOK: true, onelevOK: true, validRefOK: true},
		{raw: "refs/tags/@", twoLevelOK: true, onelevOK: true, validRefOK: true},
		{raw: "refs/custom", twoLevelOK: true, onelevOK: true, validRefOK: true},
		{raw: "heads/main", twoLevelOK: true, onelevOK: true, validRefOK: false},
		{raw: "HEAD", twoLevelOK: false, onelevOK: true, validRefOK: true},
		{raw: "ORIG_HEAD", twoLevelOK: false, onelevOK: true, validRefOK: true},
		{raw: "FETCH_HEAD", twoLevelOK: false, onelevOK: true, validRefOK: false},
		{raw: "FOO", twoLevelOK: false, onelevOK: true, validRefOK: false},
		{raw: "foo", twoLevelOK: false, onelevOK: true, validRefOK: false},
		{raw: "@", twoLevelOK: false, onelevOK: false, validRefOK: false},
		{raw: "refs/heads/bad..name", twoLevelOK: false, onelevOK: false, validRefOK: false},
		{raw: "refs/heads/branch.lock", twoLevelOK: false, onelevOK: false, validRefOK: false},
		{raw: "refs/heads/.hidden", twoLevelOK: false, onelevOK: false, validRefOK: false},
		{raw: "refs/heads/a@{0}", twoLevelOK: false, onelevOK: false, validRefOK: false},
		{raw: "/refs/heads/main", twoLevelOK: false, onelevOK: false, validRefOK: false},
		{raw: "refs/heads/main/", twoLevelOK: false, onelevOK: false, validRefOK: false},
	} {
		_, _, twoLevelGitErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:  checkDir,
			Args: []string{"check-ref-format", tc.raw},
		})
		_, _, onelevGitErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:  checkDir,
			Args: []string{"check-ref-format", "--allow-onelevel", tc.raw},
		})
		if (twoLevelGitErr == nil) != tc.twoLevelOK || refpolicy.IsValidNativeRefSyntax(tc.raw, false) != tc.twoLevelOK {
			t.Fatalf("check-ref-format(%q): gitOK=%v IsValidNativeRefSyntax(false)=%v, want %v",
				tc.raw, twoLevelGitErr == nil, refpolicy.IsValidNativeRefSyntax(tc.raw, false), tc.twoLevelOK)
		}
		if (onelevGitErr == nil) != tc.onelevOK || refpolicy.IsValidNativeRefSyntax(tc.raw, true) != tc.onelevOK {
			t.Fatalf("check-ref-format --allow-onelevel(%q): gitOK=%v IsValidNativeRefSyntax(true)=%v, want %v",
				tc.raw, onelevGitErr == nil, refpolicy.IsValidNativeRefSyntax(tc.raw, true), tc.onelevOK)
		}
		if refpolicy.IsValidRefName(tc.raw) != tc.validRefOK {
			t.Fatalf("IsValidRefName(%q) = %v, want %v", tc.raw, refpolicy.IsValidRefName(tc.raw), tc.validRefOK)
		}
	}

	// 2. Verify update-ref admission parity (direct writes, non-commit branch rejection, symref-update HEAD -> foo).
	for _, refFormat := range []string{"files", "reftable"} {
		t.Run(refFormat, func(t *testing.T) {
			t.Parallel()
			repoDir, commitID, blobID, objs := initOracleRepoWithObjects(t, h, refFormat)
			natVal := refpolicy.NewValidator(refpolicy.Options{
				Profile: refpolicy.ProfileNativeUpdateRef,
				Objects: objs,
			})

			directCases := []struct {
				name   string
				id     object.ID
				wantOK bool
			}{
				{name: "refs/heads/main", id: commitID, wantOK: true},
				{name: "refs/heads/main", id: blobID, wantOK: false},
				{name: "HEAD", id: blobID, wantOK: false},
				{name: "refs/tags/blob-tag", id: blobID, wantOK: true},
				{name: "FOO", id: blobID, wantOK: true},
				{name: "foo", id: commitID, wantOK: true},
				{name: "FETCH_HEAD", id: commitID, wantOK: false},
				{name: "MERGE_HEAD", id: commitID, wantOK: false},
				{name: "@", id: commitID, wantOK: false},
				{name: "refs/heads/bad..name", id: commitID, wantOK: false},
			}
			for _, tc := range directCases {
				_, stderr, gitErr := h.Execute(ctx, testoracle.RunRequest{
					Dir:  repoDir,
					Args: []string{"update-ref", "--no-deref", tc.name, tc.id.String()},
				})
				gitOK := gitErr == nil
				valErr := natVal.Validate(ctx, reference.ValidationRequest{
					Op:           reference.ValidateOpUpdateOperand,
					OriginalName: reference.RawName(tc.name),
					NoDeref:      true,
					New:          reference.SetDirect(tc.id),
				})
				if valErr == nil {
					valErr = natVal.Validate(ctx, reference.ValidationRequest{
						Op:           reference.ValidateOpUpdateTarget,
						OriginalName: reference.RawName(tc.name),
						TargetName:   reference.RawName(tc.name),
						NoDeref:      true,
						New:          reference.SetDirect(tc.id),
					})
				}
				valOK := valErr == nil
				if gitOK != tc.wantOK || valOK != gitOK {
					t.Fatalf("[%s] update-ref --no-deref %q %s: gitOK=%v (stderr=%q) valOK=%v (valErr=%v), want %v",
						refFormat, tc.name, tc.id, gitOK, string(stderr), valOK, valErr, tc.wantOK)
				}
			}

			// Contrast with symbolic-ref: git update-ref --stdin symref-update HEAD foo SUCCEEDS,
			// while ProfileNativeSymbolicRef rejects HEAD -> foo with ErrInvalidNewValue!
			stdinCmd := fmt.Sprintf("symref-update HEAD foo\n")
			_, stderr, gitSymErr := h.Execute(ctx, testoracle.RunRequest{
				Dir:   repoDir,
				Stdin: []byte(stdinCmd),
				Args:  []string{"update-ref", "--no-deref", "--stdin"},
			})
			if gitSymErr != nil {
				t.Fatalf("[%s] update-ref symref-update HEAD foo failed: %v (stderr=%q)", refFormat, gitSymErr, string(stderr))
			}
			if err := natVal.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateOperand,
				OriginalName: refpolicy.MustName("HEAD"),
				NoDeref:      true,
				New:          reference.SetSymbolic(reference.RawName("foo")),
			}); err != nil {
				t.Fatalf("[%s] ProfileNativeUpdateRef rejected HEAD -> foo: %v", refFormat, err)
			}
			symVal := refpolicy.NewValidator(refpolicy.NativeSymbolicRefOptions())
			if err := symVal.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateOperand,
				OriginalName: refpolicy.MustName("HEAD"),
				NoDeref:      true,
				New:          reference.SetSymbolic(reference.RawName("foo")),
			}); !errors.Is(err, reference.ErrInvalidNewValue) {
				t.Fatalf("[%s] ProfileNativeSymbolicRef admitted HEAD -> foo: %v, want ErrInvalidNewValue", refFormat, err)
			}
		})
	}
}
