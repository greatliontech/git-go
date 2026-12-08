// Command git-cli-compatibility-stack demonstrates explicit assembly of the
// opt-in CLI compatibility layer: protected-before-local configuration loading,
// ownership trust checks, lossless INI edits, layered ignore and attribute
// evaluation, clean/smudge filters, reference/index/fsck policies, rev-parse
// and reflog date resolution, and mailmap canonicalization.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/worktree"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	_, err := runCompatibilityStack(ctx, out)
	return err
}

func runCompatibilityStack(ctx context.Context, out io.Writer) (stackOutcome, error) {
	// 1. Seed a temporary repository on refs/heads/release/v1 with global and
	// conditional local .gitconfig files (using lossless INI edits).
	fix, err := seedWorkstationFixture(ctx)
	if err != nil {
		return stackOutcome{}, err
	}
	defer fix.cleanup()

	// 2. Build an explicit host.Environment, load protected config before
	// trusting .git/config, discover the repo upward, and load the full view.
	ds, err := loadConfigAndDiscover(ctx, fix.rootDir, fix.homeDir, fix.subDir)
	if err != nil {
		return stackOutcome{}, err
	}

	// 3. Translate typed store, fsck, and EOL options and open the repository.
	opened, err := openConfiguredRepo(ctx, ds)
	if err != nil {
		return stackOutcome{}, err
	}
	defer opened.repo.Close()

	baseWT, err := opened.repo.RequireWorktree(ctx, "cli-stack")
	if err != nil {
		return stackOutcome{}, err
	}
	ws := baseWT.Workspace()

	// 4. Write in-tree rule files and assemble layered ignore, attribute,
	// clean/smudge filter, and store admission policy wrappers.
	if err := writeRuleFixtures(ctx, ws); err != nil {
		return stackOutcome{}, err
	}
	gw, err := assembleRulesAndGuards(ctx, ds, opened, baseWT)
	if err != nil {
		return stackOutcome{}, err
	}
	ignDrop, ignKeep, ignSwap, notesAttrs, err := evaluateRules(ctx, gw.ignoreMatcher, gw.attrRules)
	if err != nil {
		return stackOutcome{}, err
	}

	// 5. Verify admission guards reject malformed ref names and unsafe .git paths.
	badRefErr := reference.Apply(ctx, gw.guardedRefs, reference.Update{
		Name: reference.MustNewName("refs/heads/bad..name"),
		New:  reference.Delete(),
	})
	badIdxErr := gw.idxValidator.ValidateEntry(".git/config", object.ModeRegular, index.StageMerged)

	// 6. Resolve GIT_AUTHOR_* / GIT_COMMITTER_* and create two commits separated
	// on the synthetic clock so HEAD~1 and HEAD@{...} resolve distinctly.
	authorIdent, committerIdent, err := resolveCommitIdentities(ds.env, ds.repoView)
	if err != nil {
		return stackOutcome{}, err
	}
	c1ID, err := commitAll(ctx, gw.wt, gw.histMode, authorIdent, committerIdent, "release: seed initial compatibility baseline\n")
	if err != nil {
		return stackOutcome{}, err
	}

	ds.advanceClock(600)
	if err := ws.WriteFile(ctx, "notes.txt", strings.NewReader("release line 1\r\nrelease line 2\r\nId header: $Id$\r\n"), worktree.DefaultWriteOptions()); err != nil {
		return stackOutcome{}, err
	}
	committerIdent2 := committerIdent
	committerIdent2.When.Seconds += 600
	c2ID, err := commitAll(ctx, gw.wt, gw.histMode, authorIdent, committerIdent2, "release: append second note line\n")
	if err != nil {
		return stackOutcome{}, err
	}

	// 7. Compare the cleaned blob stored in the object store (LF + collapsed $Id$)
	// against the smudged checkout stream ($Id: <oid>$ expanded).
	c2Commit, cleanedBytes, smudgedBytes, err := inspectCleanAndSmudge(ctx, gw.guardedObjs, gw.conv, c2ID, "notes.txt")
	if err != nil {
		return stackOutcome{}, err
	}

	// 8. Run repository fsck, resolve rev-parse/reflog dates, and map author via .mailmap.
	fsckOpts := opened.fsckCfg.ApplyTo(fsck.DefaultOptions())
	fsckRep, err := fsck.CheckRepository(ctx, opened.repo, fsckOpts)
	if err != nil {
		return stackOutcome{}, err
	}
	revs, rawAuthor, canonicalAuthor, err := resolveRevisionsAndMailmap(ctx, gw.guardedObjs, gw.guardedRefs, ws, ds.evalNow, c2Commit)
	if err != nil {
		return stackOutcome{}, err
	}

	outcome := stackOutcome{
		ConditionalTag:      ds.conditionalTag,
		EditedConfigComment: fix.editedConfigComment,
		IgnoredArtifact:     ignDrop.Ignored && ignSwap.Ignored,
		UserIgnoreOrigin:    ignSwap.Origin.Kind == gitignore.SourceUser,
		UnignoredException:  !ignKeep.Ignored && ignKeep.Origin.Negative,
		ResolvedAttrCount:   len(notesAttrs.Answers),
		CleanedBlob:         string(cleanedBytes),
		SmudgedWorkspace:    string(smudgedBytes),
		InvalidRefRejected:  badRefErr != nil,
		UnsafeIndexRejected: badIdxErr != nil,
		FsckClean:           fsckRep.Clean(),
		FsckFindings:        fsckRep.Findings,
		CheckedObjects:      len(fsckRep.CheckedObjects),
		CommitOneID:         c1ID,
		CommitTwoID:         c2ID,
		ParentViaTildeID:    revs.parentViaTilde,
		ReflogZeroID:        revs.reflogZero,
		ReflogOneID:         revs.reflogOne,
		ReflogDateID:        revs.reflogDate,
		CanonicalAuthor:     canonicalAuthor,
	}
	printOutcome(out, ds.layout.GitDir, ignDrop, ignKeep, ignSwap, rawAuthor, outcome)
	return outcome, nil
}
