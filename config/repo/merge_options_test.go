package repo_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateContentAndTreeConfigAndStrategyOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-config",
		"REQ-merge-content-command-missing",
		"REQ-merge-content-algorithm-config",
		"REQ-merge-content-marker-attribute",
		"REQ-merge-content-own-function",
		"REQ-merge-tree-abbrev-config",
		"REQ-merge-tree-config-renames",
		"REQ-merge-tree-config-directory",
		"REQ-merge-tree-config-content",
		"REQ-merge-tree-strategy-options",
	)

	ctx := context.Background()

	// 1. Content config & algorithm context rules (basic-tree=Histogram, ui-merge=diff.algorithm, merge-file=Myers).
	view := mustParseLocalConfigView(t, `
[merge]
	default = customdrv
	conflictStyle = zdiff3
	renames = copies
	renameLimit = 1234
	directoryRenames = true
	renormalize = true
[diff]
	algorithm = patience
	renames = false
	renameLimit = 500
[core]
	abbrev = 9
[merge "customdrv"]
	name = Custom Driver
	driver = true %O %A %B
	recursive = binary
[merge "broken"]
	name = Missing Command Driver
[branch "main"]
	mergeOptions = -Xours -Xfind-renames=60% --strategy-option='subtree=sub dir' -Xignore-space-change
`)
	contentBundle, err := repo.TranslateMergeContentConfig(view)
	if err != nil {
		t.Fatalf("TranslateContentConfig: %v", err)
	}
	if contentBundle.DefaultDriver != "customdrv" || contentBundle.ConflictStyle != mergetext.StyleZDiff3 {
		t.Fatalf("unexpected ContentConfigBundle: %+v", contentBundle)
	}

	basicOpts, err := repo.BuildMergeContentOptions(repo.BuildMergeContentOptionsRequest{
		Bundle:  contentBundle,
		Context: repo.AlgorithmContextBasicTree,
		Profile: mergetext.ProfileTree,
	})
	if err != nil || lines.AlgorithmName(basicOpts.Algorithm) != "histogram" {
		t.Fatalf("BasicTree algorithm = (%v, %v), want histogram", lines.AlgorithmName(basicOpts.Algorithm), err)
	}
	uiOpts, err := repo.BuildMergeContentOptions(repo.BuildMergeContentOptionsRequest{
		Bundle:  contentBundle,
		Context: repo.AlgorithmContextUIMerge,
		Profile: mergetext.ProfileTree,
	})
	if err != nil || lines.AlgorithmName(uiOpts.Algorithm) != "patience" {
		t.Fatalf("UIMerge algorithm = (%v, %v), want patience", lines.AlgorithmName(uiOpts.Algorithm), err)
	}
	fileOpts, err := repo.BuildMergeContentOptions(repo.BuildMergeContentOptionsRequest{
		Bundle:  contentBundle,
		Context: repo.AlgorithmContextMergeFile,
		Profile: mergetext.ProfileStandalone,
	})
	if err != nil || lines.AlgorithmName(fileOpts.Algorithm) != "myers" {
		t.Fatalf("MergeFile algorithm = (%v, %v), want myers", lines.AlgorithmName(fileOpts.Algorithm), err)
	}
	overrideOpts, err := repo.BuildMergeContentOptions(repo.BuildMergeContentOptionsRequest{
		Bundle:            contentBundle,
		Context:           repo.AlgorithmContextMergeFile,
		Profile:           mergetext.ProfileStandalone,
		ExplicitAlgorithm: lines.Minimal(),
	})
	if err != nil || lines.AlgorithmName(overrideOpts.Algorithm) != "minimal" {
		t.Fatalf("ExplicitAlgorithm override = (%v, %v), want minimal", lines.AlgorithmName(overrideOpts.Algorithm), err)
	}

	// Selecting configured driver lacking `.driver` fails as ErrInvalidMergeOptions before permission check.
	brokenAttrOpts := uiOpts
	brokenAttrOpts.Attributes = mergetext.StaticAttributes(mergetext.PathAttributes{
		Merge: mergetext.ValueMergeAttr("broken"),
	})
	if _, err := mergetext.Merge(ctx, brokenAttrOpts, mergetext.Request{
		Base:   []byte("a\n"),
		Ours:   []byte("b\n"),
		Theirs: []byte("c\n"),
		Path:   "f.txt",
	}); !errors.Is(err, mergetext.ErrInvalidMergeOptions) {
		t.Fatalf("expected ErrInvalidMergeOptions for driver lacking .driver, got %v", err)
	}

	// Caller-supplied in-process driver runs without program permission.
	ownCalled := false
	ownOpts, err := repo.BuildMergeContentOptions(repo.BuildMergeContentOptionsRequest{
		Bundle:  contentBundle,
		Context: repo.AlgorithmContextBasicTree,
		Profile: mergetext.ProfileStandalone,
		CallerDrivers: []mergetext.NamedDriver{{
			Name: "customdrv",
			Driver: mergetext.DriverFunc(func(_ context.Context, _ mergetext.DriverRequest) (mergetext.DriverResult, error) {
				ownCalled = true
				return mergetext.DriverResult{Content: []byte("resolved\n"), Clean: true}, nil
			}),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ownRes, err := mergetext.Merge(ctx, ownOpts, mergetext.Request{
		Base: []byte("base\n"), Ours: []byte("ours\n"), Theirs: []byte("theirs\n"), Path: "x.txt",
	})
	if err != nil || !ownCalled || string(ownRes.Content) != "resolved\n" {
		t.Fatalf("caller driver result = (%+v, %v), called=%v", ownRes, err, ownCalled)
	}

	// Attribute resolver maps merge and conflict-marker-size (including invalid notice).
	assertPanics(t, "NewAttributeResolver(nil)", func() {
		_ = repo.NewMergeAttributeResolver(nil)
	})
	attrResolver := repo.NewMergeAttributeResolver(attr.ReaderFunc(func(_ context.Context, p string, names []string) ([]attr.State, error) {
		if p == "bad-marker.txt" {
			return []attr.State{attr.SetState(), attr.ValueState("12abc")}, nil
		}
		return []attr.State{attr.ValueState("union"), attr.ValueState(" 11")}, nil
	}))
	pa1, err := attrResolver.ResolveMergeAttributes(ctx, "ok.txt")
	if err != nil || pa1.Merge.Value() != "union" || pa1.MarkerSize != 11 || pa1.HasMarkerSizeNotice {
		t.Fatalf("ResolveMergeAttributes(ok.txt) = (%+v, %v)", pa1, err)
	}
	pa2, err := attrResolver.ResolveMergeAttributes(ctx, "bad-marker.txt")
	if err != nil || pa2.MarkerSize != 7 || !pa2.HasMarkerSizeNotice || pa2.MarkerSizeNotice.Value != "12abc" {
		t.Fatalf("ResolveMergeAttributes(bad-marker.txt) = (%+v, %v)", pa2, err)
	}

	// 2. Tree config precedence (`merge.*` overrides `diff.*`, unknown directoryRenames keeps conflict).
	treeBundle, err := repo.TranslateMergeTreeConfig(view, nil, 0, object.SHA1)
	if err != nil {
		t.Fatalf("TranslateTreeConfig: %v", err)
	}
	if !treeBundle.DetectRenames || treeBundle.RenameLimit != 1234 ||
		treeBundle.DirectoryRenames != merge.DirectoryRenamesTrue ||
		!treeBundle.Renormalize || treeBundle.BaseAbbrevLen != 9 {
		t.Fatalf("unexpected TreeConfigBundle: %+v", treeBundle)
	}
	unknownDirView := mustParseLocalConfigView(t, "[merge]\n\tdirectoryRenames = future-mode\n")
	unknownDirBundle, err := repo.TranslateMergeTreeConfig(unknownDirView, nil, 0, object.SHA1)
	if err != nil || unknownDirBundle.DirectoryRenames != merge.DirectoryRenamesConflict {
		t.Fatalf("unknown directoryRenames = (%+v, %v), want conflict", unknownDirBundle, err)
	}

	// Collision-disambiguated per-commit base abbreviations via BuildCommitMergeOptionsForCommits (`REQ-merge-tree-abbrev-config`).
	collideID1, err := object.ParseID(object.SHA1, "abcdef0111111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	collideID2, err := object.ParseID(object.SHA1, "abcdef0122222222222222222222222222222222")
	if err != nil {
		t.Fatal(err)
	}
	collideResolver := prefixResolverFunc(func(_ context.Context, prefix string) (object.ID, error) {
		m1 := strings.HasPrefix(collideID1.String(), prefix)
		m2 := strings.HasPrefix(collideID2.String(), prefix)
		if m1 && m2 {
			return object.ID{}, object.ErrAmbiguousPrefix
		}
		if m1 {
			return collideID1, nil
		}
		if m2 {
			return collideID2, nil
		}
		return object.ID{}, object.ErrNotFound
	})
	abbrevView := mustParseLocalConfigView(t, "[core]\n\tabbrev = 7\n")
	abbrevBundle, err := repo.TranslateMergeTreeConfig(abbrevView, collideResolver, 2, object.SHA1)
	if err != nil {
		t.Fatalf("TranslateTreeConfig(abbrev=7): %v", err)
	}
	cmOpts, err := repo.BuildCommitMergeOptionsForCommits(ctx, abbrevBundle, repo.BuildMergeContentOptionsRequest{}, collideID1, collideID2)
	if err != nil {
		t.Fatalf("BuildCommitMergeOptionsForCommits: %v", err)
	}
	if cmOpts.BaseAbbrevByID[collideID1] != 9 || cmOpts.BaseAbbrevByID[collideID2] != 9 {
		t.Fatalf("BaseAbbrevByID = %+v, want collision-disambiguated width 9", cmOpts.BaseAbbrevByID)
	}

	// 3. Branch mergeOptions splitting and ApplyStrategyOptions.
	xopts, orig, err := repo.TranslateBranchMergeOptions(view, "main")
	if err != nil || orig == nil {
		t.Fatalf("TranslateBranchMergeOptions = (%v, %v, %v)", xopts, orig, err)
	}
	wantX := []string{"ours", "find-renames=60%", "subtree=sub dir", "ignore-space-change"}
	if !slices.Equal(xopts, wantX) {
		t.Fatalf("xopts = %v, want %v", xopts, wantX)
	}
	applied, err := repo.ApplyStrategyOptions(merge.DefaultTreeOptions(), merge.StrategyNameOrt, xopts)
	if err != nil {
		t.Fatalf("ApplyStrategyOptions: %v", err)
	}
	if applied.Content.Favor != mergetext.FavorOurs ||
		applied.SimilarityMinimum != 36000 ||
		applied.SubtreePrefix != "sub dir" ||
		lines.IsExactIdentity(applied.Content.Identity) {
		t.Fatalf("unexpected applied TreeOptions: %+v", applied)
	}
	if _, err := repo.ApplyStrategyOptions(merge.DefaultTreeOptions(), merge.StrategyNameResolve, []string{"ours"}); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("expected resolve to refuse strategy options, got %v", err)
	}

	// Direct ParseStrategyOverrides assertions: explicit overrides matching DefaultTreeOptions()
	// ("no-renormalize", "find-renames", "histogram") MUST record non-zero typed modes (!IsZero())!
	if emptyOv, err := repo.ParseStrategyOverrides(merge.StrategyNameOrt, nil); err != nil || !emptyOv.IsZero() {
		t.Fatalf("ParseStrategyOverrides(nil) = (%+v, %v), want zero overrides", emptyOv, err)
	}
	explicitDefaultMatching, err := repo.ParseStrategyOverrides(merge.StrategyNameOrt, []string{
		"--no-renormalize",
		"find-renames",
		"histogram",
	})
	if err != nil ||
		explicitDefaultMatching.IsZero() ||
		explicitDefaultMatching.Renormalize != merge.RenormalizeOverrideDisable ||
		explicitDefaultMatching.Renames != merge.RenameOverrideDefault ||
		lines.AlgorithmName(explicitDefaultMatching.Algorithm) != "histogram" {
		t.Fatalf("ParseStrategyOverrides(explicit defaults) = (%+v, %v)", explicitDefaultMatching, err)
	}
	noRenamesOv, err := repo.ParseStrategyOverrides(merge.StrategyNameOrt, []string{"rename-threshold=75%", "no-renames", "subtree"})
	if err != nil ||
		noRenamesOv.Renames != merge.RenameOverrideDisable ||
		noRenamesOv.RenameScore != 0 ||
		noRenamesOv.Subtree != merge.SubtreeOverrideAuto {
		t.Fatalf("ParseStrategyOverrides(no-renames + subtree) = (%+v, %v)", noRenamesOv, err)
	}
	if _, err := repo.ParseStrategyOverrides(merge.StrategyNameResolve, []string{"no-renormalize"}); !errors.Is(err, merge.ErrInvalidMergeOptions) {
		t.Fatalf("ParseStrategyOverrides(resolve, no-renormalize) = %v, want ErrInvalidMergeOptions", err)
	}
}

func TestTranslateCommitAndSequenceConfigAndIdentityAdapter(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-commit-config",
		"REQ-merge-commit-comment",
		"REQ-merge-commit-like-identity",
		"REQ-merge-sequence-config",
		"REQ-merge-sequence-fork-default",
	)

	ctx := context.Background()

	// 1. Commit config, commentString/commentChar stream order, and auto selection.
	commitView := mustParseLocalConfigView(t, `
[i18n]
	commitEncoding = ISO-8859-1
[commit]
	cleanup = strip
	gpgSign = true
[user]
	signingKey = ABCDEF12
[gpg]
	format = ssh
[core]
	commentString = "//"
	commentChar = auto
`)
	cb, err := repo.TranslateCommitConfig(commitView)
	if err != nil {
		t.Fatalf("TranslateCommitConfig: %v", err)
	}
	if cb.Encoding != "ISO-8859-1" || cb.CleanupMode != merge.CleanupStrip ||
		!cb.GPGSign || cb.SigningKey != "ABCDEF12" || cb.GPGFormat != "ssh" || !cb.CommentAuto {
		t.Fatalf("unexpected CommitConfigBundle: %+v", cb)
	}
	chosen, err := repo.ResolveCommentPrefix(cb, "", []byte("# heading\n; second\nbody\n"))
	if err != nil || chosen != "@" {
		t.Fatalf("ResolveCommentPrefix(auto) = (%q, %v), want \"@\"", chosen, err)
	}
	if explicit, err := repo.ResolveCommentPrefix(cb, ";;", []byte("# heading\n")); err != nil || explicit != ";;" {
		t.Fatalf("ResolveCommentPrefix(explicit) = (%q, %v), want \";;\"", explicit, err)
	}
	exhaustedMsg := []byte("#\n;\n@\n!\n$\n%\n^\n&\n|\n:\n")
	if _, err := repo.ResolveCommentPrefix(cb, "", exhaustedMsg); !errors.Is(err, merge.ErrInvalidCommitOptions) {
		t.Fatalf("expected ErrInvalidCommitOptions when all auto candidates used, got %v", err)
	}
	// Trailing `# Conflicts:` footer block MUST be ignored when selecting `auto` comment char (`REQ-merge-commit-comment`).
	conflictMergeMsg := []byte("Merge branch 'side'\n\n# Conflicts:\n#\tf.txt\n")
	autoForMergeMsg, err := repo.ResolveCommentPrefix(cb, "", conflictMergeMsg)
	if err != nil || autoForMergeMsg != "#" {
		t.Fatalf("ResolveCommentPrefix(auto with trailing # Conflicts:) = (%q, %v), want \"#\"", autoForMergeMsg, err)
	}
	// Invalid empty or newline-containing commentString MUST satisfy BOTH ErrInvalidMergeConfig and merge.ErrInvalidCommitOptions!
	badCommentView := mustParseLocalConfigView(t, "[core]\n\tcommentString = \"\"\n")
	_, badCommentErr := repo.TranslateCommitConfig(badCommentView)
	if !errors.Is(badCommentErr, repo.ErrInvalidMergeConfig) || !errors.Is(badCommentErr, merge.ErrInvalidCommitOptions) {
		t.Fatalf("TranslateCommitConfig(empty commentString) = %v, want ErrInvalidMergeConfig + ErrInvalidCommitOptions", badCommentErr)
	}

	// 2. Identity resolver bridge (GIT_AUTHOR_* -> config -> NoIdentityError).
	assertPanics(t, "AdaptIdentityResolver(nil, ...)", func() {
		_ = repo.AdaptMergeIdentityResolver(nil, nil)
	})
	idCfgView := mustParseLocalConfigView(t, "[user]\n\tname = Config User\n\temail = cfg@example.com\n")
	envSnap := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_AUTHOR_NAME":  "Env Author",
			"GIT_AUTHOR_EMAIL": "env@example.com",
		},
	})
	adapted := repo.AdaptMergeIdentityResolver(repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
		Environment: envSnap,
		ConfigView:  idCfgView,
	}), object.ClockFunc(func() time.Time {
		return time.Unix(1700000500, 0).In(time.FixedZone("EET", 2*3600))
	}))
	authorAct, err := adapted.ResolveIdentity(ctx, merge.IdentityAuthor)
	if err != nil || authorAct.Name != "Env Author" || authorAct.Email != "env@example.com" {
		t.Fatalf("ResolveIdentity(IdentityAuthor) = (%+v, %v)", authorAct, err)
	}
	committerAct, err := adapted.ResolveIdentity(ctx, merge.IdentityCommitter)
	if err != nil || committerAct.Name != "Config User" || committerAct.Email != "cfg@example.com" {
		t.Fatalf("ResolveIdentity(IdentityCommitter) = (%+v, %v)", committerAct, err)
	}

	emptyAdapted := repo.AdaptMergeIdentityResolver(repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
		ConfigView: mustParseLocalConfigView(t, "[user]\n\tuseConfigOnly = true\n"),
	}), nil)
	if _, err := emptyAdapted.ResolveIdentity(ctx, merge.IdentityAuthor); !errors.Is(err, merge.ErrNoIdentity) {
		t.Fatalf("expected merge.ErrNoIdentity, got %v", err)
	}

	// 3. Sequence config (`rebase.*`, `pull.twohead`, and `EffectiveForkPoint`).
	seqView := mustParseLocalConfigView(t, `
[rebase]
	abbreviateCommands = true
	maxLabelLength = 80
	autoSquash = true
	rebaseMerges = rebase-cousins
	updateRefs = true
	missingCommitsCheck = error
	rescheduleFailedExec = true
	forkPoint = true
[pull]
	twohead = resolve ort
	twohead = subtree
`)
	sb, err := repo.TranslateSequenceConfig(seqView)
	if err != nil {
		t.Fatalf("TranslateSequenceConfig: %v", err)
	}
	if !sb.AbbreviateCommands || sb.MaxLabelLength != 80 || !sb.Autosquash ||
		!sb.RebaseMerges || !sb.RebaseCousins || !sb.UpdateRefs ||
		sb.MissingCommitsCheck != merge.MissingError || !sb.RescheduleFailedExec ||
		!sb.ForkPointAuto || sb.TwoHeadStrategy != "resolve" {
		t.Fatalf("unexpected SequenceConfigBundle: %+v", sb)
	}
	if !sb.EffectiveForkPoint(true, false, false, opt.ToggleUnset) {
		t.Fatal("expected EffectiveForkPoint=true for tracking upstream")
	}
	if sb.EffectiveForkPoint(false, false, false, opt.ToggleUnset) {
		t.Fatal("expected EffectiveForkPoint=false for explicit upstream")
	}
	if sb.EffectiveForkPoint(true, true, false, opt.ToggleUnset) || sb.EffectiveForkPoint(true, false, true, opt.ToggleUnset) {
		t.Fatal("expected EffectiveForkPoint=false under --root or --keep-base")
	}
	if !sb.EffectiveForkPoint(false, false, false, opt.ToggleTrue) {
		t.Fatal("expected explicit --fork-point override to win")
	}
}

func TestRapidSplitBranchMergeOptionsRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-merge-tree-strategy-options")

	rapid.Check(t, func(rt *rapid.T) {
		words := rapid.SliceOfN(rapid.StringMatching(`[A-Za-z0-9_=./ -]{1,12}`), 0, 6).Draw(rt, "words")
		var raw string
		for i, w := range words {
			if i > 0 {
				raw += "  "
			}
			raw += `"` + w + `"`
		}
		got, err := repo.SplitBranchMergeOptions(raw)
		if err != nil {
			rt.Fatalf("SplitBranchMergeOptions(%q): %v", raw, err)
		}
		if !slices.Equal(got, words) {
			rt.Fatalf("got %q, want %q", got, words)
		}
	})
}

type prefixResolverFunc func(ctx context.Context, prefix string) (object.ID, error)

func (f prefixResolverFunc) ResolvePrefix(ctx context.Context, prefix string) (object.ID, error) {
	return f(ctx, prefix)
}
