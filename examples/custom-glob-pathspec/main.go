// Command custom-glob-pathspec demonstrates adapting an external glob engine
// to pattern.Matcher, pattern.SubtreeMatcher, and pattern.GlobCompiler to
// drive subtree-pruned diff.Trees walks, syntax/pathspec filtering, and
// syntax/refspec mapping.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync/atomic"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/rules/attr"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/glob"
)

// Verify at compile time that *glob.Pattern satisfies both pattern.Matcher and pattern.SubtreeMatcher.
var (
	_ pattern.Matcher        = (*glob.Pattern)(nil)
	_ pattern.SubtreeMatcher = (*glob.Pattern)(nil)
)

// globAdapter implements pattern.GlobCompiler backed by github.com/greatliontech/glob.
type globAdapter struct{}

func (globAdapter) CompileGlob(raw string, opts pattern.GlobOptions) (pattern.Matcher, error) {
	src := raw
	if opts.CaseFold {
		src = asciiLower(raw)
	}
	if !opts.Pathname {
		// Non-pathname mode allows '*' and '?' to cross '/' boundaries by using NUL as separator.
		p, err := glob.Compile(src, glob.WithSeparator(0))
		if err != nil {
			return nil, err
		}
		if opts.CaseFold {
			return pattern.Func(func(input string) bool { return p.Match(asciiLower(input)) }), nil
		}
		return pattern.Func(p.Match), nil
	}

	p, err := glob.Compile(src)
	if err != nil {
		return nil, err
	}
	if !opts.CaseFold {
		// Return *glob.Pattern directly so callers discover pattern.SubtreeMatcher.
		return p, nil
	}
	return caseFoldSubtreeMatcher{p: p}, nil
}

type caseFoldSubtreeMatcher struct {
	p *glob.Pattern
}

func (m caseFoldSubtreeMatcher) Match(input string) bool {
	return m.p.Match(asciiLower(input))
}

func (m caseFoldSubtreeMatcher) CanMatchInSubtree(childPrefix string) bool {
	return m.p.CanMatchInSubtree(asciiLower(childPrefix))
}

func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			buf := []byte(s)
			for j := i; j < len(buf); j++ {
				if buf[j] >= 'A' && buf[j] <= 'Z' {
					buf[j] += 'a' - 'A'
				}
			}
			return string(buf)
		}
	}
	return s
}

// countingTreeReader wraps an object.Reader and counts subtree object loads during diff.Trees.
type countingTreeReader struct {
	object.ReaderDecorator
	treeReads atomic.Int64
}

func (r *countingTreeReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	if obj.Kind() == object.KindTree {
		r.treeReads.Add(1)
	}
	return object.BindReader(obj, r), nil
}

type globShowcaseOutcome struct {
	PrunedDiffPaths    []string
	PrunedTreeReads    int64
	UnprunedTreeReads  int64
	PathspecDiffPaths  []string
	CaseFoldMatched    bool
	MappedTrackingRefs []string
	ReverseMappedRef   string
}

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	_, err := runGlobShowcase(ctx, out)
	return err
}

func runGlobShowcase(ctx context.Context, out io.Writer) (globShowcaseOutcome, error) {
	objs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		return globShowcaseOutcome{}, err
	}

	buildTree := func(files map[string]string) (object.ID, error) {
		var edits []object.TreeEdit
		for path, content := range files {
			blob, bErr := object.NewBlob(ctx, object.SHA256, object.NewStringContent(content))
			if bErr != nil {
				return object.ID{}, bErr
			}
			edit, eErr := object.NewTreeEdit(path, object.ModeRegular, blob)
			if eErr != nil {
				return object.ID{}, eErr
			}
			edits = append(edits, edit)
		}
		root, mErr := object.ModifyTree(ctx, object.SHA256, nil, edits...)
		if mErr != nil {
			return object.ID{}, mErr
		}
		if pErr := objs.Persist(ctx, root); pErr != nil {
			return object.ID{}, pErr
		}
		return root.ID(), nil
	}

	oldRootID, err := buildTree(map[string]string{
		"docs/guide.md":                    "# v1\n",
		"services/auth/handler.go":         "package auth // v1\n",
		"services/auth/handler_test.go":    "package auth // test v1\n",
		"services/billing/api.proto":       "syntax = \"proto3\"; // v1\n",
		"services/billing/api.pb.go":       "package billing // generated v1\n",
		"vendor/third_party/lib/helper.go": "package lib // v1\n",
	})
	if err != nil {
		return globShowcaseOutcome{}, err
	}
	newRootID, err := buildTree(map[string]string{
		"docs/guide.md":                    "# v2\n",
		"services/auth/handler.go":         "package auth // v2\n",
		"services/auth/handler_test.go":    "package auth // test v2\n",
		"services/billing/api.proto":       "syntax = \"proto3\"; // v2\n",
		"services/billing/api.pb.go":       "package billing // generated v2\n",
		"vendor/third_party/lib/helper.go": "package lib // v2\n",
	})
	if err != nil {
		return globShowcaseOutcome{}, err
	}

	loadPair := func(r object.Reader) (object.Tree, object.Tree, error) {
		oObj, err := r.Object(ctx, oldRootID)
		if err != nil {
			return nil, nil, err
		}
		nObj, err := r.Object(ctx, newRootID)
		if err != nil {
			return nil, nil, err
		}
		return oObj.(object.Tree), nObj.(object.Tree), nil
	}

	// 1. Subtree-pruned diff.Trees walk directly with *glob.Pattern (brace alternation + **).
	braceGlob, err := glob.Compile("services/**/*.{go,proto}")
	if err != nil {
		return globShowcaseOutcome{}, err
	}

	unprunedReader := &countingTreeReader{ReaderDecorator: object.ReaderDecorator{Base: objs}}
	uOld, uNew, err := loadPair(unprunedReader)
	if err != nil {
		return globShowcaseOutcome{}, err
	}
	unprunedReader.treeReads.Store(0)
	if _, err := diff.Trees(ctx, uOld, uNew, diff.DefaultTreeWalkOptions()); err != nil {
		return globShowcaseOutcome{}, err
	}
	unprunedReads := unprunedReader.treeReads.Load()

	prunedReader := &countingTreeReader{ReaderDecorator: object.ReaderDecorator{Base: objs}}
	pOld, pNew, err := loadPair(prunedReader)
	if err != nil {
		return globShowcaseOutcome{}, err
	}
	prunedReader.treeReads.Store(0)
	walkOpts := diff.DefaultTreeWalkOptions()
	walkOpts.Selector = diff.MatcherSelector(braceGlob)
	prunedDiffs, err := diff.Trees(ctx, pOld, pNew, walkOpts)
	if err != nil {
		return globShowcaseOutcome{}, err
	}
	prunedReads := prunedReader.treeReads.Load()

	prunedPaths := make([]string, len(prunedDiffs))
	for i, d := range prunedDiffs {
		prunedPaths[i] = d.Path
	}

	// 2. Plug globAdapter into syntax/pathspec.ParseWithCompiler with magic :(glob,attr:...) and :(exclude).
	var compiler pattern.GlobCompiler = globAdapter{}
	ps, err := pathspec.ParseWithCompiler(
		ctx,
		"",
		pathspec.ScopeWholeTree,
		compiler,
		":(glob,attr:!generated)services/**/*.{go,proto}",
		":(exclude)*_test.go",
	)
	if err != nil {
		return globShowcaseOutcome{}, err
	}

	attrReader := attr.MapReader(map[string]map[string]attr.State{
		"services/billing/api.pb.go": {"generated": attr.SetState()},
	})

	psWalkOpts := diff.DefaultTreeWalkOptions()
	psWalkOpts.Selector = ps.SelectorWithAttrs(attrReader)
	psDiffs, err := diff.Trees(ctx, pOld, pNew, psWalkOpts)
	if err != nil {
		return globShowcaseOutcome{}, err
	}
	psPaths := make([]string, len(psDiffs))
	for i, d := range psDiffs {
		psPaths[i] = d.Path
	}

	// Verify :(glob,icase) through the same custom GlobCompiler.
	icasePS, err := pathspec.ParseWithCompiler(
		ctx,
		"",
		pathspec.ScopeWholeTree,
		compiler,
		":(glob,icase)SERVICES/AUTH/*.GO",
	)
	if err != nil {
		return globShowcaseOutcome{}, err
	}
	icaseHow, err := icasePS.Match(ctx, "services/auth/handler.go", diff.SubjectRegular, nil)
	if err != nil {
		return globShowcaseOutcome{}, err
	}

	// 3. Combine syntax/refspec fetch/negative specs with *glob.Pattern tracking-ref selection.
	fetchSpec, err := refspec.Parse("+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA256)
	if err != nil {
		return globShowcaseOutcome{}, err
	}
	negSpec, err := refspec.Parse("^refs/heads/wip/*", refspec.ModeFetch, object.SHA256)
	if err != nil {
		return globShowcaseOutcome{}, err
	}
	allowedDestGlob, err := glob.Compile("refs/remotes/origin/{main,release/*}")
	if err != nil {
		return globShowcaseOutcome{}, err
	}

	candidateRefs := []string{
		"refs/heads/main",
		"refs/heads/release/v2",
		"refs/heads/wip/experiment",
		"refs/heads/sandbox/tmp",
	}
	var mappedTracking []string
	for _, srcRef := range candidateRefs {
		if negSpec.MatchesNegative(srcRef) {
			continue
		}
		dstRef, ok := fetchSpec.MapSourceToDestination(srcRef)
		if ok && allowedDestGlob.Match(dstRef) {
			mappedTracking = append(mappedTracking, dstRef)
		}
	}
	reverseRef, _ := fetchSpec.MapDestinationToSource("refs/remotes/origin/release/v2")

	outcome := globShowcaseOutcome{
		PrunedDiffPaths:    prunedPaths,
		PrunedTreeReads:    prunedReads,
		UnprunedTreeReads:  unprunedReads,
		PathspecDiffPaths:  psPaths,
		CaseFoldMatched:    icaseHow.Matched(),
		MappedTrackingRefs: mappedTracking,
		ReverseMappedRef:   reverseRef,
	}

	fmt.Fprintf(out, "subtree-pruned diff.Trees (%s): paths=%v (child tree loads: %d pruned vs %d full)\n",
		braceGlob.String(), outcome.PrunedDiffPaths, outcome.PrunedTreeReads, outcome.UnprunedTreeReads)
	fmt.Fprintf(out, "pathspec.ParseWithCompiler (attr + exclude + brace glob): %v (icase=%v)\n",
		outcome.PathspecDiffPaths, outcome.CaseFoldMatched)
	fmt.Fprintf(out, "refspec + glob filter: mapped=%v reverse=%s (force=%v)\n",
		outcome.MappedTrackingRefs, outcome.ReverseMappedRef, fetchSpec.Force())

	return outcome, nil
}
