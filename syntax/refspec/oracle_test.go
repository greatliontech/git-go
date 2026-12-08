//go:build gitgo_oracle

package refspec_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleRefspecGrammarAndMappingParity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-native",
		"REQ-remote-grammar",
		"REQ-remote-wildcard",
		"REQ-remote-fetch-forms",
		"REQ-remote-push-forms",
		"REQ-remote-negative",
		"REQ-remote-fetch-match",
		"REQ-remote-push-match",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	// 1. Differential grammar check against `git check-ref-format --allow-onelevel --refspec-pattern`
	//    (excluding single `@`, which refspec grammar rewrites to `HEAD` before calling check-ref-format).
	patternCorpus := []string{
		"refs/heads/*",
		"refs/heads/foo*bar",
		"*",
		"refs/heads/*/*",
		"refs/heads/..bad/*",
		"refs/heads/*.lock",
		".hidden/*",
		"@*",
		"foo.*",
		"foo*.",
	}
	for _, pat := range patternCorpus {
		_, _, oracleErr := h.Execute(ctx, testoracle.RunRequest{
			Args: []string{"check-ref-format", "--allow-onelevel", "--refspec-pattern", pat},
		})
		oracleValid := oracleErr == nil

		_, ourErr := refspec.Parse("^"+pat, refspec.ModeFetch, object.SHA1)
		ourValid := ourErr == nil
		if ourValid != oracleValid {
			t.Fatalf("refspec pattern %q: ourValid=%v (err=%v) != oracleValid=%v (err=%v)", pat, ourValid, ourErr, oracleValid, oracleErr)
		}
	}

	// 2. Differential end-to-end fetch + negative refspec + push shorthand mapping against native `git fetch` & `git push`!
	root := t.TempDir()
	remoteDir := filepath.Join(root, "remote.git")
	localDir := filepath.Join(root, "local")
	h.Run(ctx, "", "init", "--bare", "--initial-branch=main", remoteDir)
	h.Run(ctx, "", "init", "--initial-branch=main", localDir)

	h.Run(ctx, localDir, "commit", "--allow-empty", "-m", "init")
	headHex := strings.TrimSpace(string(h.Run(ctx, localDir, "rev-parse", "HEAD")))
	headID, err := object.ParseID(object.SHA1, headHex)
	if err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, localDir, "branch", "feat")
	h.Run(ctx, localDir, "branch", "wip")
	h.Run(ctx, localDir, "branch", "foo")
	h.Run(ctx, localDir, "update-ref", "refs/remotes/foo", headHex)
	h.Run(ctx, localDir, "tag", "v1.0")

	fileAllow := map[string]string{"protocol.allow": "always"}
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:     localDir,
		Configs: fileAllow,
		Args:    []string{"push", remoteDir, "foo:dest-branch", "v1.0:dest-tag", "refs/heads/main:refs/heads/main", "refs/heads/wip:refs/heads/wip"},
	})

	pushSpecs, err := refspec.ParseAll([]string{"foo:dest-branch", "v1.0:dest-tag"}, refspec.ModePush, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	mappedPush, err := refspec.MapPush(ctx, refspec.PushMapRequest{
		Format: object.SHA1,
		Specs:  pushSpecs,
		LocalRefs: []refspec.ListedRef{
			{Name: "refs/heads/foo", ID: headID},
			{Name: "refs/remotes/foo", ID: headID},
			{Name: "refs/tags/v1.0", ID: headID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range mappedPush {
		gotRemoteHex := strings.TrimSpace(string(h.Run(ctx, remoteDir, "rev-parse", "--verify", c.Destination.String())))
		if gotRemoteHex != headHex {
			t.Fatalf("remote %s = %s, want %s", c.Destination, gotRemoteHex, headHex)
		}
	}

	// Detached `HEAD` push without destination (`git push <remote> HEAD`) fails in BOTH native Git and `MapPush`!
	detachedDir := filepath.Join(root, "detached")
	h.Run(ctx, "", "init", "--initial-branch=main", detachedDir)
	h.Run(ctx, detachedDir, "commit", "--allow-empty", "-m", "detached-init")
	h.Run(ctx, detachedDir, "checkout", "--detach", "HEAD")
	if _, _, detErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:     detachedDir,
		Configs: fileAllow,
		Args:    []string{"push", remoteDir, "HEAD"},
	}); detErr == nil {
		t.Fatalf("oracle unexpectedly accepted detached 'git push <remote> HEAD'")
	}
	detSpec, _ := refspec.Parse("HEAD", refspec.ModePush, object.SHA1)
	if _, err := refspec.MapPush(ctx, refspec.PushMapRequest{
		Format:     object.SHA1,
		Specs:      []refspec.Spec{detSpec},
		LocalRefs:  []refspec.ListedRef{{Name: "HEAD", ID: headID}},
		RemoteRefs: []refspec.ListedRef{{Name: "HEAD", ID: headID}, {Name: "refs/heads/main", ID: headID}},
	}); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("MapPush detached HEAD = %v, want ErrInvalidRemotePlan", err)
	}

	// Fetch into a fresh consumer repo with `+refs/heads/*:refs/remotes/up/*`, `^refs/heads/wip`,
	// AND `refs/heads/main:ORIG_HEAD` (verifying root-name destination qualifies to `refs/heads/ORIG_HEAD`)!
	consumerDir := filepath.Join(root, "consumer")
	h.Run(ctx, "", "init", "--initial-branch=main", consumerDir)
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:     consumerDir,
		Configs: fileAllow,
		Args:    []string{"fetch", remoteDir, "+refs/heads/*:refs/remotes/up/*", "^refs/heads/wip", "refs/heads/main:ORIG_HEAD"},
	})

	if _, _, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:  consumerDir,
		Args: []string{"rev-parse", "--verify", "refs/remotes/up/wip"},
	}); err == nil {
		t.Fatalf("oracle unexpectedly fetched excluded refs/heads/wip")
	}
	gotOrigBranch := strings.TrimSpace(string(h.Run(ctx, consumerDir, "rev-parse", "--verify", "refs/heads/ORIG_HEAD")))
	if gotOrigBranch != headHex {
		t.Fatalf("oracle refs/heads/ORIG_HEAD = %q, want %q", gotOrigBranch, headHex)
	}

	fetchSpecs, err := refspec.ParseAll([]string{
		"+refs/heads/*:refs/remotes/up/*",
		"^refs/heads/wip",
		"refs/heads/main:ORIG_HEAD",
	}, refspec.ModeFetch, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	mappedFetch, err := refspec.MapFetch(ctx, refspec.FetchMapRequest{
		Format: object.SHA1,
		Specs:  fetchSpecs,
		RemoteRefs: []refspec.ListedRef{
			{Name: "refs/heads/main", ID: headID},
			{Name: "refs/heads/dest-branch", ID: headID},
			{Name: "refs/heads/wip", ID: headID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mappedFetch) != 3 ||
		mappedFetch[0].Destination.String() != "refs/remotes/up/main" ||
		mappedFetch[1].Destination.String() != "refs/remotes/up/dest-branch" ||
		mappedFetch[2].Destination.String() != "refs/heads/ORIG_HEAD" {
		t.Fatalf("MapFetch mismatch vs oracle: %+v", mappedFetch)
	}
}
