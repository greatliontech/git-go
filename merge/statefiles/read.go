package statefiles

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// ReadOptions configures [ReadNative].
type ReadOptions struct {
	// Format is the repository's storage hash format (SHA-1 or SHA-256).
	// When FormatUnset, [ReadNative] infers the format from refs when refs
	// implements [object.Formatter].
	Format object.Format
}

// DefaultReadOptions returns default [ReadOptions] with Format left unset so
// [ReadNative] infers SHA-1 or SHA-256 automatically from refs.
func DefaultReadOptions() ReadOptions {
	return ReadOptions{}
}

// ReadNative inspects a worktree repository directory via tree and its selected
// reference view refs, decoding active operation state in canonical display
// precedence order while retaining all coexisting active records.
//
// ReadNative is strictly read-only: it never creates locks, executes scripts,
// refreshes indexes, or modifies unrecognized files.
func ReadNative(ctx context.Context, tree StateTree, refs reference.Reader, opts ReadOptions) (State, error) {
	if ctx == nil {
		panic("statefiles: nil context.Context in ReadNative is misuse")
	}
	if tree == nil {
		return State{}, &InvalidOptionsError{
			Field:  "Tree",
			Reason: "nil StateTree",
		}
	}

	format := opts.Format
	var refFmt object.Formatter
	if refs != nil {
		refFmt, _ = reference.UnwrapAs[object.Formatter](refs)
	}
	if format == object.FormatUnset {
		if refFmt != nil {
			format = refFmt.Format()
		}
	} else if refFmt != nil && refFmt.Format().Valid() && refFmt.Format() != format {
		return State{}, &InvalidOptionsError{
			Field:  "Format",
			Reason: fmt.Sprintf("options format %s does not match reference reader format %s", format, refFmt.Format()),
		}
	}
	if !format.Valid() {
		return State{}, &InvalidOptionsError{
			Field:  "Format",
			Reason: "valid object.Format (SHA-1 or SHA-256) is required",
		}
	}

	if err := ctx.Err(); err != nil {
		return State{}, err
	}

	r := &nativeReader{
		ctx:     ctx,
		tree:    tree,
		rawRefs: rawRefReader(refs),
		format:  format,
	}
	return r.read()
}

func rawRefReader(refs reference.Reader) reference.Reader {
	if refs == nil {
		return nil
	}
	if s, ok := refs.(reference.Store); ok {
		if raw := reference.RawView(s); raw != nil {
			return raw
		}
	}
	if rv, ok := reference.UnwrapAs[reference.RawViewProvider](refs); ok {
		if raw := rv.RawStore(); raw != nil {
			return raw
		}
	}
	return refs
}

type nativeReader struct {
	ctx     context.Context
	tree    StateTree
	rawRefs reference.Reader
	format  object.Format
}

func (r *nativeReader) read() (State, error) {
	var st State

	// Read shared auxiliary root references (AUTO_MERGE, ORIG_HEAD, REBASE_HEAD).
	// None of these alone constitutes an active operation.
	autoMerge, err := r.readRootID("", "AUTO_MERGE", false)
	if err != nil {
		return State{}, err
	}
	st.AutoMerge = autoMerge

	origHead, err := r.readRootID("", "ORIG_HEAD", false)
	if err != nil {
		return State{}, err
	}
	st.OrigHead = origHead

	rebaseHead, err := r.readRootID(KindRebase, "REBASE_HEAD", false)
	if err != nil {
		return State{}, err
	}
	st.RebaseHead = rebaseHead

	// 1. MERGE_HEAD check (MERGE_HEAD signals an active merge while still inspecting rebase state).
	mergeState, err := r.readMergeState(autoMerge, origHead)
	if err != nil {
		return State{}, err
	}
	st.Merge = mergeState

	// 2. rebase-apply precedes rebase-merge when both directories exist.
	amState, rebaseState, err := r.readRebaseOrAM(rebaseHead)
	if err != nil {
		return State{}, err
	}
	st.AM = amState
	st.Rebase = rebaseState

	// 3. Step heads: CHERRY_PICK_HEAD and REVERT_HEAD (retained even when nested
	// under merge or rebase).
	cpHead, err := r.readRootID(KindCherryPick, "CHERRY_PICK_HEAD", true)
	if err != nil {
		return State{}, err
	}
	st.CherryPickHead = cpHead

	revHead, err := r.readRootID(KindRevert, "REVERT_HEAD", true)
	if err != nil {
		return State{}, err
	}
	st.RevertHead = revHead

	// 4. Independent checks: BISECT_LOG, sequencer/, and NOTES_MERGE_*.
	bisectState, err := r.readBisectState()
	if err != nil {
		return State{}, err
	}
	st.Bisect = bisectState

	seqState, err := r.readSequencerState(cpHead, revHead)
	if err != nil {
		return State{}, err
	}
	st.Sequencer = seqState

	notesState, err := r.readNotesMergeState()
	if err != nil {
		return State{}, err
	}
	st.NotesMerge = notesState

	if kinds := st.Kinds(); len(kinds) > 0 {
		st.DisplayKind = kinds[0]
	}
	return st, nil
}

func (r *nativeReader) readMergeState(autoMerge, origHead object.ID) (*MergeState, error) {
	mhData, ok, err := r.readRegularFile(KindMerge, "MERGE_HEAD")
	if err != nil || !ok {
		return nil, err
	}
	heads, err := parseFullIDLines(r.format, KindMerge, "MERGE_HEAD", mhData, true)
	if err != nil {
		return nil, err
	}

	ms := &MergeState{
		Heads:     heads,
		AutoMerge: autoMerge,
		OrigHead:  origHead,
	}

	if modeData, hasMode, err := r.readRegularFile(KindMerge, "MERGE_MODE"); err != nil {
		return nil, err
	} else if hasMode {
		ms.HasMode = true
		switch string(modeData) {
		case "":
			ms.NoFF = false
		case "no-ff":
			ms.NoFF = true
		default:
			return nil, &CorruptStateError{
				Operation: KindMerge,
				Path:      "MERGE_MODE",
				Reason:    "MERGE_MODE must be empty or exact \"no-ff\" without LF",
			}
		}
	}

	if msgData, hasMsg, err := r.readRegularFile(KindMerge, "MERGE_MSG"); err != nil {
		return nil, err
	} else if hasMsg {
		ms.HasMessage = true
		ms.Message = bytes.Clone(msgData)
	}

	if sqData, hasSq, err := r.readRegularFile(KindMerge, "SQUASH_MSG"); err != nil {
		return nil, err
	} else if hasSq {
		ms.SquashMessage = bytes.Clone(sqData)
	}

	autoStash, err := r.readRootID(KindMerge, "MERGE_AUTOSTASH", false)
	if err != nil {
		return nil, err
	}
	ms.AutoStash = autoStash

	return ms, nil
}

func (r *nativeReader) readRebaseOrAM(rebaseHead object.ID) (*AMState, *RebaseState, error) {
	hasApplyDir, err := r.hasDirectory(KindRebase, "rebase-apply")
	if err != nil {
		return nil, nil, err
	}
	if hasApplyDir {
		if hasNoReapply, err := r.pathExists("rebase-apply/no-reapply-cherry-picks"); err != nil {
			return nil, nil, err
		} else if hasNoReapply {
			return nil, nil, &UnknownOperationError{
				Operation: KindRebase,
				Paths:     []string{"rebase-apply/no-reapply-cherry-picks"},
				Feature:   "no-reapply-cherry-picks",
				Reason:    "unsupported option file rebase-apply/no-reapply-cherry-picks",
			}
		}

		applyingData, hasApplying, err := r.readRegularFile(KindAM, "rebase-apply/applying")
		if err != nil {
			return nil, nil, err
		}
		if hasApplying {
			if len(applyingData) != 0 {
				return nil, nil, &CorruptStateError{
					Operation: KindAM,
					Path:      "rebase-apply/applying",
					Reason:    "applying marker must be empty",
				}
			}
			if _, hasRebasing, err := r.readRegularFile(KindAM, "rebase-apply/rebasing"); err != nil {
				return nil, nil, err
			} else if hasRebasing {
				return nil, nil, &CorruptStateError{
					Operation: KindAM,
					Path:      "rebase-apply/rebasing",
					Reason:    "conflicting applying and rebasing markers in rebase-apply",
				}
			}
			am, err := r.readAMDir(KindAM, true, false)
			if err != nil {
				return nil, nil, err
			}
			am.Applying = true
			return am, nil, nil
		}

		rb, err := r.readRebaseApply(rebaseHead)
		if err != nil {
			return nil, nil, err
		}
		return nil, rb, nil
	}

	hasMergeDir, err := r.hasDirectory(KindRebase, "rebase-merge")
	if err != nil {
		return nil, nil, err
	}
	if hasMergeDir {
		rb, err := r.readRebaseMerge(rebaseHead)
		if err != nil {
			return nil, nil, err
		}
		return nil, rb, nil
	}

	return nil, nil, nil
}

func (r *nativeReader) readRebaseApply(rebaseHead object.ID) (*RebaseState, error) {
	headName, detached, err := r.readRequiredHeadName("rebase-apply/head-name")
	if err != nil {
		return nil, err
	}
	onto, err := r.readRequiredFullID(KindRebase, "rebase-apply/onto", false)
	if err != nil {
		return nil, err
	}
	origHead, err := r.readRequiredFullID(KindRebase, "rebase-apply/orig-head", false)
	if err != nil {
		return nil, err
	}

	rb := &RebaseState{
		Backend:      RebaseBackendApply,
		Interactive:  false,
		HeadName:     headName,
		DetachedHead: detached,
		Onto:         onto,
		OrigHead:     origHead,
		RebaseHead:   rebaseHead,
	}

	if autoStash, ok, err := r.readOptionalFullID(KindRebase, "rebase-apply/autostash", false); err != nil {
		return nil, err
	} else if ok {
		rb.AutoStash = autoStash
	}

	if err := r.populateRebaseOptions("rebase-apply", true, &rb.Options); err != nil {
		return nil, err
	}

	// Check whether am state is present inside rebase-apply/.
	hasRebasing, err := r.readEmptyMarker(KindRebase, "rebase-apply/rebasing")
	if err != nil {
		return nil, err
	}
	hasNext, err := r.pathExists("rebase-apply/next")
	if err != nil {
		return nil, err
	}
	hasLast, err := r.pathExists("rebase-apply/last")
	if err != nil {
		return nil, err
	}
	if hasRebasing || hasNext || hasLast {
		am, err := r.readAMDir(KindRebase, true, true)
		if err != nil {
			return nil, err
		}
		am.Rebasing = hasRebasing
		rb.AM = am
	}

	return rb, nil
}

func (r *nativeReader) readRebaseMerge(rebaseHead object.ID) (*RebaseState, error) {
	if hasNoReapply, err := r.pathExists("rebase-merge/no-reapply-cherry-picks"); err != nil {
		return nil, err
	} else if hasNoReapply {
		return nil, &UnknownOperationError{
			Operation: KindRebase,
			Paths:     []string{"rebase-merge/no-reapply-cherry-picks"},
			Feature:   "no-reapply-cherry-picks",
			Reason:    "unsupported option file rebase-merge/no-reapply-cherry-picks",
		}
	}

	headName, detached, err := r.readRequiredHeadName("rebase-merge/head-name")
	if err != nil {
		return nil, err
	}
	onto, err := r.readRequiredFullID(KindRebase, "rebase-merge/onto", false)
	if err != nil {
		return nil, err
	}
	origHead, err := r.readRequiredFullID(KindRebase, "rebase-merge/orig-head", false)
	if err != nil {
		return nil, err
	}
	interactive, err := r.readEmptyMarker(KindRebase, "rebase-merge/interactive")
	if err != nil {
		return nil, err
	}

	rb := &RebaseState{
		Backend:      RebaseBackendMerge,
		Interactive:  interactive,
		HeadName:     headName,
		DetachedHead: detached,
		Onto:         onto,
		OrigHead:     origHead,
		RebaseHead:   rebaseHead,
	}

	if todo, ok, err := r.readRegularFile(KindRebase, "rebase-merge/git-rebase-todo"); err != nil {
		return nil, err
	} else if ok {
		rb.Todo = bytes.Clone(todo)
	}
	if done, ok, err := r.readRegularFile(KindRebase, "rebase-merge/done"); err != nil {
		return nil, err
	} else if ok {
		rb.Done = bytes.Clone(done)
	}
	if backup, ok, err := r.readRegularFile(KindRebase, "rebase-merge/git-rebase-todo.backup"); err != nil {
		return nil, err
	} else if ok {
		rb.TodoBackup = bytes.Clone(backup)
	}

	msgNum, hasMsgNum, err := r.readOptionalPositiveCount(KindRebase, "rebase-merge/msgnum")
	if err != nil {
		return nil, err
	}
	endCount, hasEnd, err := r.readOptionalPositiveCount(KindRebase, "rebase-merge/end")
	if err != nil {
		return nil, err
	}
	if hasMsgNum != hasEnd {
		missingPath := "rebase-merge/end"
		if !hasMsgNum {
			missingPath = "rebase-merge/msgnum"
		}
		return nil, &CorruptStateError{
			Operation: KindRebase,
			Path:      missingPath,
			Reason:    "rebase-merge msgnum and end counts must both be present or both be absent",
		}
	}
	if hasMsgNum {
		rb.MsgNum = msgNum
		rb.End = endCount
		rb.HasCounts = true
	}

	if msg, ok, err := r.readRegularFile(KindRebase, "rebase-merge/message"); err != nil {
		return nil, err
	} else if ok {
		rb.Message = bytes.Clone(msg)
	}
	if msgSq, ok, err := r.readRegularFile(KindRebase, "rebase-merge/message-squash"); err != nil {
		return nil, err
	} else if ok {
		rb.MessageSquash = bytes.Clone(msgSq)
	}
	if msgFx, ok, err := r.readRegularFile(KindRebase, "rebase-merge/message-fixup"); err != nil {
		return nil, err
	} else if ok {
		rb.MessageFixup = bytes.Clone(msgFx)
	}

	if authorBytes, ok, err := r.readRegularFile(KindRebase, "rebase-merge/author-script"); err != nil {
		return nil, err
	} else if ok {
		author, err := ParseAuthorScript(authorBytes, false)
		if err != nil {
			return nil, attachCorruptMeta(err, KindRebase, "rebase-merge/author-script")
		}
		rb.Author = &author
	}

	if amend, ok, err := r.readOptionalFullID(KindRebase, "rebase-merge/amend", false); err != nil {
		return nil, err
	} else if ok {
		rb.Amend = amend
	}
	if stopped, ok, err := r.readOptionalFullID(KindRebase, "rebase-merge/stopped-sha", false); err != nil {
		return nil, err
	} else if ok {
		rb.StoppedSHA = stopped
	}
	if patch, ok, err := r.readRegularFile(KindRebase, "rebase-merge/patch"); err != nil {
		return nil, err
	} else if ok {
		rb.Patch = bytes.Clone(patch)
	}

	if fixupBytes, ok, err := r.readRegularFile(KindRebase, "rebase-merge/current-fixups"); err != nil {
		return nil, err
	} else if ok {
		fixups, err := parseCurrentFixups(r.format, "rebase-merge/current-fixups", fixupBytes)
		if err != nil {
			return nil, err
		}
		rb.CurrentFixups = fixups
	}

	if rwBytes, ok, err := r.readRegularFile(KindRebase, "rebase-merge/rewritten-list"); err != nil {
		return nil, err
	} else if ok {
		pairs, err := parseRewrittenPairs(r.format, KindRebase, "rebase-merge/rewritten-list", rwBytes)
		if err != nil {
			return nil, err
		}
		rb.RewrittenList = pairs
	}

	if pendBytes, ok, err := r.readRegularFile(KindRebase, "rebase-merge/rewritten-pending"); err != nil {
		return nil, err
	} else if ok && len(pendBytes) > 0 {
		pending, err := parseFullIDLines(r.format, KindRebase, "rebase-merge/rewritten-pending", pendBytes, false)
		if err != nil {
			return nil, err
		}
		rb.RewrittenPending = pending
	}

	if autoStash, ok, err := r.readOptionalFullID(KindRebase, "rebase-merge/autostash", false); err != nil {
		return nil, err
	} else if ok {
		rb.AutoStash = autoStash
	}
	if squashOnto, ok, err := r.readOptionalFullID(KindRebase, "rebase-merge/squash-onto", false); err != nil {
		return nil, err
	} else if ok {
		rb.SquashOnto = squashOnto
	}

	if urBytes, ok, err := r.readRegularFile(KindRebase, "rebase-merge/update-refs"); err != nil {
		return nil, err
	} else if ok {
		recs, err := parseUpdateRefs(r.format, "rebase-merge/update-refs", urBytes)
		if err != nil {
			return nil, err
		}
		rb.UpdateRefs = recs
	}

	if rtdBytes, ok, err := r.readRegularFile(KindRebase, "rebase-merge/refs-to-delete"); err != nil {
		return nil, err
	} else if ok && len(rtdBytes) > 0 {
		refs, err := parseRefNameLines(KindRebase, "rebase-merge/refs-to-delete", rtdBytes)
		if err != nil {
			return nil, err
		}
		rb.RefsToDelete = refs
	}

	if err := r.populateRebaseOptions("rebase-merge", false, &rb.Options); err != nil {
		return nil, err
	}

	return rb, nil
}

func (r *nativeReader) populateRebaseOptions(dir string, allowAMQuiet bool, out *RebaseOptions) error {
	if allowAMQuiet {
		if qBytes, ok, err := r.readRegularFile(KindRebase, dir+"/quiet"); err != nil {
			return err
		} else if ok {
			switch string(qBytes) {
			case "", "t\n":
				out.Quiet = true
			case "f\n":
				out.Quiet = false
			default:
				return &CorruptStateError{
					Operation: KindRebase,
					Path:      dir + "/quiet",
					Reason:    "invalid quiet marker in rebase-apply",
				}
			}
		}
	} else {
		q, err := r.readEmptyMarker(KindRebase, dir+"/quiet")
		if err != nil {
			return err
		}
		out.Quiet = q
	}

	var err error
	if out.Verbose, err = r.readEmptyMarker(KindRebase, dir+"/verbose"); err != nil {
		return err
	}
	if out.CDateIsADate, err = r.readEmptyMarker(KindRebase, dir+"/cdate_is_adate"); err != nil {
		return err
	}
	if out.IgnoreDate, err = r.readEmptyMarker(KindRebase, dir+"/ignore_date"); err != nil {
		return err
	}
	if out.DropRedundantCommits, err = r.readEmptyMarker(KindRebase, dir+"/drop_redundant_commits"); err != nil {
		return err
	}
	if out.KeepRedundantCommits, err = r.readEmptyMarker(KindRebase, dir+"/keep_redundant_commits"); err != nil {
		return err
	}
	if out.Dropped, err = r.readEmptyMarker(KindRebase, dir+"/dropped"); err != nil {
		return err
	}

	reschedTrue, err := r.readEmptyMarker(KindRebase, dir+"/reschedule-failed-exec")
	if err != nil {
		return err
	}
	reschedFalse, err := r.readEmptyMarker(KindRebase, dir+"/no-reschedule-failed-exec")
	if err != nil {
		return err
	}
	if reschedTrue && reschedFalse {
		return &CorruptStateError{
			Operation: KindRebase,
			Path:      dir + "/no-reschedule-failed-exec",
			Reason:    "conflicting reschedule-failed-exec and no-reschedule-failed-exec markers",
		}
	}
	if reschedTrue || reschedFalse {
		out.HasRescheduleChoice = true
		out.RescheduleFailedExec = reschedTrue
	}

	if rrBytes, ok, err := r.readRegularFile(KindRebase, dir+"/allow_rerere_autoupdate"); err != nil {
		return err
	} else if ok {
		switch string(rrBytes) {
		case "--rerere-autoupdate\n":
			out.AllowRerereAutoUpdate = true
			out.HasRerereChoice = true
		case "--no-rerere-autoupdate\n":
			out.AllowRerereAutoUpdate = false
			out.HasRerereChoice = true
		default:
			return &CorruptStateError{
				Operation: KindRebase,
				Path:      dir + "/allow_rerere_autoupdate",
				Reason:    "invalid allow_rerere_autoupdate encoding",
			}
		}
	}

	if gpgBytes, ok, err := r.readRegularFile(KindRebase, dir+"/gpg_sign_opt"); err != nil {
		return err
	} else if ok {
		line, lErr := parseSingleLFLine(KindRebase, dir+"/gpg_sign_opt", gpgBytes, false)
		if lErr != nil {
			return lErr
		}
		if !strings.HasPrefix(line, "-S") {
			return &CorruptStateError{
				Operation: KindRebase,
				Path:      dir + "/gpg_sign_opt",
				Reason:    "gpg_sign_opt must start with \"-S\"",
			}
		}
		out.GPGSignOpt = line[2:]
		out.HasGPGSign = true
	}

	if signBytes, ok, err := r.readRegularFile(KindRebase, dir+"/signoff"); err != nil {
		return err
	} else if ok {
		if string(signBytes) != "--signoff\n" {
			return &CorruptStateError{
				Operation: KindRebase,
				Path:      dir + "/signoff",
				Reason:    "signoff must equal \"--signoff\\n\"",
			}
		}
		out.Signoff = true
	}

	if trBytes, ok, err := r.readRegularFile(KindRebase, dir+"/trailer"); err != nil {
		return err
	} else if ok {
		trailers, tErr := parseNonEmptyLines(KindRebase, dir+"/trailer", trBytes)
		if tErr != nil {
			return tErr
		}
		out.Trailers = trailers
	}

	if stratBytes, ok, err := r.readRegularFile(KindRebase, dir+"/strategy"); err != nil {
		return err
	} else if ok {
		strat, sErr := parseSingleLFLine(KindRebase, dir+"/strategy", stratBytes, false)
		if sErr != nil {
			return sErr
		}
		out.Strategy = strat
	}

	if soBytes, ok, err := r.readRegularFile(KindRebase, dir+"/strategy_opts"); err != nil {
		return err
	} else if ok {
		sopts, sErr := ParseStrategyOpts(soBytes)
		if sErr != nil {
			return attachCorruptMeta(sErr, KindRebase, dir+"/strategy_opts")
		}
		out.StrategyOpts = sopts
	}

	return nil
}

func (r *nativeReader) readAMDir(op Kind, requireCounts bool, allowEmptyQuiet bool) (*AMState, error) {
	am := &AMState{}

	nextVal, hasNext, err := r.readOptionalPositiveCount(op, "rebase-apply/next")
	if err != nil {
		return nil, err
	}
	if requireCounts && !hasNext {
		return nil, &CorruptStateError{
			Operation: op,
			Path:      "rebase-apply/next",
			Reason:    "missing required rebase-apply/next count",
		}
	}
	lastVal, hasLast, err := r.readOptionalPositiveCount(op, "rebase-apply/last")
	if err != nil {
		return nil, err
	}
	if requireCounts && !hasLast {
		return nil, &CorruptStateError{
			Operation: op,
			Path:      "rebase-apply/last",
			Reason:    "missing required rebase-apply/last count",
		}
	}
	am.Next = nextVal
	am.Last = lastVal

	if dirty, hasDirty, err := r.readTFBool(op, "rebase-apply/dirtyindex"); err != nil {
		return nil, err
	} else if hasDirty {
		am.DirtyIndex = dirty
	}
	if tw, hasTW, err := r.readTFBool(op, "rebase-apply/threeway"); err != nil {
		return nil, err
	} else if hasTW {
		am.ThreeWay = tw
	}
	if qBytes, hasQ, err := r.readRegularFile(op, "rebase-apply/quiet"); err != nil {
		return nil, err
	} else if hasQ {
		switch {
		case string(qBytes) == "t\n":
			am.Quiet = true
		case string(qBytes) == "f\n":
			am.Quiet = false
		case allowEmptyQuiet && len(qBytes) == 0:
			am.Quiet = false
		default:
			return nil, &CorruptStateError{
				Operation: op,
				Path:      "rebase-apply/quiet",
				Reason:    "expected \"t\\n\" or \"f\\n\" in rebase-apply/quiet",
			}
		}
	}
	if sign, hasSign, err := r.readTFBool(op, "rebase-apply/sign"); err != nil {
		return nil, err
	} else if hasSign {
		am.Sign = sign
	}
	if utf8Val, hasUTF8, err := r.readTFBool(op, "rebase-apply/utf8"); err != nil {
		return nil, err
	} else if hasUTF8 {
		am.UTF8 = utf8Val
		am.HasUTF8 = true
	}
	if mid, hasMID, err := r.readTFBool(op, "rebase-apply/messageid"); err != nil {
		return nil, err
	} else if hasMID {
		am.MessageID = mid
	}
	if rr, hasRR, err := r.readTFBool(op, "rebase-apply/rerere-autoupdate"); err != nil {
		return nil, err
	} else if hasRR {
		am.RerereAutoUpdate = rr
		am.HasRerereAutoUpdate = true
	}

	if keepBytes, ok, err := r.readRegularFile(op, "rebase-apply/keep"); err != nil {
		return nil, err
	} else if ok {
		switch string(keepBytes) {
		case "t\n":
			am.Keep = "t"
		case "f\n":
			am.Keep = "f"
		case "b\n":
			am.Keep = "b"
		default:
			return nil, &CorruptStateError{
				Operation: op,
				Path:      "rebase-apply/keep",
				Reason:    "keep must be \"t\\n\", \"f\\n\", or \"b\\n\"",
			}
		}
	}

	if scBytes, ok, err := r.readRegularFile(op, "rebase-apply/scissors"); err != nil {
		return nil, err
	} else if ok {
		switch string(scBytes) {
		case "":
			am.Scissors = ""
		case "t\n":
			am.Scissors = "t"
		case "f\n":
			am.Scissors = "f"
		default:
			return nil, &CorruptStateError{
				Operation: op,
				Path:      "rebase-apply/scissors",
				Reason:    "scissors must be empty, \"t\\n\", or \"f\\n\"",
			}
		}
	}

	if qcrBytes, ok, err := r.readRegularFile(op, "rebase-apply/quoted-cr"); err != nil {
		return nil, err
	} else if ok {
		switch string(qcrBytes) {
		case "":
			am.QuotedCR = ""
		case "nowarn\n":
			am.QuotedCR = "nowarn"
		case "warn\n":
			am.QuotedCR = "warn"
		case "strip\n":
			am.QuotedCR = "strip"
		default:
			return nil, &CorruptStateError{
				Operation: op,
				Path:      "rebase-apply/quoted-cr",
				Reason:    "quoted-cr must be empty, \"nowarn\\n\", \"warn\\n\", or \"strip\\n\"",
			}
		}
	}

	if aoBytes, ok, err := r.readRegularFile(op, "rebase-apply/apply-opt"); err != nil {
		return nil, err
	} else if ok {
		argv, aErr := ParseSingleQuotedArgv(aoBytes, false)
		if aErr != nil {
			return nil, attachCorruptMeta(aErr, op, "rebase-apply/apply-opt")
		}
		am.ApplyOpt = argv
	}

	if asBytes, ok, err := r.readRegularFile(op, "rebase-apply/author-script"); err != nil {
		return nil, err
	} else if ok {
		author, aErr := ParseAuthorScript(asBytes, true)
		if aErr != nil {
			return nil, attachCorruptMeta(aErr, op, "rebase-apply/author-script")
		}
		am.Author = &author
	}

	if safetyBytes, ok, err := r.readRegularFile(op, "rebase-apply/abort-safety"); err != nil {
		return nil, err
	} else if ok && len(safetyBytes) > 0 {
		id, pErr := parseFullIDLine(r.format, op, "rebase-apply/abort-safety", safetyBytes, false)
		if pErr != nil {
			return nil, pErr
		}
		am.AbortSafety = id
	}

	if origCommit, ok, err := r.readOptionalFullID(op, "rebase-apply/original-commit", false); err != nil {
		return nil, err
	} else if ok {
		am.OriginalCommit = origCommit
	}

	if rwBytes, ok, err := r.readRegularFile(op, "rebase-apply/rewritten"); err != nil {
		return nil, err
	} else if ok {
		pairs, pErr := parseRewrittenPairs(r.format, op, "rebase-apply/rewritten", rwBytes)
		if pErr != nil {
			return nil, pErr
		}
		am.Rewritten = pairs
	}

	if patchBytes, ok, err := r.readRegularFile(op, "rebase-apply/patch"); err != nil {
		return nil, err
	} else if ok {
		am.Patch = bytes.Clone(patchBytes)
		am.HasPatch = true
	}
	if pmiBytes, ok, err := r.readRegularFile(op, "rebase-apply/patch-merge-index"); err != nil {
		return nil, err
	} else if ok {
		am.PatchMergeIndex = bytes.Clone(pmiBytes)
	}
	if msgBytes, ok, err := r.readRegularFile(op, "rebase-apply/msg"); err != nil {
		return nil, err
	} else if ok {
		am.Msg = bytes.Clone(msgBytes)
	}
	if infoBytes, ok, err := r.readRegularFile(op, "rebase-apply/info"); err != nil {
		return nil, err
	} else if ok {
		am.Info = bytes.Clone(infoBytes)
	}
	if fcBytes, ok, err := r.readRegularFile(op, "rebase-apply/final-commit"); err != nil {
		return nil, err
	} else if ok {
		am.FinalCommit = bytes.Clone(fcBytes)
	}

	entries, err := r.tree.ReadDir(r.ctx, "rebase-apply")
	if err != nil {
		return nil, wrapStorageErr("rebase-apply", "readdir", err)
	}
	for _, ent := range entries {
		if ent.Kind != EntryRegular {
			continue
		}
		num, isMail := parsePaddedMailNumber(ent.Name)
		if !isMail {
			continue
		}
		mailBytes, err := r.tree.ReadFile(r.ctx, "rebase-apply/"+ent.Name)
		if err != nil {
			return nil, wrapStorageErr("rebase-apply/"+ent.Name, "read", err)
		}
		if am.Mails == nil {
			am.Mails = make(map[int][]byte)
		}
		am.Mails[num] = bytes.Clone(mailBytes)
	}

	return am, nil
}

func (r *nativeReader) readSequencerState(cpHead, revHead object.ID) (*SequencerState, error) {
	hasSeqDir, err := r.hasDirectory(KindCherryPick, "sequencer")
	if err != nil {
		return nil, err
	}
	if !hasSeqDir {
		if !cpHead.IsSet() && !revHead.IsSet() {
			return nil, nil
		}
		action := SequencerPick
		op := KindCherryPick
		if !cpHead.IsSet() {
			action = SequencerRevert
			op = KindRevert
		}
		ss := &SequencerState{
			Action:         action,
			HasDir:         false,
			CherryPickHead: cpHead,
			RevertHead:     revHead,
		}
		if msgBytes, ok, err := r.readRegularFile(op, "MERGE_MSG"); err != nil {
			return nil, err
		} else if ok {
			ss.MergeMsg = bytes.Clone(msgBytes)
		}
		return ss, nil
	}

	defaultOp := KindCherryPick
	if !cpHead.IsSet() && revHead.IsSet() {
		defaultOp = KindRevert
	}

	todoBytes, hasTodo, err := r.readRegularFile(defaultOp, "sequencer/todo")
	if err != nil {
		return nil, err
	}
	if !hasTodo {
		return nil, &CorruptStateError{
			Operation: defaultOp,
			Path:      "sequencer/todo",
			Reason:    "missing required sequencer/todo file",
		}
	}
	action, err := parseSequencerTodoAction(r.format, defaultOp, todoBytes)
	if err != nil {
		return nil, err
	}
	op := KindCherryPick
	if action == SequencerRevert {
		op = KindRevert
	}

	headID, err := r.readRequiredFullID(op, "sequencer/head", true)
	if err != nil {
		return nil, err
	}

	ss := &SequencerState{
		Action:         action,
		HasDir:         true,
		Head:           headID,
		Todo:           bytes.Clone(todoBytes),
		CherryPickHead: cpHead,
		RevertHead:     revHead,
	}

	if safetyBytes, ok, err := r.readRegularFile(op, "sequencer/abort-safety"); err != nil {
		return nil, err
	} else if ok {
		ss.HasAbortSafety = true
		if len(safetyBytes) > 0 {
			id, pErr := parseFullIDLine(r.format, op, "sequencer/abort-safety", safetyBytes, false)
			if pErr != nil {
				return nil, pErr
			}
			ss.AbortSafety = id
		}
	}

	if optsBytes, ok, err := r.readRegularFile(op, "sequencer/opts"); err != nil {
		return nil, err
	} else if ok {
		sopts, oErr := ParseSequencerOpts(optsBytes)
		if oErr != nil {
			return nil, attachSeqOptsMeta(oErr, op)
		}
		ss.Opts = sopts
		ss.HasOpts = true
	}

	if msgBytes, ok, err := r.readRegularFile(op, "MERGE_MSG"); err != nil {
		return nil, err
	} else if ok {
		ss.MergeMsg = bytes.Clone(msgBytes)
	}

	if quietBytes, ok, err := r.readRegularFile(op, "sequencer/quiet"); err != nil {
		return nil, err
	} else if ok {
		ss.AuxQuiet = bytes.Clone(quietBytes)
		ss.HasAuxQuiet = true
	}

	if authorBytes, ok, err := r.readRegularFile(op, "sequencer/author-script"); err != nil {
		return nil, err
	} else if ok {
		ss.AuxAuthorScript = bytes.Clone(authorBytes)
	}

	return ss, nil
}

func (r *nativeReader) readBisectState() (*BisectState, error) {
	logBytes, hasLog, err := r.readRegularFile(KindBisect, "BISECT_LOG")
	if err != nil || !hasLog {
		return nil, err
	}

	startBytes, hasStart, err := r.readRegularFile(KindBisect, "BISECT_START")
	if err != nil {
		return nil, err
	}
	if !hasStart {
		return nil, &CorruptStateError{
			Operation: KindBisect,
			Path:      "BISECT_START",
			Reason:    "missing required BISECT_START for active bisection",
		}
	}
	startLine, err := parseSingleLFLine(KindBisect, "BISECT_START", startBytes, false)
	if err != nil {
		return nil, err
	}

	bs := &BisectState{
		Start: startLine,
		Log:   bytes.Clone(logBytes),
	}

	if err := r.classifyBisectStart(startLine, bs); err != nil {
		return nil, err
	}

	if namesBytes, ok, err := r.readRegularFile(KindBisect, "BISECT_NAMES"); err != nil {
		return nil, err
	} else if ok {
		names, nErr := ParseSingleQuotedArgv(namesBytes, true)
		if nErr != nil {
			return nil, attachCorruptMeta(nErr, KindBisect, "BISECT_NAMES")
		}
		bs.Names = names
		bs.HasNames = true
	}

	if termsBytes, ok, err := r.readRegularFile(KindBisect, "BISECT_TERMS"); err != nil {
		return nil, err
	} else if ok {
		lines, tErr := parseNonEmptyLines(KindBisect, "BISECT_TERMS", termsBytes)
		if tErr != nil {
			return nil, tErr
		}
		if len(lines) != 2 || lines[0] == lines[1] {
			return nil, &CorruptStateError{
				Operation: KindBisect,
				Path:      "BISECT_TERMS",
				Reason:    "BISECT_TERMS must contain two distinct non-empty lines",
			}
		}
		bs.BadTerm = lines[0]
		bs.GoodTerm = lines[1]
		bs.HasTerms = true
	}

	if bs.AncestorsOK, err = r.readEmptyMarker(KindBisect, "BISECT_ANCESTORS_OK"); err != nil {
		return nil, err
	}

	if fpBytes, ok, err := r.readRegularFile(KindBisect, "BISECT_FIRST_PARENT"); err != nil {
		return nil, err
	} else if ok {
		if string(fpBytes) != "\n" {
			return nil, &CorruptStateError{
				Operation: KindBisect,
				Path:      "BISECT_FIRST_PARENT",
				Reason:    "BISECT_FIRST_PARENT must contain a single LF",
			}
		}
		bs.FirstParent = true
	}

	if rwfBytes, ok, err := r.readRegularFile(KindBisect, "BISECT_RESET_WHEN_FOUND"); err != nil {
		return nil, err
	} else if ok {
		switch string(rwfBytes) {
		case "original\n":
			bs.ResetWhenFound = "original"
		case "found\n":
			bs.ResetWhenFound = "found"
		default:
			return nil, &CorruptStateError{
				Operation: KindBisect,
				Path:      "BISECT_RESET_WHEN_FOUND",
				Reason:    "BISECT_RESET_WHEN_FOUND must be \"original\\n\" or \"found\\n\"",
			}
		}
	}

	if runBytes, ok, err := r.readRegularFile(KindBisect, "BISECT_RUN"); err != nil {
		return nil, err
	} else if ok {
		bs.Run = bytes.Clone(runBytes)
	}

	expRev, err := r.readRootID(KindBisect, "BISECT_EXPECTED_REV", false)
	if err != nil {
		return nil, err
	}
	bs.ExpectedRev = expRev

	bisectHead, err := r.readRootID(KindBisect, "BISECT_HEAD", false)
	if err != nil {
		return nil, err
	}
	bs.BisectHead = bisectHead

	return bs, nil
}

func (r *nativeReader) classifyBisectStart(startLine string, bs *BisectState) error {
	if id, isHex := parseLowerHexID(r.format, startLine); isHex {
		branchCandidate, err := reference.NewName("refs/heads/" + startLine)
		if err == nil {
			exists, lErr := r.branchRefExists(branchCandidate)
			if lErr != nil {
				return lErr
			}
			if exists {
				bs.StartBranch = branchCandidate
				return nil
			}
		}
		if id.IsNull() {
			return &CorruptStateError{
				Operation: KindBisect,
				Path:      "BISECT_START",
				Reason:    "BISECT_START cannot contain the null object ID",
			}
		}
		bs.StartCommit = id
		return nil
	}

	if startLine == "." || startLine == ".." || strings.HasPrefix(startLine, "/") || strings.HasSuffix(startLine, "/") || strings.Contains(startLine, "//") {
		return &CorruptStateError{
			Operation: KindBisect,
			Path:      "BISECT_START",
			Reason:    fmt.Sprintf("invalid starting branch name %q in BISECT_START", startLine),
		}
	}
	fullName := "refs/heads/" + startLine
	if strings.HasPrefix(startLine, "refs/heads/") {
		fullName = startLine
	}
	refName, err := reference.NewName(fullName)
	if err != nil {
		return &CorruptStateError{
			Operation: KindBisect,
			Path:      "BISECT_START",
			Reason:    "invalid starting branch reference framing in BISECT_START",
			Cause:     err,
		}
	}
	bs.StartBranch = refName
	return nil
}

func (r *nativeReader) branchRefExists(branch reference.Name) (bool, error) {
	if r.rawRefs != nil {
		_, err := r.rawRefs.Lookup(r.ctx, branch)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, reference.ErrNotExist) {
			return false, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		if errors.Is(err, reference.ErrCorrupt) {
			return false, &CorruptStateError{
				Operation: KindBisect,
				Path:      branch.String(),
				Reason:    "corrupt branch reference while disambiguating BISECT_START",
				Cause:     err,
			}
		}
		return false, wrapRefReadErr(branch.String(), "lookup", err)
	}
	return r.pathExists(branch.String())
}

func (r *nativeReader) readNotesMergeState() (*NotesMergeState, error) {
	destRef, hasNotesRef, err := r.readNotesMergeRef()
	if err != nil {
		return nil, err
	}

	partialID, err := r.readRootID(KindNotesMerge, "NOTES_MERGE_PARTIAL", false)
	if err != nil {
		return nil, err
	}

	hasWTDir, err := r.hasDirectory(KindNotesMerge, "NOTES_MERGE_WORKTREE")
	if err != nil {
		return nil, err
	}
	var conflictIDs []object.ID
	worktreeNonEmpty := false
	if hasWTDir {
		entries, dErr := r.tree.ReadDir(r.ctx, "NOTES_MERGE_WORKTREE")
		if dErr != nil {
			return nil, wrapStorageErr("NOTES_MERGE_WORKTREE", "readdir", dErr)
		}
		worktreeNonEmpty = len(entries) > 0
		for _, ent := range entries {
			if ent.Kind != EntryRegular {
				continue
			}
			if id, ok := parseLowerHexID(r.format, ent.Name); ok && !id.IsNull() {
				conflictIDs = append(conflictIDs, id)
			}
		}
		conflictIDs = object.NormalizeIDSet(conflictIDs)
	}

	if hasNotesRef {
		if !partialID.IsSet() {
			return nil, &CorruptStateError{
				Operation: KindNotesMerge,
				Path:      "NOTES_MERGE_PARTIAL",
				Reason:    "missing required NOTES_MERGE_PARTIAL for active notes merge",
			}
		}
		return &NotesMergeState{
			Incomplete:          false,
			Destination:         destRef,
			Partial:             partialID,
			WorktreeConflictIDs: conflictIDs,
		}, nil
	}

	if partialID.IsSet() || worktreeNonEmpty {
		return &NotesMergeState{
			Incomplete:          true,
			Partial:             partialID,
			WorktreeConflictIDs: conflictIDs,
		}, nil
	}

	return nil, nil
}

func (r *nativeReader) readNotesMergeRef() (reference.Name, bool, error) {
	if r.rawRefs != nil {
		v, err := r.rawRefs.Lookup(r.ctx, reference.RawName("NOTES_MERGE_REF"))
		if err != nil {
			if errors.Is(err, reference.ErrNotExist) {
				return reference.Name{}, false, nil
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return reference.Name{}, false, err
			}
			if errors.Is(err, reference.ErrCorrupt) {
				return reference.Name{}, false, &CorruptStateError{
					Operation: KindNotesMerge,
					Path:      "NOTES_MERGE_REF",
					Reason:    "corrupt NOTES_MERGE_REF",
					Cause:     err,
				}
			}
			return reference.Name{}, false, wrapRefReadErr("NOTES_MERGE_REF", "lookup", err)
		}
		if !v.IsSymbolic() {
			return reference.Name{}, false, &CorruptStateError{
				Operation: KindNotesMerge,
				Path:      "NOTES_MERGE_REF",
				Reason:    "NOTES_MERGE_REF must be a symbolic reference",
			}
		}
		target := v.Target()
		if !strings.HasPrefix(target.String(), "refs/") {
			return reference.Name{}, false, &CorruptStateError{
				Operation: KindNotesMerge,
				Path:      "NOTES_MERGE_REF",
				Reason:    fmt.Sprintf("NOTES_MERGE_REF target %q must start with \"refs/\"", target),
			}
		}
		return target, true, nil
	}

	raw, ok, err := r.readRegularFile(KindNotesMerge, "NOTES_MERGE_REF")
	if err != nil || !ok {
		return reference.Name{}, false, err
	}
	line, err := parseSingleLFLine(KindNotesMerge, "NOTES_MERGE_REF", raw, false)
	if err != nil {
		return reference.Name{}, false, err
	}
	if !strings.HasPrefix(line, "ref: ") {
		return reference.Name{}, false, &CorruptStateError{
			Operation: KindNotesMerge,
			Path:      "NOTES_MERGE_REF",
			Reason:    "NOTES_MERGE_REF must be encoded as symbolic \"ref: <target>\\n\"",
		}
	}
	targetStr := strings.TrimPrefix(line, "ref: ")
	if !strings.HasPrefix(targetStr, "refs/") || strings.TrimSpace(targetStr) != targetStr {
		return reference.Name{}, false, &CorruptStateError{
			Operation: KindNotesMerge,
			Path:      "NOTES_MERGE_REF",
			Reason:    fmt.Sprintf("invalid symbolic target %q in NOTES_MERGE_REF", targetStr),
		}
	}
	name, err := reference.NewName(targetStr)
	if err != nil {
		return reference.Name{}, false, &CorruptStateError{
			Operation: KindNotesMerge,
			Path:      "NOTES_MERGE_REF",
			Reason:    "invalid target name in NOTES_MERGE_REF",
			Cause:     err,
		}
	}
	return name, true, nil
}

func (r *nativeReader) readRootID(op Kind, name string, resolveSym bool) (object.ID, error) {
	if r.rawRefs != nil {
		refName := reference.RawName(name)
		if resolveSym {
			res, err := reference.ResolveWithOptions(r.ctx, r.rawRefs, refName, reference.ResolveOptions{Validator: reference.AllowAllValidator()})
			if err != nil {
				if errors.Is(err, reference.ErrNotExist) || errors.Is(err, reference.ErrUnresolvable) {
					return object.ID{}, nil
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return object.ID{}, err
				}
				if errors.Is(err, reference.ErrCorrupt) || errors.Is(err, reference.ErrInvalidName) {
					return object.ID{}, &CorruptStateError{
						Operation: op,
						Path:      name,
						Reason:    fmt.Sprintf("corrupt %s reference", name),
						Cause:     err,
					}
				}
				return object.ID{}, wrapRefReadErr(name, "resolve", err)
			}
			if res.Unborn || !res.ID.IsSet() {
				return object.ID{}, nil
			}
			if res.ID.Format() != r.format || res.ID.IsNull() {
				return object.ID{}, &CorruptStateError{
					Operation: op,
					Path:      name,
					Reason:    fmt.Sprintf("invalid resolved object ID in %s", name),
				}
			}
			return res.ID, nil
		}

		v, err := r.rawRefs.Lookup(r.ctx, refName)
		if err != nil {
			if errors.Is(err, reference.ErrNotExist) {
				return object.ID{}, nil
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return object.ID{}, err
			}
			if errors.Is(err, reference.ErrCorrupt) {
				return object.ID{}, &CorruptStateError{
					Operation: op,
					Path:      name,
					Reason:    fmt.Sprintf("corrupt %s reference", name),
					Cause:     err,
				}
			}
			return object.ID{}, wrapRefReadErr(name, "lookup", err)
		}
		if !v.IsDirect() {
			return object.ID{}, &CorruptStateError{
				Operation: op,
				Path:      name,
				Reason:    fmt.Sprintf("%s must be a direct object reference", name),
			}
		}
		id := v.TargetID()
		if id.Format() != r.format || id.IsNull() {
			return object.ID{}, &CorruptStateError{
				Operation: op,
				Path:      name,
				Reason:    fmt.Sprintf("invalid object ID in %s", name),
			}
		}
		return id, nil
	}

	if resolveSym {
		return r.resolveTreeLooseRef(op, name)
	}
	id, _, err := r.readOptionalFullID(op, name, false)
	return id, err
}

func (r *nativeReader) resolveTreeLooseRef(op Kind, startName string) (object.ID, error) {
	visited := map[string]struct{}{startName: {}}
	cur := startName
	for steps := 0; steps <= 64; steps++ {
		raw, ok, err := r.readRegularFile(op, cur)
		if err != nil {
			return object.ID{}, err
		}
		if !ok {
			return object.ID{}, nil
		}
		if bytes.HasPrefix(raw, []byte("ref: ")) {
			line, lErr := parseSingleLFLine(op, cur, raw, false)
			if lErr != nil {
				return object.ID{}, lErr
			}
			next := strings.TrimPrefix(line, "ref: ")
			if next == "" || strings.TrimSpace(next) != next {
				return object.ID{}, &CorruptStateError{
					Operation: op,
					Path:      cur,
					Reason:    "invalid symbolic target in loose reference",
				}
			}
			if _, seen := visited[next]; seen {
				return object.ID{}, nil
			}
			visited[next] = struct{}{}
			cur = next
			continue
		}
		return parseFullIDLine(r.format, op, cur, raw, false)
	}
	return object.ID{}, nil
}

func (r *nativeReader) pathExists(path string) (bool, error) {
	_, err := r.tree.Lstat(r.ctx, path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, ErrNoEntry) {
		return false, nil
	}
	return false, wrapStorageErr(path, "lstat", err)
}

func (r *nativeReader) hasDirectory(op Kind, path string) (bool, error) {
	info, err := r.tree.Lstat(r.ctx, path)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return false, nil
		}
		return false, wrapStorageErr(path, "lstat", err)
	}
	if info.Kind != EntryDir {
		return false, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("expected directory at %q, found %s", path, info.Kind),
		}
	}
	return true, nil
}

func (r *nativeReader) readRegularFile(op Kind, path string) ([]byte, bool, error) {
	info, err := r.tree.Lstat(r.ctx, path)
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return nil, false, nil
		}
		return nil, false, wrapStorageErr(path, "lstat", err)
	}
	if info.Kind != EntryRegular {
		return nil, false, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("expected regular file at %q, found %s", path, info.Kind),
		}
	}
	data, err := r.tree.ReadFile(r.ctx, path)
	if err != nil {
		return nil, false, wrapStorageErr(path, "read", err)
	}
	return data, true, nil
}

func (r *nativeReader) readEmptyMarker(op Kind, path string) (bool, error) {
	data, ok, err := r.readRegularFile(op, path)
	if err != nil || !ok {
		return false, err
	}
	if len(data) != 0 {
		return false, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("marker file %q must be empty", path),
		}
	}
	return true, nil
}

func (r *nativeReader) readTFBool(op Kind, path string) (bool, bool, error) {
	data, ok, err := r.readRegularFile(op, path)
	if err != nil || !ok {
		return false, false, err
	}
	switch string(data) {
	case "t\n":
		return true, true, nil
	case "f\n":
		return false, true, nil
	default:
		return false, false, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("expected \"t\\n\" or \"f\\n\" in %q", path),
		}
	}
}

func (r *nativeReader) readRequiredHeadName(path string) (string, bool, error) {
	data, ok, err := r.readRegularFile(KindRebase, path)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, &CorruptStateError{
			Operation: KindRebase,
			Path:      path,
			Reason:    fmt.Sprintf("missing required %s", path),
		}
	}
	line, err := parseSingleLFLine(KindRebase, path, data, false)
	if err != nil {
		return "", false, err
	}
	if line == "detached HEAD" {
		return line, true, nil
	}
	if !strings.HasPrefix(line, "refs/") {
		return "", false, &CorruptStateError{
			Operation: KindRebase,
			Path:      path,
			Reason:    fmt.Sprintf("head-name %q must be \"detached HEAD\" or a full refs/* name", line),
		}
	}
	if _, err := reference.NewName(line); err != nil {
		return "", false, &CorruptStateError{
			Operation: KindRebase,
			Path:      path,
			Reason:    "invalid reference framing in head-name",
			Cause:     err,
		}
	}
	return line, false, nil
}

func (r *nativeReader) readRequiredFullID(op Kind, path string, allowNull bool) (object.ID, error) {
	data, ok, err := r.readRegularFile(op, path)
	if err != nil {
		return object.ID{}, err
	}
	if !ok {
		return object.ID{}, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("missing required %s", path),
		}
	}
	return parseFullIDLine(r.format, op, path, data, allowNull)
}

func (r *nativeReader) readOptionalFullID(op Kind, path string, allowNull bool) (object.ID, bool, error) {
	data, ok, err := r.readRegularFile(op, path)
	if err != nil || !ok {
		return object.ID{}, false, err
	}
	id, err := parseFullIDLine(r.format, op, path, data, allowNull)
	if err != nil {
		return object.ID{}, false, err
	}
	return id, true, nil
}

func (r *nativeReader) readOptionalPositiveCount(op Kind, path string) (int, bool, error) {
	data, ok, err := r.readRegularFile(op, path)
	if err != nil || !ok {
		return 0, false, err
	}
	line, err := parseSingleLFLine(op, path, data, false)
	if err != nil {
		return 0, false, err
	}
	n, err := parsePositiveInt32(line)
	if err != nil {
		return 0, false, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("invalid positive decimal count %q", line),
			Cause:     err,
		}
	}
	return n, true, nil
}

func parseSingleLFLine(op Kind, path string, data []byte, allowEmpty bool) (string, error) {
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return "", &CorruptStateError{
			Operation: op,
			Path:      path,
			Offset:    int64(len(data)),
			Reason:    fmt.Sprintf("%s missing trailing LF", path),
		}
	}
	body := data[:len(data)-1]
	if !allowEmpty && len(body) == 0 {
		return "", &CorruptStateError{
			Operation: op,
			Path:      path,
			Offset:    0,
			Reason:    fmt.Sprintf("%s must not be empty", path),
		}
	}
	for i, b := range body {
		if b == 0 || b == '\n' || b == '\r' {
			return "", &CorruptStateError{
				Operation: op,
				Path:      path,
				Offset:    int64(i),
				Reason:    fmt.Sprintf("unexpected control byte 0x%02x in %s", b, path),
			}
		}
	}
	return string(body), nil
}

func parseNonEmptyLines(op Kind, path string, data []byte) ([]string, error) {
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return nil, &CorruptStateError{
			Operation: op,
			Path:      path,
			Offset:    int64(len(data)),
			Reason:    fmt.Sprintf("%s must be non-empty and end with LF", path),
		}
	}
	var out []string
	offset := 0
	for offset < len(data) {
		nl := bytes.IndexByte(data[offset:], '\n')
		line := data[offset : offset+nl]
		if len(line) == 0 {
			return nil, &CorruptStateError{
				Operation: op,
				Path:      path,
				Offset:    int64(offset),
				Reason:    fmt.Sprintf("empty line in %s", path),
			}
		}
		for i, b := range line {
			if b == 0 || b == '\r' {
				return nil, &CorruptStateError{
					Operation: op,
					Path:      path,
					Offset:    int64(offset + i),
					Reason:    fmt.Sprintf("unexpected control byte in %s", path),
				}
			}
		}
		out = append(out, string(line))
		offset += nl + 1
	}
	return out, nil
}

func parseLowerHexID(format object.Format, hexStr string) (object.ID, bool) {
	if !format.Valid() || len(hexStr) != format.HexSize() {
		return object.ID{}, false
	}
	for i := 0; i < len(hexStr); i++ {
		b := hexStr[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return object.ID{}, false
		}
	}
	id, err := object.ParseID(format, hexStr)
	if err != nil {
		return object.ID{}, false
	}
	return id, true
}

func parseFullIDLine(format object.Format, op Kind, path string, data []byte, allowNull bool) (object.ID, error) {
	wantLen := format.HexSize() + 1
	if len(data) != wantLen || data[len(data)-1] != '\n' {
		return object.ID{}, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("expected %d-char lowercase hex object ID + LF in %s", format.HexSize(), path),
		}
	}
	id, ok := parseLowerHexID(format, string(data[:format.HexSize()]))
	if !ok {
		return object.ID{}, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("invalid lowercase hex object ID in %s", path),
		}
	}
	if !allowNull && id.IsNull() {
		return object.ID{}, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("unexpected null object ID in %s", path),
		}
	}
	return id, nil
}

func parseFullIDLines(format object.Format, op Kind, path string, data []byte, requireNonEmpty bool) ([]object.ID, error) {
	if len(data) == 0 {
		if requireNonEmpty {
			return nil, &CorruptStateError{
				Operation: op,
				Path:      path,
				Reason:    fmt.Sprintf("%s must contain at least one object ID", path),
			}
		}
		return nil, nil
	}
	lineLen := format.HexSize() + 1
	if len(data)%lineLen != 0 {
		return nil, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("%s length is not a multiple of full-id line width", path),
		}
	}
	count := len(data) / lineLen
	out := make([]object.ID, 0, count)
	for i := range count {
		start := i * lineLen
		id, err := parseFullIDLine(format, op, path, data[start:start+lineLen], false)
		if err != nil {
			if ce, ok := err.(*CorruptStateError); ok {
				ce.Offset = int64(start)
			}
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

func parseCurrentFixups(format object.Format, path string, data []byte) ([]FixupRecord, error) {
	if len(data) == 0 {
		return nil, &CorruptStateError{
			Operation: KindRebase,
			Path:      path,
			Reason:    "empty current-fixups file",
		}
	}
	if data[len(data)-1] == '\n' {
		return nil, &CorruptStateError{
			Operation: KindRebase,
			Path:      path,
			Offset:    int64(len(data) - 1),
			Reason:    "current-fixups must not end with trailing LF",
		}
	}

	rawLines := bytes.Split(data, []byte{'\n'})
	out := make([]FixupRecord, 0, len(rawLines))
	offset := 0
	for _, rawLine := range rawLines {
		line := string(rawLine)
		var kind FixupKind
		var idHex string
		switch {
		case strings.HasPrefix(line, "squash "):
			kind = FixupSquash
			idHex = strings.TrimPrefix(line, "squash ")
		case strings.HasPrefix(line, "fixup -c "):
			kind = FixupFixupAmendMessage
			idHex = strings.TrimPrefix(line, "fixup -c ")
		case strings.HasPrefix(line, "fixup "):
			kind = FixupFixup
			idHex = strings.TrimPrefix(line, "fixup ")
		default:
			return nil, &CorruptStateError{
				Operation: KindRebase,
				Path:      path,
				Offset:    int64(offset),
				Reason:    fmt.Sprintf("invalid fixup record %q", line),
			}
		}
		id, ok := parseLowerHexID(format, idHex)
		if !ok || id.IsNull() {
			return nil, &CorruptStateError{
				Operation: KindRebase,
				Path:      path,
				Offset:    int64(offset),
				Reason:    fmt.Sprintf("invalid object ID in fixup record %q", line),
			}
		}
		out = append(out, FixupRecord{Kind: kind, ID: id})
		offset += len(rawLine) + 1
	}
	return out, nil
}

func parseRewrittenPairs(format object.Format, op Kind, path string, data []byte) ([]RewrittenPair, error) {
	if len(data) == 0 {
		return nil, nil
	}
	hexLen := format.HexSize()
	lineLen := hexLen + 1 + hexLen + 1
	if len(data)%lineLen != 0 {
		return nil, &CorruptStateError{
			Operation: op,
			Path:      path,
			Reason:    fmt.Sprintf("invalid record width in %s", path),
		}
	}
	count := len(data) / lineLen
	out := make([]RewrittenPair, 0, count)
	for i := range count {
		start := i * lineLen
		rec := data[start : start+lineLen]
		if rec[hexLen] != ' ' || rec[lineLen-1] != '\n' {
			return nil, &CorruptStateError{
				Operation: op,
				Path:      path,
				Offset:    int64(start),
				Reason:    fmt.Sprintf("malformed old/new mapping line in %s", path),
			}
		}
		oldID, okOld := parseLowerHexID(format, string(rec[:hexLen]))
		newID, okNew := parseLowerHexID(format, string(rec[hexLen+1:lineLen-1]))
		if !okOld || !okNew || oldID.IsNull() || newID.IsNull() {
			return nil, &CorruptStateError{
				Operation: op,
				Path:      path,
				Offset:    int64(start),
				Reason:    fmt.Sprintf("invalid object ID in %s", path),
			}
		}
		out = append(out, RewrittenPair{OldID: oldID, NewID: newID})
	}
	return out, nil
}

func parseUpdateRefs(format object.Format, path string, data []byte) ([]UpdateRefRecord, error) {
	if len(data) == 0 {
		return nil, &CorruptStateError{
			Operation: KindRebase,
			Path:      path,
			Reason:    "empty update-refs file (absent file denotes no targets)",
		}
	}
	lines, err := parseNonEmptyLines(KindRebase, path, data)
	if err != nil {
		return nil, err
	}
	if len(lines)%3 != 0 {
		return nil, &CorruptStateError{
			Operation: KindRebase,
			Path:      path,
			Reason:    "update-refs line count is not a multiple of 3",
		}
	}

	out := make([]UpdateRefRecord, 0, len(lines)/3)
	for i := 0; i < len(lines); i += 3 {
		refStr, beforeStr, afterStr := lines[i], lines[i+1], lines[i+2]
		if !strings.HasPrefix(refStr, "refs/") {
			return nil, &CorruptStateError{
				Operation: KindRebase,
				Path:      path,
				Reason:    fmt.Sprintf("update-refs target %q must be a full refs/* name", refStr),
			}
		}
		refName, nErr := reference.NewName(refStr)
		if nErr != nil {
			return nil, &CorruptStateError{
				Operation: KindRebase,
				Path:      path,
				Reason:    "invalid reference name in update-refs",
				Cause:     nErr,
			}
		}
		if len(out) > 0 && reference.Compare(out[len(out)-1].Ref, refName) >= 0 {
			return nil, &CorruptStateError{
				Operation: KindRebase,
				Path:      path,
				Reason:    "update-refs records must be strictly sorted by reference name",
			}
		}
		beforeID, okBefore := parseLowerHexID(format, beforeStr)
		afterID, okAfter := parseLowerHexID(format, afterStr)
		if !okBefore || !okAfter {
			return nil, &CorruptStateError{
				Operation: KindRebase,
				Path:      path,
				Reason:    "invalid object ID in update-refs",
			}
		}
		out = append(out, UpdateRefRecord{
			Ref:      refName,
			BeforeID: beforeID,
			AfterID:  afterID,
		})
	}
	return out, nil
}

func parseRefNameLines(op Kind, path string, data []byte) ([]reference.Name, error) {
	lines, err := parseNonEmptyLines(op, path, data)
	if err != nil {
		return nil, err
	}
	out := make([]reference.Name, 0, len(lines))
	for _, line := range lines {
		if !strings.HasPrefix(line, "refs/") {
			return nil, &CorruptStateError{
				Operation: op,
				Path:      path,
				Reason:    fmt.Sprintf("reference %q in %s must start with \"refs/\"", line, path),
			}
		}
		name, err := reference.NewName(line)
		if err != nil {
			return nil, &CorruptStateError{
				Operation: op,
				Path:      path,
				Reason:    fmt.Sprintf("invalid reference %q in %s", line, path),
				Cause:     err,
			}
		}
		out = append(out, name)
	}
	return out, nil
}

func parseSequencerTodoAction(format object.Format, defaultOp Kind, data []byte) (SequencerAction, error) {
	if len(data) == 0 {
		return 0, &CorruptStateError{
			Operation: defaultOp,
			Path:      "sequencer/todo",
			Reason:    "empty sequencer/todo",
		}
	}
	if nul := bytes.IndexByte(data, 0); nul >= 0 {
		return 0, &CorruptStateError{
			Operation: defaultOp,
			Path:      "sequencer/todo",
			Offset:    int64(nul),
			Reason:    "unexpected NUL byte in sequencer/todo",
		}
	}
	if data[len(data)-1] != '\n' {
		return 0, &CorruptStateError{
			Operation: defaultOp,
			Path:      "sequencer/todo",
			Offset:    int64(len(data)),
			Reason:    "sequencer/todo missing trailing LF",
		}
	}

	var firstAction SequencerAction
	offset := 0
	for offset < len(data) {
		nl := bytes.IndexByte(data[offset:], '\n')
		rawLine := data[offset : offset+nl]
		if len(rawLine) > 0 && rawLine[len(rawLine)-1] == '\r' {
			return 0, &CorruptStateError{
				Operation: defaultOp,
				Path:      "sequencer/todo",
				Offset:    int64(offset + len(rawLine) - 1),
				Reason:    "unexpected CR in sequencer/todo",
			}
		}
		trimmed := strings.TrimLeft(string(rawLine), " \t")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			offset += nl + 1
			continue
		}

		cmd, rest := splitTodoToken(trimmed)
		var lineAction SequencerAction
		switch cmd {
		case "pick", "p":
			lineAction = SequencerPick
		case "revert":
			lineAction = SequencerRevert
		default:
			op := defaultOp
			if firstAction == SequencerPick {
				op = KindCherryPick
			} else if firstAction == SequencerRevert {
				op = KindRevert
			}
			return 0, &UnknownOperationError{
				Operation: op,
				Paths:     []string{"sequencer/todo"},
				Feature:   cmd,
				Reason:    fmt.Sprintf("unsupported command %q in sequencer/todo", cmd),
			}
		}

		rest = strings.TrimLeft(rest, " \t")
		oidTok, _ := splitTodoToken(rest)
		if !isValidAbbrevOrFullHex(format, oidTok) {
			op := KindCherryPick
			if lineAction == SequencerRevert {
				op = KindRevert
			}
			return 0, &CorruptStateError{
				Operation: op,
				Path:      "sequencer/todo",
				Offset:    int64(offset),
				Reason:    fmt.Sprintf("invalid commit ID argument %q for %s in sequencer/todo", oidTok, cmd),
			}
		}

		if firstAction == 0 {
			firstAction = lineAction
		} else if lineAction != firstAction {
			op := KindCherryPick
			if firstAction == SequencerRevert {
				op = KindRevert
			}
			return 0, &CorruptStateError{
				Operation: op,
				Path:      "sequencer/todo",
				Offset:    int64(offset),
				Reason:    fmt.Sprintf("mixed %s command during %s sequence in sequencer/todo", cmd, op),
			}
		}
		offset += nl + 1
	}

	if firstAction == 0 {
		return 0, &CorruptStateError{
			Operation: defaultOp,
			Path:      "sequencer/todo",
			Reason:    "sequencer/todo contains no pick or revert commands",
		}
	}
	return firstAction, nil
}

func splitTodoToken(s string) (string, string) {
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			return s[:i], s[i:]
		}
	}
	return s, ""
}

func isValidAbbrevOrFullHex(format object.Format, tok string) bool {
	if len(tok) < 4 || len(tok) > format.HexSize() {
		return false
	}
	allZero := true
	for i := 0; i < len(tok); i++ {
		b := tok[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')) {
			return false
		}
		if b != '0' {
			allZero = false
		}
	}
	if len(tok) == format.HexSize() && allZero {
		return false
	}
	return true
}

func parsePaddedMailNumber(name string) (int, bool) {
	if len(name) < 4 {
		return 0, false
	}
	for i := 0; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return 0, false
		}
	}
	trimmed := strings.TrimLeft(name, "0")
	if trimmed == "" {
		return 0, false
	}
	n, err := parsePositiveInt32(trimmed)
	if err != nil {
		return 0, false
	}
	if fmt.Sprintf("%04d", n) != name {
		return 0, false
	}
	return n, true
}

func attachCorruptMeta(err error, op Kind, path string) error {
	var ce *CorruptStateError
	if errors.As(err, &ce) && ce != nil {
		cp := *ce
		cp.Operation = op
		cp.Path = path
		return &cp
	}
	return &CorruptStateError{
		Operation: op,
		Path:      path,
		Reason:    err.Error(),
		Cause:     err,
	}
}

func attachSeqOptsMeta(err error, op Kind) error {
	var uo *UnknownOperationError
	if errors.As(err, &uo) && uo != nil {
		cp := *uo
		cp.Operation = op
		cp.Paths = slices.Clone(uo.Paths)
		if len(cp.Paths) == 0 {
			cp.Paths = []string{"sequencer/opts"}
		}
		return &cp
	}
	return attachCorruptMeta(err, op, "sequencer/opts")
}

func isNonStorageRefError(err error) bool {
	for _, target := range []error{
		reference.ErrInvalidName,
		reference.ErrUnresolvable,
		reference.ErrNotExist,
		reference.ErrAlreadyExists,
		reference.ErrWrongOldValue,
		reference.ErrInvalidNewValue,
		reference.ErrExpectedSymbolic,
		reference.ErrDuplicateUpdate,
		reference.ErrNameConflict,
		reference.ErrCaseConflict,
		reference.ErrLockHeld,
		reference.ErrMigrationRefused,
		reference.ErrHookRefused,
		reference.ErrOutcomeUnknown,
		reference.ErrCapabilityUnavailable,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func wrapRefReadErr(path, op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if !errors.Is(err, reference.ErrStorageFailure) && isNonStorageRefError(err) {
		return err
	}
	return wrapStorageErr(path, op, err)
}

func wrapStorageErr(path, op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, ErrOutsideRoot) {
		var ore *OutsideRootError
		if errors.As(err, &ore) && ore != nil {
			return err
		}
		return &OutsideRootError{
			Path:  path,
			Op:    op,
			Cause: err,
		}
	}
	var sf *StorageFailureError
	if errors.As(err, &sf) && sf != nil {
		return sf
	}
	return &StorageFailureError{
		Path:  path,
		Op:    op,
		Cause: err,
	}
}
