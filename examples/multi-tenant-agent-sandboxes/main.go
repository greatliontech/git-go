// Command multi-tenant-agent-sandboxes demonstrates isolating concurrent agent
// sandboxes over one read-only shared packfile using per-tenant in-memory
// object deltas, hidden reference namespaces with capability-unwrap blocking,
// and copy-on-write tree workspaces.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
	refreftable "github.com/greatliontech/git-go/stores/reference/reftable"
	"github.com/greatliontech/git-go/worktree"
)

const sandboxCount = 26

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "multi-tenant-agent-sandboxes: %v\n", err)
		os.Exit(1)
	}
}

type tenantSandbox struct {
	tenantID   string
	deltaObjs  *objmem.Store
	objects    *multi.Store
	sharedRefs reference.Store
	worktree   *worktree.Worktree
	workspace  *worktree.TreeWorkspace
}

func seedBasePack(ctx context.Context, packDir string, format object.Format) (*objpack.Store, object.ID, object.ID, error) {
	basePack, err := objpack.Open(ctx, packDir, format, objpack.DefaultOptions())
	if err != nil {
		return nil, object.ID{}, object.ID{}, err
	}

	readmeBlob, err := object.NewBlob(ctx, format, object.NewStringContent("# Shared Monorepo Base\n"))
	if err != nil {
		_ = basePack.Close()
		return nil, object.ID{}, object.ID{}, err
	}
	libBlob, err := object.NewBlob(ctx, format, object.NewStringContent("package core\n\nconst Version = \"1.0.0\"\n"))
	if err != nil {
		_ = basePack.Close()
		return nil, object.ID{}, object.ID{}, err
	}
	coreEntry, err := object.NewEntry("version.go", object.ModeRegular, libBlob)
	if err != nil {
		_ = basePack.Close()
		return nil, object.ID{}, object.ID{}, err
	}
	coreTree, err := object.NewTree(ctx, format, []object.Entry{coreEntry})
	if err != nil {
		_ = basePack.Close()
		return nil, object.ID{}, object.ID{}, err
	}
	readmeEntry, err := object.NewEntry("README.md", object.ModeRegular, readmeBlob)
	if err != nil {
		_ = basePack.Close()
		return nil, object.ID{}, object.ID{}, err
	}
	coreDirEntry, err := object.NewEntry("core", object.ModeDir, coreTree)
	if err != nil {
		_ = basePack.Close()
		return nil, object.ID{}, object.ID{}, err
	}
	rootTree, err := object.NewTree(ctx, format, []object.Entry{readmeEntry, coreDirEntry})
	if err != nil {
		_ = basePack.Close()
		return nil, object.ID{}, object.ID{}, err
	}
	ident := object.Identity{
		Name:  "Platform Seed",
		Email: "platform@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	seedCommit, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      rootTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("seed shared monorepo pack\n"),
	})
	if err != nil {
		_ = basePack.Close()
		return nil, object.ID{}, object.ID{}, err
	}
	if err := basePack.Persist(ctx, seedCommit); err != nil {
		_ = basePack.Close()
		return nil, object.ID{}, object.ID{}, err
	}
	return basePack, seedCommit.ID(), readmeBlob.ID(), nil
}

func provisionSandbox(
	ctx context.Context,
	baseObjs multi.ReadTier,
	sharedStack *refreftable.Store,
	tenantID string,
	seedCommit object.ID,
) (*tenantSandbox, error) {
	format := baseObjs.Format()

	deltaObjs, err := objmem.New(format, objmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	sandboxObjs, err := multi.NewStore(deltaObjs, baseObjs)
	if err != nil {
		return nil, err
	}

	sharedPrefix, err := namespace.NewPrefix("tenants/" + tenantID + "/shared")
	if err != nil {
		return nil, err
	}
	privatePrefix, err := namespace.NewPrefix("tenants/" + tenantID + "/private")
	if err != nil {
		return nil, err
	}
	tenantSharedRefs := namespace.Wrap(sharedStack, sharedPrefix)
	tenantPrivateRefs := namespace.Wrap(sharedStack, privatePrefix)

	mainBranch := reference.MustNewName("refs/heads/main")
	idx, err := idxmem.New(format, idxmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	sessOpts := worktree.DefaultTreeSessionOptions()
	sessOpts.Branch = mainBranch
	wt, ws, err := worktree.OpenTreeSession(ctx, sandboxObjs, tenantSharedRefs, tenantPrivateRefs, idx, sessOpts)
	if err != nil {
		return nil, err
	}

	return &tenantSandbox{
		tenantID:   tenantID,
		deltaObjs:  deltaObjs,
		objects:    sandboxObjs,
		sharedRefs: tenantSharedRefs,
		worktree:   wt,
		workspace:  ws,
	}, nil
}

type agentResult struct {
	tenantID       string
	commitID       object.ID
	speculativeID  object.ID
	deltaObjCount  int
	visibleRefs    []string
	unwrapEscaped  bool
	sharedReadable bool
}

func run(ctx context.Context, out io.Writer) error {
	const format = object.SHA256

	tmpDir, err := os.MkdirTemp("", "gitgo-agent-sandboxes-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	packDir := filepath.Join(tmpDir, "shared-packs")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		return err
	}

	basePack, seedCommitID, baseReadmeID, err := seedBasePack(ctx, packDir, format)
	if err != nil {
		return fmt.Errorf("seed base pack: %w", err)
	}
	defer func() { _ = basePack.Close() }()

	var initialBaseObjCount int
	if err := basePack.Each(ctx, func(object.ID) error {
		initialBaseObjCount++
		return nil
	}); err != nil {
		return err
	}

	rtOpts := refreftable.DefaultOptions()
	rtOpts.CompactionFactor = 8
	rtOpts.LockTimeout = 10 * time.Second
	rtOpts.CoordinationLockTimeout = 10 * time.Second
	stackTree := filetree.NewMem(filetree.MemOptions{})
	sharedStack, err := refreftable.OpenTree(ctx, stackTree, format, rtOpts)
	if err != nil {
		return fmt.Errorf("open shared reftable: %w", err)
	}
	defer func() { _ = sharedStack.Close() }()

	// Seed all tenant main branches in one atomic reftable batch, then provision
	// 26 isolated sandboxes over the shared pack pool and reftable stack.
	seedUpdates := make([]reference.Update, sandboxCount)
	for i := range sandboxCount {
		seedUpdates[i] = reference.Update{
			Name: reference.MustNewName(fmt.Sprintf("tenants/agent-%02d/shared/refs/heads/main", i)),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(seedCommitID),
		}
	}
	if _, err := sharedStack.Update(ctx, reference.Batch{Updates: seedUpdates}); err != nil {
		return fmt.Errorf("seed tenant branches: %w", err)
	}

	sandboxes := make([]*tenantSandbox, sandboxCount)
	for i := range sandboxCount {
		tenantID := fmt.Sprintf("agent-%02d", i)
		sb, err := provisionSandbox(ctx, basePack, sharedStack, tenantID, seedCommitID)
		if err != nil {
			return fmt.Errorf("provision %s: %w", tenantID, err)
		}
		sandboxes[i] = sb
	}

	// Execute concurrent isolated branch switches, copy-on-write edits, and commits.
	results := make([]agentResult, sandboxCount)
	errs := make([]error, sandboxCount)
	var wg sync.WaitGroup
	wg.Add(sandboxCount)
	for i, sb := range sandboxes {
		go func(idx int, sb *tenantSandbox) {
			defer wg.Done()

			// Verify confinement: namespace.Wrap omits StoreUnwrapper so sandboxes
			// cannot unwrap the backing *refreftable.Store.
			_, escaped := reference.UnwrapAs[*refreftable.Store](sb.sharedRefs)

			// Verify shared base files are readable lazily without materializing unchanged dirs.
			baseData, err := sb.workspace.ReadFile(ctx, "core/version.go")
			if err != nil {
				errs[idx] = err
				return
			}
			sharedOK := strings.Contains(string(baseData), `Version = "1.0.0"`)

			// Clone the copy-on-write TreeWorkspace in O(1) for a speculative draft
			// that does not mutate the live sandbox workspace.
			speculative := sb.workspace.Clone()
			if err := speculative.WriteFile(ctx, "draft.txt", strings.NewReader("speculative-"+sb.tenantID+"\n"), worktree.DefaultWriteOptions()); err != nil {
				errs[idx] = err
				return
			}
			specTree, err := speculative.Tree(ctx, nil)
			if err != nil {
				errs[idx] = err
				return
			}

			// Write, stage, and commit an isolated agent change.
			relPath := fmt.Sprintf("agents/%s/solution.go", sb.tenantID)
			payload := fmt.Sprintf("package solution\n\nconst Agent = %q\n", sb.tenantID)
			if err := sb.workspace.WriteFile(ctx, relPath, strings.NewReader(payload), worktree.WriteOptions{CreateParents: true}); err != nil {
				errs[idx] = err
				return
			}
			addOpts := worktree.DefaultAddOptions()
			addOpts.Items = worktree.LiteralAddItems(relPath)
			if _, err := sb.worktree.Add(ctx, addOpts); err != nil {
				errs[idx] = err
				return
			}

			actor := merge.ActorFromIdentity(object.Identity{
				Name:  sb.tenantID,
				Email: sb.tenantID + "@agents.example.com",
				When:  object.RecordedTime{Seconds: 1700001000 + int64(idx)},
			})
			commitOpts := worktree.DefaultCommitOptions()
			commitOpts.Prepare.Author = actor
			commitOpts.Prepare.Committer = actor
			commitOpts.Prepare.Message = []byte(fmt.Sprintf("implement solution for %s\n", sb.tenantID))
			commitRes, err := sb.worktree.Commit(ctx, commitOpts)
			if err != nil {
				errs[idx] = err
				return
			}

			var deltaCount int
			if err := sb.deltaObjs.Each(ctx, func(object.ID) error {
				deltaCount++
				return nil
			}); err != nil {
				errs[idx] = err
				return
			}

			var refs []string
			if err := sb.sharedRefs.Each(ctx, "refs/", func(r reference.Ref) error {
				refs = append(refs, r.Name)
				return nil
			}); err != nil {
				errs[idx] = err
				return
			}

			results[idx] = agentResult{
				tenantID:       sb.tenantID,
				commitID:       commitRes.ID(),
				speculativeID:  specTree.ID(),
				deltaObjCount:  deltaCount,
				visibleRefs:    refs,
				unwrapEscaped:  escaped,
				sharedReadable: sharedOK,
			}
		}(i, sb)
	}
	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("concurrent sandbox execution: %w", err)
	}

	// Verify shared base pack was never mutated and refuses fallback object deletion.
	if del, ok := object.UnwrapAs[object.Deleter](sandboxes[0].objects); ok {
		if err := del.Delete(ctx, baseReadmeID); err == nil {
			return errors.New("expected deletion of shared fallback object to fail")
		}
	}
	var finalBaseObjCount int
	if err := basePack.Each(ctx, func(object.ID) error {
		finalBaseObjCount++
		return nil
	}); err != nil {
		return err
	}
	if finalBaseObjCount != initialBaseObjCount || len(basePack.Packfiles()) != 1 {
		return fmt.Errorf("shared base pack mutated: initial=%d final=%d packs=%d",
			initialBaseObjCount, finalBaseObjCount, len(basePack.Packfiles()))
	}

	// Verify unique commits and strict namespace isolation across all 26 sandboxes.
	seenCommits := make(map[object.ID]bool, sandboxCount)
	for i, r := range results {
		if r.unwrapEscaped {
			return fmt.Errorf("tenant %s unwrapped backing reftable store", r.tenantID)
		}
		if !r.sharedReadable {
			return fmt.Errorf("tenant %s failed reading shared base tree", r.tenantID)
		}
		if _, err := sandboxes[i].workspace.Lstat(ctx, "draft.txt"); !errors.Is(err, worktree.ErrNoEntry) {
			return fmt.Errorf("tenant %s speculative clone leaked draft.txt into live workspace: %v", r.tenantID, err)
		}
		seenCommits[r.commitID] = true
		wantRefs := []string{"refs/heads/main"}
		if !slices.Equal(r.visibleRefs, wantRefs) {
			return fmt.Errorf("tenant %s visible refs = %v, want %v", r.tenantID, r.visibleRefs, wantRefs)
		}
	}
	if len(seenCommits) != sandboxCount {
		return fmt.Errorf("expected %d distinct agent commits, got %d", sandboxCount, len(seenCommits))
	}

	var totalRawStackRefs int
	if err := sharedStack.Each(ctx, "tenants/", func(reference.Ref) error {
		totalRawStackRefs++
		return nil
	}); err != nil {
		return err
	}

	fmt.Fprintf(out, "sandboxes=%d distinct_commits=%d base_packs=%d base_objects=%d\n",
		sandboxCount, len(seenCommits), len(basePack.Packfiles()), finalBaseObjCount)
	fmt.Fprintf(out, "reftable_total_tenant_refs=%d unwrap_escaped=false sample_delta_objects=%d\n",
		totalRawStackRefs, results[0].deltaObjCount)
	fmt.Fprintf(out, "first_agent=%s commit=%s last_agent=%s commit=%s\n",
		results[0].tenantID, results[0].commitID.String()[:12],
		results[sandboxCount-1].tenantID, results[sandboxCount-1].commitID.String()[:12])
	return nil
}
