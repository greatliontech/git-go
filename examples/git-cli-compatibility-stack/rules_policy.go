package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"time"

	cfgrepo "github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/rules/mailmap"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/worktree"
)

type guardedWorktree struct {
	wt            *worktree.Worktree
	guardedObjs   object.Store
	guardedRefs   reference.Store
	idxValidator  index.EntryValidator
	ignoreMatcher *gitignore.Matcher
	attrRules     *attr.RuleSet
	conv          *filter.Converter
	histMode      reflog.HistoryMode
}

// assembleRulesAndGuards builds layered ignore/attribute matchers, a clean/smudge
// content converter, and opt-in admission wrappers around objects, refs, and index.
func assembleRulesAndGuards(
	ctx context.Context,
	ds *discoveredStack,
	opened *openedConfiguredRepo,
	baseWT *worktree.Worktree,
) (*guardedWorktree, error) {
	ws := baseWT.Workspace()
	hostFiles := ds.profile.HostFileReaderForRepo(ds.layout.GitDir, ds.layout.CommonDir)

	ignoreMatcher, err := cfgrepo.AssembleIgnoreMatcher(ctx, cfgrepo.IgnoreAssemblyOptions{
		Profile:      cfgrepo.ProfileGit,
		View:         ds.repoView,
		PathContext:  ds.env.PathContext(),
		Env:          ds.env,
		Workspace:    ws,
		Index:        baseWT.IndexStore(),
		Objects:      opened.repo.Objects(),
		HostFiles:    hostFiles,
		CacheSources: true,
	})
	if err != nil {
		return nil, err
	}
	attrRules, err := cfgrepo.AssembleAttrRuleSet(ctx, cfgrepo.AttrAssemblyOptions{
		Profile:      cfgrepo.ProfileGit,
		Selection:    cfgrepo.AttrSelectDefault,
		View:         ds.repoView,
		PathContext:  ds.env.PathContext(),
		Env:          ds.env,
		Workspace:    ws,
		Index:        baseWT.IndexStore(),
		Objects:      opened.repo.Objects(),
		HostFiles:    hostFiles,
		CacheSources: true,
	})
	if err != nil {
		return nil, err
	}

	conv := filter.NewConverter(filter.Options{
		Attrs:    attrRules,
		Format:   object.SHA256,
		EOL:      opened.eolCfg.EOLOptionsFor(cfgrepo.SafetyContextWrite, filter.EOLLF, false),
		Encoding: filter.DefaultUnicodeConverter(),
	})

	// Core stores enforce structural safety by default; wrap them with opt-in
	// policy decorators to match strict Git admission checks on write.
	objPolicyOpts := opened.fsckCfg.ToObjectPolicyOptions(true)
	if objPolicyOpts.Overrides == nil {
		objPolicyOpts.Overrides = make(map[check.ID]check.Severity)
	}
	objPolicyOpts.Overrides[objpolicy.CheckZeroPaddedFilemode] = check.SeverityError
	guardedObjs := objpolicy.WrapStore(opened.repo.Objects(), objPolicyOpts)

	guardedRefs := reference.WrapValidator(baseWT.References(), refpolicy.NewValidator(refpolicy.Options{
		Profile:            refpolicy.ProfileStrict,
		Objects:            guardedObjs,
		RequireHeldObjects: true,
	}))
	guardedIdx := index.WrapValidator(baseWT.IndexStore(), opened.idxValidator)

	logAllMode, _, err := cfgrepo.TranslateLogAllRefUpdates(ds.repoView, ds.layout.WorktreeRoot == "")
	if err != nil {
		return nil, err
	}
	histMode := reflog.HistoryDisabled
	if logAllMode != cfgrepo.LogAllRefUpdatesFalse {
		histMode = reflog.HistoryAlways
	}

	wtOpts := worktree.DefaultOptions()
	wtOpts.State = baseWT.StateSource()
	wtOpts.Coordination = baseWT.Coordination()
	wtOpts.Ignore = ignoreMatcher
	wtOpts.Filter = worktree.FilterFunc(func(ctx context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		return conv.Convert(ctx, req, struct{ io.Reader }{src})
	})
	wtOpts.PathValidator = opened.idxValidator
	wt, err := worktree.OpenWithOptions(guardedObjs, guardedRefs, ws, guardedIdx, wtOpts)
	if err != nil {
		return nil, err
	}

	return &guardedWorktree{
		wt:            wt,
		guardedObjs:   guardedObjs,
		guardedRefs:   guardedRefs,
		idxValidator:  opened.idxValidator,
		ignoreMatcher: ignoreMatcher,
		attrRules:     attrRules,
		conv:          conv,
		histMode:      histMode,
	}, nil
}

func evaluateRules(
	ctx context.Context,
	ignoreMatcher *gitignore.Matcher,
	attrRules *attr.RuleSet,
) (ignDrop, ignKeep, ignSwap gitignore.Result, notesAttrs attr.QueryResult, err error) {
	if ignDrop, err = ignoreMatcher.Check(ctx, "drop.gen.go", false); err != nil {
		return
	}
	if ignKeep, err = ignoreMatcher.Check(ctx, "keep.gen.go", false); err != nil {
		return
	}
	if ignSwap, err = ignoreMatcher.Check(ctx, "editor.swp", false); err != nil {
		return
	}
	notesAttrs, err = attrRules.QueryAll(ctx, "notes.txt", attr.SubjectFile)
	return
}

// inspectCleanAndSmudge reads the cleaned blob persisted in the object store
// and runs the matching smudge conversion to show $Id$ expansion on checkout.
func inspectCleanAndSmudge(
	ctx context.Context,
	objs object.Reader,
	conv *filter.Converter,
	commitID object.ID,
	path string,
) (object.Commit, []byte, []byte, error) {
	cObj, err := objs.Object(ctx, commitID)
	if err != nil {
		return nil, nil, nil, err
	}
	commit := cObj.(object.Commit)
	tree, err := commit.Tree(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	ent, err := object.LookupPath(ctx, object.BindReader(tree, objs).(object.Tree), path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("lookup %s in commit: %w", path, err)
	}
	blobObj, err := objs.Object(ctx, ent.TargetID())
	if err != nil {
		return nil, nil, nil, err
	}
	cleanedBytes, err := object.ReadAll(ctx, blobObj)
	if err != nil {
		return nil, nil, nil, err
	}

	smudgeStream, err := conv.ConvertStream(ctx, filter.Request{
		Path:         path,
		Direction:    worktree.FilterSmudge,
		Format:       object.SHA256,
		CheckoutBlob: ent.TargetID(),
	}, bytes.NewReader(cleanedBytes))
	if err != nil {
		return nil, nil, nil, err
	}
	smudgedBytes, err := io.ReadAll(smudgeStream)
	_ = smudgeStream.Close()
	if err != nil {
		return nil, nil, nil, err
	}
	return commit, cleanedBytes, smudgedBytes, nil
}

type resolvedRevs struct {
	parentViaTilde object.ID
	reflogZero     object.ID
	reflogOne      object.ID
	reflogDate     object.ID
}

// resolveRevisionsAndMailmap exercises syntax/revparse + syntax/gitdate against
// the repository reflog and canonicalizes the commit author through .mailmap.
func resolveRevisionsAndMailmap(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	ws worktree.Workspace,
	evalNow time.Time,
	commit object.Commit,
) (resolvedRevs, object.Identity, object.Identity, error) {
	revOpts := revparse.DefaultResolveOptions()
	revOpts.History = revparse.HistoryFromReferences(refs)
	revOpts.DateParser = gitdate.NewDateParser(evalNow)

	tildeRes, err := revparse.Resolve(ctx, objs, refs, object.SHA256, "HEAD~1", revOpts)
	if err != nil {
		return resolvedRevs{}, object.Identity{}, object.Identity{}, err
	}
	atZeroRes, err := revparse.Resolve(ctx, objs, refs, object.SHA256, "HEAD@{0}", revOpts)
	if err != nil {
		return resolvedRevs{}, object.Identity{}, object.Identity{}, err
	}
	atOneRes, err := revparse.Resolve(ctx, objs, refs, object.SHA256, "HEAD@{1}", revOpts)
	if err != nil {
		return resolvedRevs{}, object.Identity{}, object.Identity{}, err
	}
	atDateRes, err := revparse.Resolve(ctx, objs, refs, object.SHA256, "HEAD@{2026-05-15T10:06:00Z}", revOpts)
	if err != nil {
		return resolvedRevs{}, object.Identity{}, object.Identity{}, err
	}

	mmap, err := mailmap.Assemble(ctx, mailmap.WorktreeSource(ws, mailmap.SourceOrigin{
		Kind: mailmap.SourceWorktree,
		Name: ".mailmap",
	}))
	if err != nil {
		return resolvedRevs{}, object.Identity{}, object.Identity{}, err
	}
	rawAuthor, err := commit.Author(ctx)
	if err != nil {
		return resolvedRevs{}, object.Identity{}, object.Identity{}, err
	}
	canonicalAuthor := mmap.MapObjectIdentity(rawAuthor)

	return resolvedRevs{
		parentViaTilde: tildeRes.Object.ID,
		reflogZero:     atZeroRes.Object.ID,
		reflogOne:      atOneRes.Object.ID,
		reflogDate:     atDateRes.Object.ID,
	}, rawAuthor, canonicalAuthor, nil
}
