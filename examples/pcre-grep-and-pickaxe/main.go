// Command pcre-grep-and-pickaxe demonstrates injecting an external PCRE2
// regex.Compiler into porcelain/grep worktree/tree search and porcelain/log
// history pickaxe filtering without adding regex dependencies to core packages.
package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/porcelain/grep"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/regex"
	regexstdlib "github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/revision"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	_, err := runPCREShowcase(ctx, out)
	return err
}

func runPCREShowcase(ctx context.Context, out io.Writer) (pcreShowcaseOutcome, error) {
	// 1. Assemble a dialect router dispatching DialectPerl to pcre-go, fixed
	// strings to NewFixedCompiler, and POSIX/Go patterns to regex/stdlib.
	fallback := regexstdlib.NewCompiler(regexstdlib.Options{AllowPOSIXDialects: true})
	router := regex.NewRouter(map[regex.Dialect]regex.Compiler{
		regex.DialectPerl:  pcreCompiler{},
		regex.DialectFixed: regex.NewFixedCompiler(),
	}, fallback)

	// Probe PCRE2-only syntax (lookbehind + backreference) directly via the router.
	perlOpts := regex.CompileOptions{
		Dialect: regex.DialectPerl,
		Newline: true,
		UTF8:    true,
		Locale:  regex.LocaleUTF8,
		Origin:  "direct-probe",
	}
	directMatcher, err := router.Compile(ctx, `(?<=key=)(\w+):\1`, perlOpts)
	if err != nil {
		return pcreShowcaseOutcome{}, err
	}
	probeSubject := "prefix key=alpha:beta middle key=prod:prod suffix"
	directHit, err := directMatcher.Search(ctx, regex.Request{
		Subject:   probeSubject,
		MaxGroups: -1,
	})
	if err != nil {
		return pcreShowcaseOutcome{}, err
	}
	var directText string
	if directHit.Matched {
		directText = probeSubject[directHit.Range.Start:directHit.Range.End]
	}

	// 2. Seed an in-memory repository with three commits touching auth and key rotation.
	seeded, err := seedSecurityRepo(ctx)
	if err != nil {
		return pcreShowcaseOutcome{}, err
	}
	defer seeded.repo.Close()

	// 3. Search the tip tree with porcelain/grep using lookbehind + negative/positive lookahead.
	grepOpts := grep.DefaultOptions()
	grepOpts.Source = grep.Source{
		Kind:  grep.SourceTree,
		Trees: []grep.TreeOperand{{Tree: seeded.c3Tree, Name: "HEAD"}},
	}
	grepOpts.Dialect = regex.DialectPerl
	grepOpts.Compiler = router
	grepOpts.Locale = regex.LocaleUTF8
	grepOpts.OnlyMatching = true
	grepOpts.WantColumn = true
	grepOpts.Expr = grep.Atom{
		Pattern: `(?<=token:\s")(?!test_)[A-Za-z0-9_]+(?=")`,
		Dialect: regex.DialectPerl,
	}
	grepRes, err := grep.Search(ctx, grepOpts)
	if err != nil {
		return pcreShowcaseOutcome{}, err
	}
	grepPath, grepToken := firstGrepMatch(grepRes)

	// 4. Filter commit messages with revision.PatternPCRE negative lookahead.
	logTarget, err := porclog.ForRepository(seeded.repo)
	if err != nil {
		return pcreShowcaseOutcome{}, err
	}
	msgLogOpts := porclog.DefaultOptions()
	msgLogOpts.Operands = []string{"refs/heads/main"}
	msgLogOpts.PatternEngine = revision.PatternPCRE
	msgLogOpts.RegexCompiler = router
	msgLogOpts.RegexLocale = regex.LocaleUTF8
	msgLogOpts.UTF8 = true
	msgLogOpts.GrepPatterns = []string{`^feat\((?!legacy)[a-z]+\):`}
	msgLogRes, err := porclog.Log(ctx, logTarget, msgLogOpts)
	if err != nil {
		return pcreShowcaseOutcome{}, err
	}

	// 5. Run PCRE2 pickaxe across porcelain/log history and direct diff/content search.
	pickaxeNeedle := `(?<=rotateSecret\()[A-Za-z0-9_]+(?=\))`
	pickaxeLogOpts := porclog.DefaultOptions()
	pickaxeLogOpts.Operands = []string{"refs/heads/main"}
	pickaxeLogOpts.RegexCompiler = router
	pickaxeLogOpts.RegexLocale = regex.LocaleUTF8
	pickaxeLogOpts.IncludeTreeDiff = true
	pickaxeLogOpts.Pipeline.Search.Kind = content.PickaxeOccurrences
	pickaxeLogOpts.Pipeline.Search.PickaxeRegex = true
	pickaxeLogOpts.Pipeline.Search.Dialect = regex.DialectPerl
	pickaxeLogOpts.Pipeline.Search.Needle = pickaxeNeedle
	pickaxeLogRes, err := porclog.Log(ctx, logTarget, pickaxeLogOpts)
	if err != nil {
		return pcreShowcaseOutcome{}, err
	}

	rawDiffs, err := diff.Trees(ctx, seeded.c1Tree, seeded.c3Tree, diff.DefaultTreeWalkOptions())
	if err != nil {
		return pcreShowcaseOutcome{}, err
	}
	csOpts := content.DefaultContentSearchOptions()
	csOpts.Kind = content.PickaxeChangedLines
	csOpts.Dialect = regex.DialectPerl
	csOpts.Needle = pickaxeNeedle
	csOpts.Source = diff.ReaderContentSource(seeded.objs)
	csOpts.Content.RegexCompiler = router
	csOpts.Content.Locale = string(regex.LocaleUTF8)
	matchedDiffs, err := content.ContentSearch(ctx, rawDiffs, csOpts)
	if err != nil {
		return pcreShowcaseOutcome{}, err
	}

	outcome := pcreShowcaseOutcome{
		DirectMatchText:    directText,
		GrepMatchedPath:    grepPath,
		GrepExtractedToken: grepToken,
		FilteredCommitIDs:  commitIDs(msgLogRes.Commits),
		PickaxeCommitIDs:   commitIDs(pickaxeLogRes.Commits),
		DiffPickaxePaths:   diffPaths(matchedDiffs),
		AuthCommitID:       seeded.c2ID,
		RotateCommitID:     seeded.c3ID,
	}
	printPCREShowcase(out, perlOpts.UTF8, outcome)
	return outcome, nil
}
