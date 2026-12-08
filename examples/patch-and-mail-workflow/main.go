// Command patch-and-mail-workflow demonstrates checking diff whitespace
// hygiene, formatting a signed-off threaded patch series with
// porcelain/patchmail.FormatPatch, parsing Mailinfo headers with in-memory
// diff/patch preview, and applying the series onto a diverged branch via
// three-way patchmail.Run.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcdiff "github.com/greatliontech/git-go/porcelain/diff"
	"github.com/greatliontech/git-go/porcelain/patchmail"
	"github.com/greatliontech/git-go/reference"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

type patchWorkflowOutcome struct {
	GeneratedFilenames     []string
	DecodedSubjects        []string
	SignedOffPresent       bool
	ParsedPatchFiles       int
	DirectPreviewServer    string
	DirtyWhitespaceFlagged bool
	SeriesWhitespaceClean  bool
	AppliedCommitCount     int
	MergedServerContent    string
	MetricsFileContent     string
}

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	_, err := runPatchMailShowcase(ctx, out)
	return err
}

func runPatchMailShowcase(ctx context.Context, out io.Writer) (patchWorkflowOutcome, error) {
	persistTree := func(objs object.Store, files map[string]string) (object.Tree, error) {
		var edits []object.TreeEdit
		for p, body := range files {
			blob, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent(body))
			if err != nil {
				return nil, err
			}
			ed, err := object.NewTreeEdit(p, object.ModeRegular, blob)
			if err != nil {
				return nil, err
			}
			edits = append(edits, ed)
		}
		t, err := object.ModifyTree(ctx, object.SHA256, nil, edits...)
		if err != nil {
			return nil, err
		}
		if err := objs.Persist(ctx, t); err != nil {
			return nil, err
		}
		return object.BindReader(t, objs).(object.Tree), nil
	}

	persistCommit := func(objs object.Store, tree object.Tree, parents []object.Commit, ident object.Identity, msg string) (object.Commit, error) {
		cm, err := object.NewCommit(ctx, object.SHA256, object.CommitSpec{
			Tree:      tree,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent(msg),
		})
		if err != nil {
			return nil, err
		}
		if err := objs.Persist(ctx, cm); err != nil {
			return nil, err
		}
		return object.BindReader(cm, objs).(object.Commit), nil
	}

	baseFiles := map[string]string{
		"server.go": "package server\n\n" +
			"func line1() {}\n" +
			"func line2() {}\n" +
			"func line3() {}\n" +
			"func line4() {}\n" +
			"func line5() {}\n" +
			"func shutdown() { /* v1 */ }\n",
		"README.md": "# Patch Workflow\n",
	}
	baseAuthor := object.Identity{
		Name:  "Maintainer",
		Email: "maint@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	}

	// 1. Seed shared ancestor commit in both contributor and maintainer object stores.
	contribObjs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	maintObjs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	contribBaseTree, err := persistTree(contribObjs, baseFiles)
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	contribRoot, err := persistCommit(contribObjs, contribBaseTree, nil, baseAuthor, "initial server baseline\n")
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	maintBaseTree, err := persistTree(maintObjs, baseFiles)
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	maintRoot, err := persistCommit(maintObjs, maintBaseTree, nil, baseAuthor, "initial server baseline\n")
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	// 2. Contributor authors a 2-commit series and checks whitespace hygiene with porcelain/diff.
	contribAuthor := object.Identity{
		Name:  "Grace Hopper",
		Email: "grace@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_100, OffsetMinutes: -300},
	}

	// Verify porcelain/diff.CheckWhitespace flags trailing spaces on an unpolished draft first.
	dirtyDraftTree, err := persistTree(contribObjs, map[string]string{
		"server.go": baseFiles["server.go"] + "// trailing whitespace   \n",
		"README.md": baseFiles["README.md"],
	})
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	dirtyDiffs, err := diff.Trees(ctx, contribBaseTree, dirtyDraftTree, diff.DefaultTreeWalkOptions())
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	chkOpts := porcdiff.DefaultCheckOptions()
	chkOpts.Source = diff.ReaderContentSource(contribObjs)
	dirtyWSReport, err := porcdiff.CheckWhitespace(ctx, dirtyDiffs, chkOpts)
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	// Build clean contributor commits p1 and p2.
	p1Files := map[string]string{
		"server.go": "package server\n\n" +
			"func line1() {}\n" +
			"func line2() {}\n" +
			"func line3() {}\n" +
			"func line4() {}\n" +
			"func line5() {}\n" +
			"func shutdown() { drainConnections() }\n",
		"README.md": baseFiles["README.md"],
	}
	p1Tree, err := persistTree(contribObjs, p1Files)
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	p1Commit, err := persistCommit(contribObjs, p1Tree, []object.Commit{contribRoot}, contribAuthor,
		"server: drain active connections on shutdown\n\nEnsure graceful shutdown waits for inflight requests.\n")
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	contribAuthor2 := contribAuthor
	contribAuthor2.When.Seconds += 60
	p2Files := map[string]string{
		"server.go":  p1Files["server.go"],
		"README.md":  baseFiles["README.md"],
		"metrics.go": "package server\n\nfunc ExportMetrics() int { return 1 }\n",
	}
	p2Tree, err := persistTree(contribObjs, p2Files)
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	p2Commit, err := persistCommit(contribObjs, p2Tree, []object.Commit{p1Commit}, contribAuthor2,
		"metrics: add connection drain counter\n\nExpose shutdown drain telemetry.\n")
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	cleanSeriesDiffs, err := diff.Trees(ctx, contribBaseTree, p2Tree, diff.DefaultTreeWalkOptions())
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	cleanWSReport, err := porcdiff.CheckWhitespace(ctx, cleanSeriesDiffs, chkOpts)
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	// 3. Format the 2-commit series into a threaded, signed-off RFC 2822 mailbox via FormatPatch.
	baseInfo, err := patchmail.ResolveAutoBase(ctx, contribRoot, []object.Commit{p1Commit, p2Commit})
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	fpOpts := patchmail.DefaultFormatPatchOptions()
	fpOpts.Thread = patchmail.ThreadShallow
	fpOpts.SignOff = true
	fpOpts.SignOffCommitter = merge.ActorFromIdentity(contribAuthor)
	fpOpts.Base = baseInfo

	formatted, err := patchmail.FormatPatch(ctx, contribObjs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{p1Commit, p2Commit},
		Options: fpOpts,
	})
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	// 4. Decode headers/body/diffs via ParseMailInfo and inspect structured patches via diff/patch.
	var filenames, subjects []string
	signedOff := true
	totalParsedPatchFiles := 0
	for i, mail := range formatted.Mails {
		filenames = append(filenames, mail.Filename)
		info, pErr := patchmail.ParseMailInfo(ctx, i+1, mail.Bytes, patchmail.DefaultMailInfoOptions())
		if pErr != nil {
			return patchWorkflowOutcome{}, pErr
		}
		subjects = append(subjects, info.Subject)
		if !strings.Contains(string(info.Body), "Signed-off-by: Grace Hopper <grace@example.com>") {
			signedOff = false
		}
		parsedPatch, dErr := patch.Parse(ctx, info.Patch, patch.DefaultParseOptions())
		if dErr != nil {
			return patchWorkflowOutcome{}, dErr
		}
		totalParsedPatchFiles += len(parsedPatch.Files)
	}

	// Preview direct in-memory application of patch 1 onto the base file via diff/patch.ApplyWireBytes.
	mail1Info, err := patchmail.ParseMailInfo(ctx, 1, formatted.Mails[0].Bytes, patchmail.DefaultMailInfoOptions())
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	previewApplyOpts := patch.DefaultApplyOptions()
	previewApplyOpts.Format = object.SHA256
	previewOut, err := patch.ApplyWireBytes(ctx, patch.FileState{
		Path:    "server.go",
		Present: true,
		Mode:    object.ModeRegular,
		Content: []byte(baseFiles["server.go"]),
	}, mail1Info.Patch, previewApplyOpts)
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	// 5. Maintainer's main branch diverges at the top of server.go (shifting line numbers),
	//    and applies the raw mbox stream cleanly via 3-way AM (ThreeWayFallbackAfterFailure).
	maintDivergedTree, err := persistTree(maintObjs, map[string]string{
		"server.go": "package server\n\n" +
			"// Maintainer copyright header\n" +
			"// Added before applying mailed series\n" +
			"func initBanner() {}\n" +
			"func initTracing() {}\n" +
			"func line1() {}\n" +
			"func line2() {}\n" +
			"func line3() {}\n" +
			"func line4() {}\n" +
			"func line5() {}\n" +
			"func shutdown() { /* v1 */ }\n",
		"README.md": baseFiles["README.md"],
	})
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	maintTipAuthor := baseAuthor
	maintTipAuthor.When.Seconds += 300
	maintTip, err := persistCommit(maintObjs, maintDivergedTree, []object.Commit{maintRoot}, maintTipAuthor, "maint: add startup banner and tracing hooks\n")
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	maintSharedRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	maintPrivRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	maintIdx, err := idxmem.New(object.SHA256, idxmem.DefaultOptions())
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	mainRef := reference.MustNewName("refs/heads/main")
	if err := reference.Apply(ctx, maintSharedRefs, reference.Update{
		Name: mainRef,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(maintTip.ID()),
	}); err != nil {
		return patchWorkflowOutcome{}, err
	}

	sessOpts := worktree.DefaultTreeSessionOptions()
	sessOpts.Branch = mainRef
	maintWT, maintWS, err := worktree.OpenTreeSession(ctx, maintObjs, maintSharedRefs, maintPrivRefs, maintIdx, sessOpts)
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	amTarget, err := patchmail.ForWorktree(maintWT)
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	mbReq := patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Kind: patchmail.SourceStream,
		Data: formatted.MboxStream,
	})
	amOpts := patchmail.DefaultAMOptions()
	amOpts.PatchApply.Format = object.SHA256
	amOpts.PatchApply.ThreeWay.Policy = patch.ThreeWayFallbackAfterFailure
	amOpts.Committer = merge.ActorFromIdentity(object.Identity{
		Name:  "Maintainer",
		Email: "maint@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_900},
	})
	amOpts.Clock = object.ClockFunc(func() time.Time {
		return time.Unix(1_700_000_900, 0).UTC()
	})

	amRes, err := patchmail.Run(ctx, amTarget, patchmail.AMRunRequest{
		Mailbox: opt.Of(mbReq),
		Options: amOpts,
	})
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	if amRes.Stopped {
		return patchWorkflowOutcome{}, fmt.Errorf("expected 3-way AM to complete cleanly, stopped at ordinal %d", amRes.StoppedOrdinal)
	}

	mergedServer, err := maintWS.ReadFile(ctx, "server.go")
	if err != nil {
		return patchWorkflowOutcome{}, err
	}
	metricsBytes, err := maintWS.ReadFile(ctx, "metrics.go")
	if err != nil {
		return patchWorkflowOutcome{}, err
	}

	outcome := patchWorkflowOutcome{
		GeneratedFilenames:     filenames,
		DecodedSubjects:        subjects,
		SignedOffPresent:       signedOff,
		ParsedPatchFiles:       totalParsedPatchFiles,
		DirectPreviewServer:    string(previewOut.ResultContent),
		DirtyWhitespaceFlagged: dirtyWSReport.HasErrors,
		SeriesWhitespaceClean:  !cleanWSReport.HasErrors,
		AppliedCommitCount:     len(amRes.CompletedCommits),
		MergedServerContent:    string(mergedServer),
		MetricsFileContent:     string(metricsBytes),
	}

	fmt.Fprintf(out, "FormatPatch generated %d mails: %v\n", len(outcome.GeneratedFilenames), outcome.GeneratedFilenames)
	fmt.Fprintf(out, "Mailinfo subjects: %v (signedOff=%v, parsedFiles=%d)\n",
		outcome.DecodedSubjects, outcome.SignedOffPresent, outcome.ParsedPatchFiles)
	fmt.Fprintf(out, "porcelain/diff whitespace check: draftFlagged=%v seriesClean=%v\n",
		outcome.DirtyWhitespaceFlagged, outcome.SeriesWhitespaceClean)
	fmt.Fprintf(out, "3-way AM applied %d commits onto diverged main (tip=%s)\n",
		outcome.AppliedCommitCount, amRes.TipCommitID.String()[:12])

	return outcome, nil
}
