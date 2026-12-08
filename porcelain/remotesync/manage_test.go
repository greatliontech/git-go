package remotesync_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRemoteManagementAddListRenameRemoveSetHeadSetBranchesGetSetURLShowPruneAndUpdate(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-remote-list",
		"REQ-porcelain-remote-add",
		"REQ-porcelain-remote-rename",
		"REQ-porcelain-remote-rename-refs",
		"REQ-porcelain-remote-remove",
		"REQ-porcelain-remote-set-head",
		"REQ-porcelain-remote-set-branches",
		"REQ-porcelain-remote-get-url",
		"REQ-porcelain-remote-set-url",
		"REQ-porcelain-remote-show",
		"REQ-porcelain-remote-prune",
		"REQ-porcelain-remote-update",
		"REQ-porcelain-remote-guarantee",
	)

	ctx := context.Background()
	upstream := newMemRepoFixture(t)
	c1 := upstream.writeCommit(t, ctx, map[string]string{"a.txt": "v1\n"}, nil, "init\n")
	c2 := upstream.writeCommit(t, ctx, map[string]string{"a.txt": "v2\n"}, []object.Commit{c1}, "second\n")
	upstream.setRef(t, ctx, "refs/heads/main", c2.ID())
	upstream.setRef(t, ctx, "refs/heads/dev", c1.ID())
	upstream.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	local := newMemRepoFixture(t)
	tgt := local.repoTarget(t)

	// 1. Add validation & prefix-conflict preconditions (`REQ-porcelain-remote-add`).
	badAdd := remotesync.DefaultAddOptions()
	badAdd.Config = local.cfg
	badAdd.Name = "origin"
	badAdd.URL = "https://example.com/repo.git"
	badAdd.Mirror = remotesync.AddMirrorFetch
	badAdd.DefaultBranch = "main"
	if _, err := remotesync.Add(ctx, tgt, badAdd); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Add(MirrorFetch+DefaultBranch) = %v, want ErrInvalidOptions", err)
	}
	badAdd.DefaultBranch = ""
	badAdd.Mirror = remotesync.AddMirrorPush
	badAdd.TrackedBranches = []string{"main"}
	if _, err := remotesync.Add(ctx, tgt, badAdd); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Add(MirrorPush+TrackedBranches) = %v, want ErrInvalidOptions", err)
	}

	addOpts := remotesync.DefaultAddOptions()
	addOpts.Config = local.cfg
	addOpts.Name = "origin"
	addOpts.URL = "https://example.com/repo.git"
	addOpts.ImmediateFetch = true
	addOpts.Peer = upstream.localPeer(t)
	addOpts.DefaultBranch = "main"
	addOpts.TagMode = settings.TagsNone
	addOpts.Committer = local.committer
	addRes, err := remotesync.Add(ctx, tgt, addOpts)
	if err != nil {
		t.Fatalf("Add(origin): %v", err)
	}
	if addRes.SymbolicHead.String() != "refs/remotes/origin/main" || addRes.Fetch == nil {
		t.Fatalf("unexpected AddResult: %+v", addRes)
	}

	// Prefix collision `origin/sub` beside `origin` MUST fail as PreconditionFailedError!
	collAdd := remotesync.DefaultAddOptions()
	collAdd.Config = local.cfg
	collAdd.Name = "origin/sub"
	collAdd.URL = "https://example.com/sub.git"
	if _, err := remotesync.Add(ctx, tgt, collAdd); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Add(origin/sub prefix conflict) = %v, want ErrPreconditionFailed", err)
	}

	// 2. List (`REQ-porcelain-remote-list`) & GetURL/SetURL (`REQ-porcelain-remote-get-url`, `REQ-porcelain-remote-set-url`).
	listed, err := remotesync.List(ctx, tgt, remotesync.ListOptions{Config: local.cfg})
	if err != nil || len(listed) != 1 || listed[0].Name != "origin" {
		t.Fatalf("List = (%+v, %v)", listed, err)
	}

	if err := remotesync.SetURL(ctx, tgt, remotesync.SetURLOptions{
		Config: local.cfg,
		Name:   "origin",
		Mode:   remotesync.SetURLAdd,
		URL:    "https://backup.example.com/repo.git",
	}); err != nil {
		t.Fatalf("SetURL(Add): %v", err)
	}
	// Replace without OldURLPattern when 2 URLs exist MUST fail as PreconditionFailedError!
	if err := remotesync.SetURL(ctx, tgt, remotesync.SetURLOptions{
		Config: local.cfg,
		Name:   "origin",
		Mode:   remotesync.SetURLReplace,
		URL:    "https://single.example.com/repo.git",
	}); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("SetURL(Replace multi without pattern) = %v, want ErrPreconditionFailed", err)
	}
	// Missing RegexCompiler when OldURLPattern is set MUST fail with regex.ErrCapabilityUnavailable!
	if err := remotesync.SetURL(ctx, tgt, remotesync.SetURLOptions{
		Config:        local.cfg,
		Name:          "origin",
		Mode:          remotesync.SetURLReplace,
		URL:           "https://mirror.example.com/repo.git",
		OldURLPattern: "^https://backup\\.",
	}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("SetURL(nil RegexCompiler) = %v, want regex.ErrCapabilityUnavailable", err)
	}
	// POSIX-disabled RegexCompiler preserves regex.ErrCapabilityUnavailable unwrapped!
	noPosixComp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: false})
	if err := remotesync.SetURL(ctx, tgt, remotesync.SetURLOptions{
		Config:        local.cfg,
		Name:          "origin",
		Mode:          remotesync.SetURLReplace,
		URL:           "https://mirror.example.com/repo.git",
		OldURLPattern: "^https://backup\\.",
		RegexCompiler: noPosixComp,
	}); !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("SetURL(POSIX-disabled RegexCompiler) = %v, want regex.ErrCapabilityUnavailable", err)
	}
	// Replace with explicit ERE RegexCompiler matching exactly 1 entry succeeds!
	ereComp := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	if err := remotesync.SetURL(ctx, tgt, remotesync.SetURLOptions{
		Config:        local.cfg,
		Name:          "origin",
		Mode:          remotesync.SetURLReplace,
		URL:           "https://mirror.example.com/repo.git",
		OldURLPattern: "^https://backup\\.",
		RegexCompiler: ereComp,
	}); err != nil {
		t.Fatalf("SetURL(Replace with ERE): %v", err)
	}
	// Delete with direct OldURLMatcher removes mirror URL without RegexCompiler, while deleting the last fetch URL is refused!
	delMatcher, err := ereComp.Compile(ctx, "mirror\\.example\\.com", regex.CompileOptions{Dialect: regex.DialectERE})
	if err != nil {
		t.Fatal(err)
	}
	if err := remotesync.SetURL(ctx, tgt, remotesync.SetURLOptions{
		Config:        local.cfg,
		Name:          "origin",
		Mode:          remotesync.SetURLDelete,
		OldURLMatcher: delMatcher,
	}); err != nil {
		t.Fatalf("SetURL(Delete mirror via OldURLMatcher): %v", err)
	}
	if err := remotesync.SetURL(ctx, tgt, remotesync.SetURLOptions{
		Config:        local.cfg,
		Name:          "origin",
		Mode:          remotesync.SetURLDelete,
		OldURLPattern: "example\\.com",
		RegexCompiler: ereComp,
	}); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("SetURL(Delete all fetch URLs) = %v, want ErrPreconditionFailed", err)
	}
	urls, err := remotesync.GetURL(ctx, tgt, remotesync.GetURLOptions{Config: local.cfg, Name: "origin", All: true})
	if err != nil || !slices.Equal(urls, []string{"https://example.com/repo.git"}) {
		t.Fatalf("GetURL = (%v, %v)", urls, err)
	}

	// 3. SetBranches & SetHead (`REQ-porcelain-remote-set-branches`, `REQ-porcelain-remote-set-head`).
	appendRawConfig(t, local.cfgDir, "[remote \"origin\"]\n\tfollowRemoteHEAD = always")
	shRes, err := remotesync.SetHead(ctx, tgt, remotesync.SetHeadOptions{
		Config:    local.cfg,
		Name:      "origin",
		Mode:      remotesync.SetHeadAuto,
		Peer:      upstream.localPeer(t),
		Committer: local.committer,
	})
	if err != nil || !shRes.DowngradedFollowPolicy || shRes.Target.String() != "refs/remotes/origin/main" {
		t.Fatalf("SetHead(Auto) = (%+v, %v)", shRes, err)
	}
	sbRes, err := remotesync.SetBranches(ctx, tgt, remotesync.SetBranchesOptions{
		Config:   local.cfg,
		Name:     "origin",
		Branches: []string{"main", "dev"},
	})
	if err != nil || len(sbRes.FetchSpecs) != 2 {
		t.Fatalf("SetBranches = (%+v, %v)", sbRes, err)
	}

	// 4. Show (`REQ-porcelain-remote-show`) & Prune (`REQ-porcelain-remote-prune`).
	if _, err := remotesync.Show(ctx, tgt, remotesync.ShowOptions{
		Config:  local.cfg,
		Names:   []string{"unconfigured"},
		NoQuery: true,
	}); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Show(unconfigured) = %v, want ErrPreconditionFailed", err)
	}
	if _, err := remotesync.SetBranches(ctx, tgt, remotesync.SetBranchesOptions{
		Config:   local.cfg,
		Name:     "origin",
		Branches: []string{"*"},
	}); err != nil {
		t.Fatalf("SetBranches(*): %v", err)
	}
	local.setRef(t, ctx, "refs/remotes/origin/stale", c1.ID())
	showRep, err := remotesync.Show(ctx, tgt, remotesync.ShowOptions{
		Config: local.cfg,
		Peer:   upstream.localPeer(t),
	})
	if err != nil || len(showRep) != 1 || showRep[0].Name != "origin" || !slices.Contains(showRep[0].HeadCandidates, "main") {
		t.Fatalf("Show = (%+v, %v)", showRep, err)
	}
	dryPrune, err := remotesync.Prune(ctx, tgt, remotesync.PruneOptions{
		Config: local.cfg,
		Name:   "origin",
		DryRun: true,
		Peer:   upstream.localPeer(t),
	})
	if err != nil || len(dryPrune.Pruned) != 1 || dryPrune.Pruned[0].String() != "refs/remotes/origin/stale" {
		t.Fatalf("Prune(DryRun) = (%+v, %v)", dryPrune, err)
	}
	livePrune, err := remotesync.Prune(ctx, tgt, remotesync.PruneOptions{
		Config:    local.cfg,
		Name:      "origin",
		Peer:      upstream.localPeer(t),
		Committer: local.committer,
	})
	if err != nil || len(livePrune.Pruned) != 1 {
		t.Fatalf("Prune(live) = (%+v, %v)", livePrune, err)
	}

	// 5. Rename preserving reflog history, valid unnesting (`parent/child -> parent`), and ancestor D/F preflight (`REQ-porcelain-remote-rename`, `REQ-porcelain-remote-rename-refs`, `REQ-porcelain-remote-guarantee`).
	if err := local.refs.AppendHistory(ctx, reflog.AppendRequest{
		Name:      reference.MustNewName("refs/remotes/origin/main"),
		OldID:     c1.ID(),
		NewID:     c2.ID(),
		Committer: local.committer,
		Message:   "fetch: fast-forward",
	}); err != nil {
		t.Fatalf("AppendHistory: %v", err)
	}

	// Ancestor D/F conflict (`origin -> a/b/c` when `refs/remotes/a/b` exists) MUST fail as PreconditionFailedError BEFORE mutating config!
	local.setRef(t, ctx, "refs/remotes/a/b", c1.ID())
	cfgBeforeConflict, err := os.ReadFile(filepath.Join(local.cfgDir, "config"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remotesync.Rename(ctx, tgt, remotesync.RenameOptions{
		Config:  local.cfg,
		OldName: "origin",
		NewName: "a/b/c",
	}); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Rename(ancestor D/F conflict) = %v, want ErrPreconditionFailed", err)
	}
	cfgAfterConflict, err := os.ReadFile(filepath.Join(local.cfgDir, "config"))
	if err != nil || !slices.Equal(cfgBeforeConflict, cfgAfterConflict) {
		t.Fatalf("Rename(ancestor D/F conflict) mutated config before failing:\nbefore:\n%s\nafter:\n%s", string(cfgBeforeConflict), string(cfgAfterConflict))
	}
	_ = reference.Apply(ctx, local.refs, reference.Update{Name: reference.MustNewName("refs/remotes/a/b"), Old: reference.ExpectAny(), New: reference.Delete()})

	// Nest `origin -> parent/child` then unnest `parent/child -> upstream/child` -> `upstream`!
	if _, err := remotesync.Rename(ctx, tgt, remotesync.RenameOptions{
		Config:    local.cfg,
		OldName:   "origin",
		NewName:   "upstream/child",
		Committer: local.committer,
	}); err != nil {
		t.Fatalf("Rename(origin->upstream/child): %v", err)
	}
	renRes, err := remotesync.Rename(ctx, tgt, remotesync.RenameOptions{
		Config:    local.cfg,
		OldName:   "upstream/child",
		NewName:   "upstream",
		Committer: local.committer,
	})
	if err != nil {
		t.Fatalf("Rename(upstream/child->upstream unnesting): %v", err)
	}
	if len(renRes.RenamedReferences) < 2 {
		t.Fatalf("expected renamed tracking refs, got %+v", renRes)
	}
	hist, err := local.refs.History(ctx, reference.MustNewName("refs/remotes/upstream/main"))
	if err != nil || len(hist) < 2 || hist[0].Message != "remote: renamed refs/remotes/upstream/child/main to refs/remotes/upstream/main" {
		t.Fatalf("expected preserved reflog + rename entry, got (%+v, %v)", hist, err)
	}
	symH, err := local.refs.Lookup(ctx, reference.MustNewName("refs/remotes/upstream/HEAD"))
	if err != nil || !symH.IsSymbolic() || symH.Target().String() != "refs/remotes/upstream/main" {
		t.Fatalf("expected retargeted symbolic HEAD on upstream, got (%v, %v)", symH, err)
	}

	// 6. Update (`REQ-porcelain-remote-update`) & Remove (`REQ-porcelain-remote-remove`).
	c3 := upstream.writeCommit(t, ctx, map[string]string{"a.txt": "v3\n"}, []object.Commit{c2}, "third\n")
	upstream.setRef(t, ctx, "refs/heads/main", c3.ID())

	updOpts := remotesync.DefaultUpdateOptions()
	updOpts.Config = local.cfg
	updOpts.Targets = []string{"default"}
	updOpts.PeersByRemote = map[string]transport.Peer{
		"upstream": upstream.localPeer(t),
	}
	updRes, err := remotesync.Update(ctx, tgt, updOpts)
	if err != nil {
		t.Fatalf("Update(default): %v", err)
	}
	if len(updRes.Remotes) != 1 || updRes.Remotes[0].Remote != "upstream" {
		t.Fatalf("unexpected Update result: %+v", updRes)
	}
	if upMain, lErr := local.refs.Lookup(ctx, reference.MustNewName("refs/remotes/upstream/main")); lErr != nil || upMain.TargetID() != c3.ID() {
		t.Fatalf("expected Update to advance refs/remotes/upstream/main to %s, got (%v, %v)", c3.ID(), upMain, lErr)
	}
	// Raw URL in Update.Targets MUST fail as PreconditionFailedError!
	badUpd := updOpts
	badUpd.Targets = []string{"https://example.com/raw.git"}
	if _, err := remotesync.Update(ctx, tgt, badUpd); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Update(raw URL target) = %v, want ErrPreconditionFailed", err)
	}

	// Upfront UpdateOptions validation (Prune PolicyMode, Parallelism, ParallelismHostCPUs) runs before ctx.Err()!
	cCtx, cancelUpd := context.WithCancel(ctx)
	cancelUpd()
	for _, bad := range []remotesync.UpdateOptions{
		{Prune: remotesync.PolicyMode(99)},
		{Parallelism: -1},
		{Parallelism: 2, ParallelismHostCPUs: true},
	} {
		if _, err := remotesync.Update(cCtx, tgt, bad); !errors.Is(err, remotesync.ErrInvalidOptions) {
			t.Fatalf("Update(cancelled + invalid %+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	remRes, err := remotesync.Remove(ctx, tgt, remotesync.RemoveOptions{
		Config:    local.cfg,
		Name:      "upstream",
		Committer: local.committer,
	})
	if err != nil {
		t.Fatalf("Remove(upstream): %v", err)
	}
	if len(remRes.DeletedReferences) == 0 {
		t.Fatalf("expected tracking references deleted by Remove, got %+v", remRes)
	}
	if _, lErr := local.refs.Lookup(ctx, reference.MustNewName("refs/remotes/upstream/main")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected refs/remotes/upstream/main removed, got %v", lErr)
	}
}

func TestRemoteAddPrefixCollisionProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-porcelain-remote-add")

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		fix := newMemRepoFixture(t)
		tgt := fix.repoTarget(t)

		seg1 := rapid.StringMatching(`[a-z]{2,6}`).Draw(rt, "seg1")
		seg2 := rapid.StringMatching(`[a-z]{2,6}`).Draw(rt, "seg2")
		nestedFirst := rapid.Bool().Draw(rt, "nestedFirst")

		firstName := seg1
		secondName := seg1 + "/" + seg2
		if nestedFirst {
			firstName, secondName = secondName, firstName
		}

		o1 := remotesync.DefaultAddOptions()
		o1.Config = fix.cfg
		o1.Name = firstName
		o1.URL = "https://example.com/1.git"
		if _, err := remotesync.Add(ctx, tgt, o1); err != nil {
			rt.Fatalf("Add(%q): %v", firstName, err)
		}

		o2 := remotesync.DefaultAddOptions()
		o2.Config = fix.cfg
		o2.Name = secondName
		o2.URL = "https://example.com/2.git"
		_, err := remotesync.Add(ctx, tgt, o2)
		if !errors.Is(err, remotesync.ErrPreconditionFailed) || !strings.Contains(err.Error(), "prefix") {
			rt.Fatalf("Add(%q after %q) = %v, want prefix conflict PreconditionFailedError", secondName, firstName, err)
		}
	})
}
