// Command blobless-remote-inspector demonstrates cloning a remote repository
// into pure memory with a blob:none filter, walking commits and computing
// tree-level diffs with zero blob downloads, and lazily hydrating only
// inspected files on demand.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "blobless-remote-inspector: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	const (
		format   = object.SHA256
		repoPath = "/acme/monorepo.git"
	)

	seed, err := buildRemoteRepository(ctx, format)
	if err != nil {
		return fmt.Errorf("build remote: %w", err)
	}
	srv := newSmartHTTPServer(seed.objs, seed.refs, repoPath)
	defer srv.Close()

	// 1. Assemble local in-memory stores with promisor provenance tracking and
	//    on-demand blob hydration wired against the remote HTTP server.
	insp, err := newBloblessInspector(format, srv.URL+repoPath)
	if err != nil {
		return err
	}

	// 2. Stage a blob:none partial fetch inside an isolated FetchQuarantine,
	//    promote it into the local store, and verify zero blobs were downloaded.
	mainBranch := reference.MustNewName("refs/heads/main")
	if err := insp.fetchBlobless(ctx, mainBranch, seed.tipCommitID); err != nil {
		return err
	}
	allBlobs := append([]object.ID{seed.tokenV1BlobID, seed.tokenV2BlobID}, seed.uninspected...)
	if err := insp.verifyPromisedAbsent(ctx, allBlobs); err != nil {
		return err
	}

	// 3. Resolve an abbreviated 10-character commit OID locally without network I/O.
	shortPrefix := seed.tipCommitID.String()[:10]
	resolvedTipID, err := insp.promStore.ResolvePrefix(ctx, shortPrefix)
	if err != nil {
		return fmt.Errorf("ResolvePrefix(%s): %w", shortPrefix, err)
	}
	if resolvedTipID != seed.tipCommitID {
		return fmt.Errorf("ResolvePrefix(%s) = %s, want %s", shortPrefix, resolvedTipID, seed.tipCommitID)
	}

	// 4. Run a path-pruned commit log + unified diff on services/auth/token.go.
	//    Tree diffs prune unrelated commits locally; only matched file blobs are
	//    hydrated on demand through the promisor reader.
	logRes, err := insp.inspectFileHistory(ctx, shortPrefix, "services/auth/token.go")
	if err != nil {
		return fmt.Errorf("path-pruned log: %w", err)
	}
	if len(logRes.Commits) != 2 {
		return fmt.Errorf("expected 2 path-pruned commits for services/auth/token.go, got %d", len(logRes.Commits))
	}

	// 5. Confirm matched blobs were hydrated while uninspected blobs stayed absent.
	for _, id := range []object.ID{seed.tokenV1BlobID, seed.tokenV2BlobID} {
		has, err := insp.baseObjs.Has(ctx, id)
		if err != nil {
			return err
		}
		if !has {
			return fmt.Errorf("expected matched blob %s to be hydrated on demand", id)
		}
	}
	var uninspectedMissing int
	for _, id := range seed.uninspected {
		has, err := insp.baseObjs.Has(ctx, id)
		if err != nil {
			return err
		}
		if has {
			return fmt.Errorf("non-inspected blob %s was unexpectedly downloaded", id)
		}
		uninspectedMissing++
	}

	latestPatch := string(logRes.Commits[0].Comparisons[0].PatchBytes)
	fmt.Fprintf(out, "short_prefix=%s resolved_tip=%s\n", shortPrefix, resolvedTipID)
	fmt.Fprintf(out, "pruned_commits=%d hydrated_blobs=%d uninspected_blobs_absent=%d\n",
		len(logRes.Commits), insp.hydratedBlobs.Load(), uninspectedMissing)
	for _, rec := range logRes.Commits {
		subject, _, _ := strings.Cut(string(rec.Message), "\n")
		fmt.Fprintf(out, "matched_commit=%s subject=%q\n", rec.ID.String()[:12], subject)
	}
	fmt.Fprintf(out, "patch_has_300_ttl=%v\n", strings.Contains(latestPatch, "+const MaxTTLSeconds = 300"))
	return nil
}
