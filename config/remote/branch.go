package remote

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
)

// ReadBranchSettings translates `branch.autoSetupMerge`,
// `branch.autoSetupRebase`, `branch.sort`, `tag.sort`, `versionsort.suffix` /
// `versionsort.prereleaseSuffix`, and `branch.<name>.deleteMerged=false`
// opt-outs from s.
func (s *RepositoryConfigStore) ReadBranchSettings(
	ctx context.Context,
) (settings.BranchSettings, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ReadBranchSettings"); err != nil {
		return settings.BranchSettings{}, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return settings.BranchSettings{}, err
	}
	bundle, err := repo.TranslateBranchAndSortConfig(view)
	if err != nil {
		return settings.BranchSettings{}, err
	}
	return settings.BranchSettings{
		AutoMerge:           bundle.AutoSetupMerge,
		AutoRebase:          bundle.AutoSetupRebase,
		BranchSort:          bundle.BranchSort,
		TagSort:             bundle.TagSort,
		VersionSortSuffixes: bundle.VersionSortSuffixes,
		DeleteMergedOptOut:  bundle.DeleteMergedOptOut,
	}, nil
}

// LookupBranchTracking inspects `branch.<branch>.*` and resolved upstream /
// push-mapping state for branch.
func (s *RepositoryConfigStore) LookupBranchTracking(
	ctx context.Context,
	branch string,
	format object.Format,
	refs reference.Reader,
) (settings.BranchTrackingInfo, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.LookupBranchTracking"); err != nil {
		return settings.BranchTrackingInfo{}, err
	}
	if branch == "" {
		return settings.BranchTrackingInfo{}, nil
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return settings.BranchTrackingInfo{}, err
	}
	fmtUse := cmp.Or(format, object.SHA1)
	var out settings.BranchTrackingInfo
	entries, _ := view.Entries()
	for _, entry := range entries {
		if entry.Key.Section() != "branch" || !entry.Key.HasSubsection() || entry.Key.Subsection() != branch {
			continue
		}
		switch entry.Key.Name() {
		case "remote":
			v, vErr := entry.StringValue()
			if vErr != nil {
				return settings.BranchTrackingInfo{}, vErr
			}
			out.RemoteName = v
		case "merge":
			v, vErr := entry.StringValue()
			if vErr != nil {
				return settings.BranchTrackingInfo{}, vErr
			}
			if v == "" {
				out.MergeRefs = nil
			} else if mName, nErr := reference.NewName(v); nErr == nil {
				out.MergeRefs = append(out.MergeRefs, mName)
			}
		case "rebase":
			if !entry.Valueless {
				if _, vErr := entry.StringValue(); vErr != nil {
					return settings.BranchTrackingInfo{}, vErr
				}
			}
			if rm, ok := settings.ParsePullRebaseMode(entry.Value, entry.Valueless); ok {
				out.RebaseMode = rm
				out.HasRebaseMode = true
			} else {
				out.RebaseMode = 0
				out.HasRebaseMode = false
			}
		}
	}
	out.HasTracking = out.RemoteName != "" && len(out.MergeRefs) > 0

	trackCfg, err := repo.TranslateTracking(ctx, view, repo.TranslateTrackingOptions{
		References: refs,
		Format:     fmtUse,
	})
	if err != nil {
		return settings.BranchTrackingInfo{}, err
	}
	if bt, ok := trackCfg.LookupBranchTracking(branch); ok {
		out.UpstreamRef = bt.Upstream
	}
	if !out.UpstreamRef.IsZero() {
		cfgRemotes, rErr := TranslateRemotes(ctx, view, s.resolveRemoteOpts(fmtUse))
		if rErr != nil {
			return settings.BranchTrackingInfo{}, rErr
		}
		effUpRemote := out.RemoteName
		if effUpRemote == "" {
			if len(cfgRemotes) == 1 {
				effUpRemote = cfgRemotes[0].Name
			} else {
				effUpRemote = "origin"
			}
		}
		if effUpRemote != "." {
			for _, rc := range cfgRemotes {
				if rc.Name != effUpRemote {
					continue
				}
				branchRef := "refs/heads/" + branch
				pushRef := branchRef
				if len(rc.PushSpecs) > 0 {
					if dst, ok := refspec.QueryDestination(rc.PushSpecs, branchRef); ok {
						pushRef = dst
					} else {
						pushRef = ""
					}
				}
				if pushRef != "" {
					if tracking, ok := refspec.QueryDestination(rc.FetchSpecs, pushRef); ok && tracking != "" && tracking == out.UpstreamRef.String() {
						out.PushesToUpstream = true
					}
				}
				break
			}
		}
	}
	return out, nil
}

// ResolveRemoteTrackingMatches finds every configured remote whose fetch
// refspecs map a remote source reference to `targetRef` (for example
// `refs/remotes/origin/main` -> remote `"origin"`, source `"refs/heads/main"`).
func (s *RepositoryConfigStore) ResolveRemoteTrackingMatches(
	ctx context.Context,
	targetRef reference.Name,
	format object.Format,
) ([]settings.RemoteTrackingMatch, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.ResolveRemoteTrackingMatches"); err != nil {
		return nil, err
	}
	if targetRef.IsZero() {
		return nil, nil
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return nil, err
	}
	cfgRemotes, err := TranslateRemotes(ctx, view, s.resolveRemoteOpts(format))
	if err != nil {
		return nil, err
	}
	var matches []settings.RemoteTrackingMatch
	for _, rc := range cfgRemotes {
		if src, ok := refspec.QuerySource(rc.FetchSpecs, targetRef.String()); ok {
			if srcName, nErr := reference.NewName(src); nErr == nil {
				matches = append(matches, settings.RemoteTrackingMatch{
					RemoteName: rc.Name,
					SourceRef:  srcName,
				})
			}
		}
	}
	return matches, nil
}

// GuessCheckoutRemoteBranches evaluates `checkout.guess` (default true),
// `checkout.defaultRemote`, `submodule.recurse`, and every configured remote
// whose fetch refspecs map `refs/heads/<shortBranch>` to a local
// remote-tracking reference.
func (s *RepositoryConfigStore) GuessCheckoutRemoteBranches(
	ctx context.Context,
	shortBranch string,
	format object.Format,
) (settings.CheckoutRemoteGuess, error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.GuessCheckoutRemoteBranches"); err != nil {
		return settings.CheckoutRemoteGuess{}, err
	}
	view, _, err := s.loadMergedView(ctx)
	if err != nil {
		return settings.CheckoutRemoteGuess{}, err
	}
	swCfg, err := repo.TranslateSwitchConfig(view)
	if err != nil {
		return settings.CheckoutRemoteGuess{}, err
	}
	out := settings.CheckoutRemoteGuess{
		Guess:             swCfg.Guess,
		DefaultRemote:     swCfg.DefaultRemote,
		RecurseSubmodules: swCfg.RecurseSubmodules,
	}
	if shortBranch == "" {
		return out, nil
	}
	cfgRemotes, err := TranslateRemotes(ctx, view, s.resolveRemoteOpts(format))
	if err != nil {
		return settings.CheckoutRemoteGuess{}, err
	}
	srcRef := "refs/heads/" + shortBranch
	for _, rc := range cfgRemotes {
		if dst, ok := refspec.QueryDestination(rc.FetchSpecs, srcRef); ok && dst != "" {
			if dstName, nErr := reference.NewName(dst); nErr == nil {
				out.Candidates = append(out.Candidates, settings.CheckoutRemoteCandidate{
					RemoteName:  rc.Name,
					TrackingRef: dstName,
				})
			}
		}
	}
	return out, nil
}

// SetBranchTracking writes `branch.<Branch>.remote`, replaces
// `branch.<Branch>.merge` with `req.MergeRefs`, and optionally sets
// `branch.<Branch>.rebase = true` in the repository's local configuration file.
func (s *RepositoryConfigStore) SetBranchTracking(
	ctx context.Context,
	req settings.SetBranchTrackingRequest,
) error {
	if err := s.checkReady(ctx, "RepositoryConfigStore.SetBranchTracking"); err != nil {
		return err
	}
	remKey, err := config.NewKey("branch", req.Branch, "remote")
	if err != nil {
		return err
	}
	mergeKey, err := config.NewKey("branch", req.Branch, "merge")
	if err != nil {
		return err
	}
	ops := []config.EditOp{
		{Kind: config.EditReplaceAll, Key: remKey, Value: req.RemoteName, Selector: config.SelectAllValues()},
	}
	if len(req.MergeRefs) == 0 {
		localSrc, ok, lErr := s.loadDirectLocalSource(ctx)
		if lErr != nil {
			return lErr
		}
		if ok && slices.ContainsFunc(localSrc.Entries, func(e config.Entry) bool { return e.Key == mergeKey }) {
			ops = append(ops, config.EditOp{Kind: config.EditUnsetAll, Key: mergeKey, Selector: config.SelectAllValues()})
		}
	} else {
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: mergeKey, Value: req.MergeRefs[0].String(), Selector: config.SelectAllValues()})
		for _, m := range req.MergeRefs[1:] {
			ops = append(ops, config.EditOp{Kind: config.EditAdd, Key: mergeKey, Value: m.String()})
		}
	}
	if req.SetRebase {
		rebKey, rErr := config.NewKey("branch", req.Branch, "rebase")
		if rErr != nil {
			return rErr
		}
		ops = append(ops, config.EditOp{Kind: config.EditReplaceAll, Key: rebKey, Value: "true", Selector: config.SelectAllValues()})
	}
	return s.editLocalConfig(ctx, req.WaitBound, ops...)
}

// UnsetBranchUpstream removes `branch.<branch>.remote` and
// `branch.<branch>.merge` from local configuration when either is present,
// returning `existed == false` without writing when neither key exists in the
// local configuration source.
func (s *RepositoryConfigStore) UnsetBranchUpstream(
	ctx context.Context,
	branch string,
	waitBound time.Duration,
) (existed bool, err error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.UnsetBranchUpstream"); err != nil {
		return false, err
	}
	remKey, err := config.NewKey("branch", branch, "remote")
	if err != nil {
		return false, err
	}
	mergeKey, err := config.NewKey("branch", branch, "merge")
	if err != nil {
		return false, err
	}
	localSrc, ok, err := s.loadDirectLocalSource(ctx)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	hasRem := false
	hasMerge := false
	for _, ent := range localSrc.Entries {
		if ent.Key == remKey {
			hasRem = true
		} else if ent.Key == mergeKey {
			hasMerge = true
		}
	}
	if !hasRem && !hasMerge {
		return false, nil
	}
	var ops []config.EditOp
	if hasRem {
		ops = append(ops, config.EditOp{Kind: config.EditUnsetAll, Key: remKey, Selector: config.SelectAllValues()})
	}
	if hasMerge {
		ops = append(ops, config.EditOp{Kind: config.EditUnsetAll, Key: mergeKey, Selector: config.SelectAllValues()})
	}
	if err := s.editLocalConfig(ctx, waitBound, ops...); err != nil {
		return false, err
	}
	return true, nil
}

// RemoveBranchSection removes `[branch "<branch>"]` when present in local
// configuration, returning `(false, nil)` when the section is absent.
func (s *RepositoryConfigStore) RemoveBranchSection(
	ctx context.Context,
	branch string,
	waitBound time.Duration,
) (removed bool, err error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.RemoveBranchSection"); err != nil {
		return false, err
	}
	secKey, err := config.NewSection("branch", branch)
	if err != nil {
		return false, err
	}
	localSrc, ok, err := s.loadDirectLocalSource(ctx)
	if err != nil {
		return false, err
	}
	if !ok || !sectionExistsInSource(localSrc, secKey) {
		return false, nil
	}
	if err := s.editLocalConfig(ctx, waitBound, config.EditOp{
		Kind:       config.EditRemoveSection,
		OldSection: secKey,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// RenameBranchSection renames `[branch "<oldBranch>"]` to `[branch
// "<newBranch>"]` (first removing any existing `[branch "<newBranch>"]` section
// when overwriting) if `[branch "<oldBranch>"]` exists in local configuration.
func (s *RepositoryConfigStore) RenameBranchSection(
	ctx context.Context,
	oldBranch, newBranch string,
	waitBound time.Duration,
) (renamed bool, err error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.RenameBranchSection"); err != nil {
		return false, err
	}
	oldSec, err := config.NewSection("branch", oldBranch)
	if err != nil {
		return false, err
	}
	newSec, err := config.NewSection("branch", newBranch)
	if err != nil {
		return false, err
	}
	if oldSec == newSec {
		return false, nil
	}
	localSrc, ok, err := s.loadDirectLocalSource(ctx)
	if err != nil || !ok {
		return false, err
	}
	hasOld := sectionExistsInSource(localSrc, oldSec)
	hasNew := sectionExistsInSource(localSrc, newSec)
	if !hasOld {
		return false, nil
	}
	var ops []config.EditOp
	if hasNew {
		ops = append(ops, config.EditOp{Kind: config.EditRemoveSection, OldSection: newSec})
	}
	ops = append(ops, config.EditOp{Kind: config.EditRenameSection, OldSection: oldSec, NewSection: newSec})
	if err := s.editLocalConfig(ctx, waitBound, ops...); err != nil {
		return false, err
	}
	return true, nil
}

// CopyBranchSection copies `[branch "<srcBranch>"]` to `[branch "<dstBranch>"]`
// (replacing any existing `[branch "<dstBranch>"]` section when overwriting) if
// `[branch "<srcBranch>"]` exists in local configuration.
func (s *RepositoryConfigStore) CopyBranchSection(
	ctx context.Context,
	srcBranch, dstBranch string,
	waitBound time.Duration,
) (copied bool, err error) {
	if err := s.checkReady(ctx, "RepositoryConfigStore.CopyBranchSection"); err != nil {
		return false, err
	}
	srcSec, err := config.NewSection("branch", srcBranch)
	if err != nil {
		return false, err
	}
	dstSec, err := config.NewSection("branch", dstBranch)
	if err != nil {
		return false, err
	}
	if srcSec == dstSec {
		return false, nil
	}
	localSrc, ok, err := s.loadDirectLocalSource(ctx)
	if err != nil || !ok {
		return false, err
	}
	hasSrc := sectionExistsInSource(localSrc, srcSec)
	hasDst := sectionExistsInSource(localSrc, dstSec)
	if !hasSrc {
		return false, nil
	}
	var ops []config.EditOp
	if hasDst {
		ops = append(ops, config.EditOp{Kind: config.EditRemoveSection, OldSection: dstSec})
	}
	ops = append(ops, config.EditOp{Kind: config.EditCopySection, OldSection: srcSec, NewSection: dstSec})
	if err := s.editLocalConfig(ctx, waitBound, ops...); err != nil {
		return false, err
	}
	return true, nil
}

func sectionExistsInSource(src config.Source, sec config.SectionKey) bool {
	return slices.ContainsFunc(src.Entries, func(e config.Entry) bool {
		return e.Key.SectionKey() == sec
	})
}
