package statefiles

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// StateEditKind classifies one administrative file or directory operation in a
// [StateMutationPlan].
type StateEditKind uint8

const (
	// StateEditWriteAtomic atomically writes Data to Path.
	StateEditWriteAtomic StateEditKind = iota + 1
	// StateEditWriteLocked writes Data to Path under exclusive `<Path>.lock`.
	StateEditWriteLocked
	// StateEditRemoveFile removes file Path if present.
	StateEditRemoveFile
	// StateEditMkdirAll ensures directory Path exists.
	StateEditMkdirAll
	// StateEditRemoveDirAll removes directory subtree Path if present.
	StateEditRemoveDirAll
	// StateEditSyncDir fsyncs directory Path if present.
	StateEditSyncDir
)

// Valid reports whether k is a recognized [StateEditKind].
func (k StateEditKind) Valid() bool {
	return k >= StateEditWriteAtomic && k <= StateEditSyncDir
}

// String returns the human-readable name of k.
func (k StateEditKind) String() string {
	switch k {
	case StateEditWriteAtomic:
		return "write-atomic"
	case StateEditWriteLocked:
		return "write-locked"
	case StateEditRemoveFile:
		return "remove-file"
	case StateEditMkdirAll:
		return "mkdir-all"
	case StateEditRemoveDirAll:
		return "remove-dir-all"
	case StateEditSyncDir:
		return "sync-dir"
	default:
		return fmt.Sprintf("StateEditKind(%d)", uint8(k))
	}
}

// StateFileEdit describes one administrative file or directory mutation in a
// [StateMutationPlan].
type StateFileEdit struct {
	Kind StateEditKind
	Path string
	Data []byte
}

// StateMutationStep is one ordered step in a [StateMutationPlan]: either an
// administrative file/directory edit (`IsRefUpdate == false`) or a reference
// update (`IsRefUpdate == true`).
type StateMutationStep struct {
	IsRefUpdate     bool
	FileEdit        StateFileEdit
	RefUpdate       reference.Update
	SkipObjectCheck bool
}

// StateMutationPlan is an immutable, pure sequence of administrative file edits
// and reference updates preserving exact native write/withdraw ordering without
// touching storage during planning.
type StateMutationPlan struct {
	steps []StateMutationStep
}

// Steps returns a defensive copy of all ordered steps in p.
func (p StateMutationPlan) Steps() []StateMutationStep {
	if len(p.steps) == 0 {
		return nil
	}
	out := make([]StateMutationStep, len(p.steps))
	for i, s := range p.steps {
		s.FileEdit.Data = bytes.Clone(s.FileEdit.Data)
		out[i] = s
	}
	return out
}

// FileEdits returns all administrative file and directory edits in p in
// execution order.
func (p StateMutationPlan) FileEdits() []StateFileEdit {
	var out []StateFileEdit
	for _, s := range p.steps {
		if !s.IsRefUpdate {
			fe := s.FileEdit
			fe.Data = bytes.Clone(fe.Data)
			out = append(out, fe)
		}
	}
	return out
}

// RefUpdates returns all reference updates in p in execution order.
func (p StateMutationPlan) RefUpdates() []reference.Update {
	var out []reference.Update
	for _, s := range p.steps {
		if s.IsRefUpdate {
			out = append(out, s.RefUpdate)
		}
	}
	return out
}

// HasFileEdits reports whether p contains at least one file or directory edit.
func (p StateMutationPlan) HasFileEdits() bool {
	for _, s := range p.steps {
		if !s.IsRefUpdate {
			return true
		}
	}
	return false
}

// HasRefUpdates reports whether p contains at least one reference update.
func (p StateMutationPlan) HasRefUpdates() bool {
	for _, s := range p.steps {
		if s.IsRefUpdate {
			return true
		}
	}
	return false
}

type planBuilder struct {
	steps []StateMutationStep
}

func (b *planBuilder) writeAtomic(path string, data []byte) {
	b.steps = append(b.steps, StateMutationStep{
		FileEdit: StateFileEdit{Kind: StateEditWriteAtomic, Path: path, Data: bytes.Clone(data)},
	})
}

func (b *planBuilder) writeLocked(path string, data []byte) {
	b.steps = append(b.steps, StateMutationStep{
		FileEdit: StateFileEdit{Kind: StateEditWriteLocked, Path: path, Data: bytes.Clone(data)},
	})
}

func (b *planBuilder) removeFile(path string) {
	b.steps = append(b.steps, StateMutationStep{
		FileEdit: StateFileEdit{Kind: StateEditRemoveFile, Path: path},
	})
}

func (b *planBuilder) mkdirAll(path string) {
	b.steps = append(b.steps, StateMutationStep{
		FileEdit: StateFileEdit{Kind: StateEditMkdirAll, Path: path},
	})
}

func (b *planBuilder) removeDirAll(path string) {
	b.steps = append(b.steps, StateMutationStep{
		FileEdit: StateFileEdit{Kind: StateEditRemoveDirAll, Path: path},
	})
}

func (b *planBuilder) syncDir(path string) {
	b.steps = append(b.steps, StateMutationStep{
		FileEdit: StateFileEdit{Kind: StateEditSyncDir, Path: path},
	})
}

func (b *planBuilder) setDirectRef(name string, id object.ID) {
	b.steps = append(b.steps, StateMutationStep{
		IsRefUpdate:     true,
		SkipObjectCheck: true,
		RefUpdate: reference.Update{
			Name:    reference.RawName(name),
			Old:     reference.ExpectAny(),
			New:     reference.SetDirect(id),
			NoDeref: true,
		},
	})
}

func (b *planBuilder) setSymbolicRef(name string, target reference.Name) {
	b.steps = append(b.steps, StateMutationStep{
		IsRefUpdate:     true,
		SkipObjectCheck: true,
		RefUpdate: reference.Update{
			Name:    reference.RawName(name),
			Old:     reference.ExpectAny(),
			New:     reference.SetSymbolic(target),
			NoDeref: true,
		},
	})
}

func (b *planBuilder) deleteRef(name string) {
	b.steps = append(b.steps, StateMutationStep{
		IsRefUpdate: true,
		RefUpdate: reference.Update{
			Name:    reference.RawName(name),
			Old:     reference.ExpectAny(),
			New:     reference.Delete(),
			NoDeref: true,
		},
	})
}

func (b *planBuilder) build() StateMutationPlan {
	return StateMutationPlan{steps: b.steps}
}

// ApplyStateMutationPlan executes plan in exact step order over tree and refs,
// requiring non-nil tree when file edits are present and non-nil refs when
// reference updates are present. Reference updates are never written as loose
// files into tree.
func ApplyStateMutationPlan(
	ctx context.Context,
	tree WritableStateTree,
	refs reference.Updater,
	plan StateMutationPlan,
	waitBound time.Duration,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in ApplyStateMutationPlan is misuse")
	}
	if waitBound < 0 {
		return &InvalidOptionsError{Field: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	if plan.HasFileEdits() && tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	if plan.HasRefUpdates() && refs == nil {
		return &InvalidOptionsError{Field: "Refs", Reason: "non-nil reference.Updater is required when reference updates are emitted"}
	}
	for i, step := range plan.steps {
		if !step.IsRefUpdate && !step.FileEdit.Kind.Valid() {
			return &InvalidOptionsError{
				Field:  fmt.Sprintf("Steps[%d].FileEdit.Kind", i),
				Reason: fmt.Sprintf("unknown StateEditKind %d", uint8(step.FileEdit.Kind)),
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	raw := rawRefUpdater(refs)
	for i := 0; i < len(plan.steps); i++ {
		step := plan.steps[i]
		if step.IsRefUpdate {
			if _, uErr := raw.Update(ctx, reference.Batch{
				SkipObjectCheck: step.SkipObjectCheck,
				Updates:         []reference.Update{step.RefUpdate},
			}); uErr != nil {
				op := "update"
				if step.RefUpdate.New.Kind() == reference.UpdateDelete {
					op = "delete"
				}
				return wrapRefReadErr(step.RefUpdate.Name.String(), op, uErr)
			}
			continue
		}
		fe := step.FileEdit
		switch fe.Kind {
		case StateEditWriteAtomic:
			if err := writeAtomicWrapped(ctx, tree, fe.Path, fe.Data); err != nil {
				return err
			}
		case StateEditWriteLocked:
			if err := writeLockedFile(ctx, tree, fe.Path, fe.Data, waitBound); err != nil {
				return err
			}
		case StateEditRemoveFile:
			if err := removeFileIfExists(ctx, tree, fe.Path); err != nil {
				return err
			}
		case StateEditMkdirAll:
			if err := tree.MkdirAll(ctx, fe.Path); err != nil {
				return wrapWriteErr(fe.Path, "mkdir", err)
			}
		case StateEditRemoveDirAll:
			if err := removeDirIfExists(ctx, tree, fe.Path); err != nil {
				return err
			}
		case StateEditSyncDir:
			if err := syncDirWrapped(ctx, tree, fe.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

// PlanWriteMergeState builds the pure [StateMutationPlan] for [WriteMergeState].
func PlanWriteMergeState(format object.Format, ms MergeState) (StateMutationPlan, error) {
	if !format.Valid() {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Format", Reason: "valid object.Format (SHA-1 or SHA-256) is required"}
	}
	isSquashOnly := len(ms.Heads) == 0 && len(ms.SquashMessage) > 0
	if !isSquashOnly && len(ms.Heads) == 0 {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Heads", Reason: "non-squash MergeState requires at least one MERGE_HEAD"}
	}
	var mhBuf bytes.Buffer
	for i, h := range ms.Heads {
		line, fErr := formatIDLine(format, fmt.Sprintf("Heads[%d]", i), h, false)
		if fErr != nil {
			return StateMutationPlan{}, fErr
		}
		mhBuf.Write(line)
	}
	if ms.OrigHead.IsSet() {
		if _, err := formatIDLine(format, "ORIG_HEAD", ms.OrigHead, false); err != nil {
			return StateMutationPlan{}, err
		}
	}
	if ms.AutoMerge.IsSet() {
		if _, err := formatIDLine(format, "AUTO_MERGE", ms.AutoMerge, false); err != nil {
			return StateMutationPlan{}, err
		}
	}
	if ms.AutoStash.IsSet() {
		if _, err := formatIDLine(format, "MERGE_AUTOSTASH", ms.AutoStash, false); err != nil {
			return StateMutationPlan{}, err
		}
	}

	var b planBuilder
	if ms.OrigHead.IsSet() {
		b.setDirectRef("ORIG_HEAD", ms.OrigHead)
	}
	if ms.AutoMerge.IsSet() {
		b.setDirectRef("AUTO_MERGE", ms.AutoMerge)
	}
	if ms.AutoStash.IsSet() {
		b.setDirectRef("MERGE_AUTOSTASH", ms.AutoStash)
	}
	if len(ms.SquashMessage) > 0 {
		b.writeAtomic("SQUASH_MSG", ms.SquashMessage)
	}
	if len(ms.Heads) > 0 {
		b.writeAtomic("MERGE_HEAD", mhBuf.Bytes())
		if ms.HasMode || ms.NoFF {
			var modeBytes []byte
			if ms.NoFF {
				modeBytes = []byte("no-ff")
			}
			b.writeAtomic("MERGE_MODE", modeBytes)
		}
	}
	if ms.HasMessage || len(ms.Message) > 0 {
		b.writeAtomic("MERGE_MSG", ms.Message)
	}
	b.syncDir(".")
	return b.build(), nil
}

// PlanConcludeMergeState builds the pure [StateMutationPlan] for [ConcludeMergeState].
func PlanConcludeMergeState() StateMutationPlan {
	return PlanClearMergeState(false)
}

// PlanClearMergeState builds the pure [StateMutationPlan] for [ClearMergeState].
func PlanClearMergeState(clearAutoStash bool) StateMutationPlan {
	var b planBuilder
	for _, f := range []string{"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE", "SQUASH_MSG"} {
		b.removeFile(f)
	}
	b.deleteRef("AUTO_MERGE")
	b.syncDir(".")
	if clearAutoStash {
		b.deleteRef("MERGE_AUTOSTASH")
		b.syncDir(".")
	}
	return b.build()
}

func planRebaseOptionsFiles(b *planBuilder, dir string, applyBackend bool, ro RebaseOptions) error {
	if err := validateRebaseOptions(ro); err != nil {
		return err
	}
	b.removeFile(dir + "/no-reapply-cherry-picks")
	writeOrRemoveMarker := func(name string, enabled bool) {
		if enabled {
			b.writeAtomic(dir+"/"+name, nil)
		} else {
			b.removeFile(dir + "/" + name)
		}
	}
	if applyBackend {
		if ro.Quiet {
			b.writeAtomic(dir+"/quiet", []byte("t\n"))
		} else {
			b.removeFile(dir + "/quiet")
		}
	} else {
		writeOrRemoveMarker("quiet", ro.Quiet)
	}
	for _, m := range []struct {
		name string
		on   bool
	}{
		{"verbose", ro.Verbose},
		{"cdate_is_adate", ro.CDateIsADate},
		{"ignore_date", ro.IgnoreDate},
		{"drop_redundant_commits", ro.DropRedundantCommits},
		{"keep_redundant_commits", ro.KeepRedundantCommits},
		{"dropped", ro.Dropped},
	} {
		writeOrRemoveMarker(m.name, m.on)
	}
	if ro.HasRescheduleChoice {
		writeOrRemoveMarker("reschedule-failed-exec", ro.RescheduleFailedExec)
		writeOrRemoveMarker("no-reschedule-failed-exec", !ro.RescheduleFailedExec)
	} else {
		b.removeFile(dir + "/reschedule-failed-exec")
		b.removeFile(dir + "/no-reschedule-failed-exec")
	}
	if ro.HasRerereChoice {
		val := "--no-rerere-autoupdate\n"
		if ro.AllowRerereAutoUpdate {
			val = "--rerere-autoupdate\n"
		}
		b.writeAtomic(dir+"/allow_rerere_autoupdate", []byte(val))
	} else {
		b.removeFile(dir + "/allow_rerere_autoupdate")
	}
	if ro.HasGPGSign {
		b.writeAtomic(dir+"/gpg_sign_opt", []byte("-S"+ro.GPGSignOpt+"\n"))
	} else {
		b.removeFile(dir + "/gpg_sign_opt")
	}
	if ro.Signoff {
		b.writeAtomic(dir+"/signoff", []byte("--signoff\n"))
	} else {
		b.removeFile(dir + "/signoff")
	}
	if len(ro.Trailers) > 0 {
		b.writeAtomic(dir+"/trailer", []byte(strings.Join(ro.Trailers, "\n")+"\n"))
	} else {
		b.removeFile(dir + "/trailer")
	}
	if ro.Strategy != "" {
		b.writeAtomic(dir+"/strategy", []byte(ro.Strategy+"\n"))
	} else {
		b.removeFile(dir + "/strategy")
	}
	if len(ro.StrategyOpts) > 0 {
		soBytes, err := FormatStrategyOpts(ro.StrategyOpts)
		if err != nil {
			return err
		}
		b.writeAtomic(dir+"/strategy_opts", soBytes)
	} else {
		b.removeFile(dir + "/strategy_opts")
	}
	return nil
}

func planAMDirContents(b *planBuilder, format object.Format, am AMState, existingMailNames []string) error {
	if err := validateAMState(format, am); err != nil {
		return err
	}
	applyOptBytes, err := FormatSingleQuotedArgv(am.ApplyOpt, false)
	if err != nil {
		return err
	}
	var authorBytes []byte
	if am.Author != nil {
		authorBytes, err = FormatAuthorScript(*am.Author, true)
		if err != nil {
			return err
		}
	}
	rwBytes, err := formatRewrittenPairs(format, am.Rewritten)
	if err != nil {
		return err
	}
	var safetyBytes []byte
	if am.AbortSafety.IsSet() {
		safetyBytes, err = formatIDLine(format, "AbortSafety", am.AbortSafety, false)
		if err != nil {
			return err
		}
	}
	var origCommitBytes []byte
	if am.OriginalCommit.IsSet() {
		origCommitBytes, err = formatIDLine(format, "OriginalCommit", am.OriginalCommit, false)
		if err != nil {
			return err
		}
	}

	wantedMailNames := make(map[string]struct{}, len(am.Mails))
	mailNums := make([]int, 0, len(am.Mails))
	for n := range am.Mails {
		mailNums = append(mailNums, n)
	}
	slices.Sort(mailNums)
	for _, n := range mailNums {
		baseName := fmt.Sprintf("%04d", n)
		wantedMailNames[baseName] = struct{}{}
		b.writeAtomic("rebase-apply/"+baseName, am.Mails[n])
	}
	for _, name := range existingMailNames {
		if isNumberedMailFilename(name) {
			if _, keepMail := wantedMailNames[name]; !keepMail {
				b.removeFile("rebase-apply/" + name)
			}
		}
	}

	b.writeAtomic("rebase-apply/threeway", tfBytes(am.ThreeWay))
	if !am.Rebasing {
		b.writeAtomic("rebase-apply/quiet", tfBytes(am.Quiet))
	}
	b.writeAtomic("rebase-apply/sign", tfBytes(am.Sign))
	b.writeAtomic("rebase-apply/utf8", tfBytes(am.UTF8))
	b.writeAtomic("rebase-apply/messageid", tfBytes(am.MessageID))
	if am.HasRerereAutoUpdate {
		b.writeAtomic("rebase-apply/rerere-autoupdate", tfBytes(am.RerereAutoUpdate))
	} else {
		b.removeFile("rebase-apply/rerere-autoupdate")
	}
	if am.DirtyIndex {
		b.writeAtomic("rebase-apply/dirtyindex", []byte("t\n"))
	} else {
		b.removeFile("rebase-apply/dirtyindex")
	}
	keepVal := am.Keep
	if keepVal == "" {
		keepVal = "f"
	}
	b.writeAtomic("rebase-apply/keep", []byte(keepVal+"\n"))
	var scissorsBytes []byte
	if am.Scissors != "" {
		scissorsBytes = []byte(am.Scissors + "\n")
	}
	b.writeAtomic("rebase-apply/scissors", scissorsBytes)
	var quotedCRBytes []byte
	if am.QuotedCR != "" {
		quotedCRBytes = []byte(am.QuotedCR + "\n")
	}
	b.writeAtomic("rebase-apply/quoted-cr", quotedCRBytes)
	b.writeAtomic("rebase-apply/apply-opt", applyOptBytes)

	if am.Applying {
		b.removeFile("rebase-apply/rebasing")
		b.writeAtomic("rebase-apply/applying", nil)
	} else if am.Rebasing {
		b.removeFile("rebase-apply/applying")
		b.writeAtomic("rebase-apply/rebasing", nil)
	}
	b.writeAtomic("rebase-apply/abort-safety", safetyBytes)

	for _, aux := range []struct {
		name string
		data []byte
	}{
		{"author-script", authorBytes},
		{"original-commit", origCommitBytes},
		{"rewritten", rwBytes},
		{"patch", am.Patch},
		{"patch-merge-index", am.PatchMergeIndex},
		{"msg", am.Msg},
		{"info", am.Info},
		{"final-commit", am.FinalCommit},
	} {
		if aux.data != nil {
			b.writeAtomic("rebase-apply/"+aux.name, aux.data)
		} else {
			b.removeFile("rebase-apply/" + aux.name)
		}
	}
	b.writeAtomic("rebase-apply/next", []byte(fmt.Sprintf("%d\n", am.Next)))
	b.writeAtomic("rebase-apply/last", []byte(fmt.Sprintf("%d\n", am.Last)))
	return nil
}

// PlanWriteRebaseState builds the pure [StateMutationPlan] for [WriteRebaseState].
func PlanWriteRebaseState(format object.Format, rb RebaseState, existingMailNames []string) (StateMutationPlan, error) {
	if !format.Valid() {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Format", Reason: "valid object.Format (SHA-1 or SHA-256) is required"}
	}
	headLine := rb.HeadName
	if rb.DetachedHead || headLine == "" {
		headLine = "detached HEAD"
	} else if headLine != "detached HEAD" && !strings.HasPrefix(headLine, "refs/") {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "HeadName", Reason: "HeadName must be \"detached HEAD\" or a full refs/* name"}
	}
	ontoLine, err := formatIDLine(format, "Onto", rb.Onto, false)
	if err != nil {
		return StateMutationPlan{}, err
	}
	origLine, err := formatIDLine(format, "OrigHead", rb.OrigHead, false)
	if err != nil {
		return StateMutationPlan{}, err
	}
	if rb.HasCounts && (rb.MsgNum <= 0 || rb.End <= 0) {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "MsgNum", Reason: "MsgNum and End must be positive when HasCounts is true"}
	}
	var authorBytes []byte
	if rb.Author != nil {
		authorBytes, err = FormatAuthorScript(*rb.Author, rb.Backend == RebaseBackendApply)
		if err != nil {
			return StateMutationPlan{}, err
		}
	}
	fixupBytes, err := formatCurrentFixups(format, rb.CurrentFixups)
	if err != nil {
		return StateMutationPlan{}, err
	}
	rwBytes, err := formatRewrittenPairs(format, rb.RewrittenList)
	if err != nil {
		return StateMutationPlan{}, err
	}
	urBytes, err := formatUpdateRefRecords(format, rb.UpdateRefs)
	if err != nil {
		return StateMutationPlan{}, err
	}
	if err := validateRebaseOptions(rb.Options); err != nil {
		return StateMutationPlan{}, err
	}
	if rb.RebaseHead.IsSet() {
		if _, err := formatIDLine(format, "REBASE_HEAD", rb.RebaseHead, false); err != nil {
			return StateMutationPlan{}, err
		}
	}
	if rb.Backend == RebaseBackendApply && rb.AM != nil {
		amCopy := *rb.AM
		amCopy.Applying = false
		amCopy.Rebasing = true
		if err := validateAMState(format, amCopy); err != nil {
			return StateMutationPlan{}, err
		}
	}

	var b planBuilder
	if rb.Backend == RebaseBackendApply {
		var asLine []byte
		if rb.AutoStash.IsSet() {
			asLine, err = formatIDLine(format, "AutoStash", rb.AutoStash, false)
			if err != nil {
				return StateMutationPlan{}, err
			}
		}
		b.mkdirAll("rebase-apply")
		b.writeAtomic("rebase-apply/head-name", []byte(headLine+"\n"))
		b.writeAtomic("rebase-apply/onto", ontoLine)
		b.writeAtomic("rebase-apply/orig-head", origLine)
		if rb.AutoStash.IsSet() {
			b.writeAtomic("rebase-apply/autostash", asLine)
		}
		if err := planRebaseOptionsFiles(&b, "rebase-apply", true, rb.Options); err != nil {
			return StateMutationPlan{}, err
		}
		if rb.AM != nil {
			amCopy := *rb.AM
			amCopy.Applying = false
			amCopy.Rebasing = true
			if err := planAMDirContents(&b, format, amCopy, existingMailNames); err != nil {
				return StateMutationPlan{}, err
			}
		}
		if rb.RebaseHead.IsSet() {
			b.setDirectRef("REBASE_HEAD", rb.RebaseHead)
		}
		b.syncDir("rebase-apply")
		b.syncDir(".")
		return b.build(), nil
	}

	b.mkdirAll("rebase-merge")
	b.writeAtomic("rebase-merge/head-name", []byte(headLine+"\n"))
	b.writeAtomic("rebase-merge/onto", ontoLine)
	b.writeAtomic("rebase-merge/orig-head", origLine)
	b.writeAtomic("rebase-merge/interactive", nil)
	if rb.TodoBackup != nil {
		b.writeAtomic("rebase-merge/git-rebase-todo.backup", rb.TodoBackup)
	}
	if rb.Done != nil {
		b.writeAtomic("rebase-merge/done", rb.Done)
	}
	if rb.Todo != nil {
		b.writeLocked("rebase-merge/git-rebase-todo", rb.Todo)
	}
	if rb.HasCounts {
		b.writeAtomic("rebase-merge/msgnum", []byte(fmt.Sprintf("%d\n", rb.MsgNum)))
		b.writeAtomic("rebase-merge/end", []byte(fmt.Sprintf("%d\n", rb.End)))
	}
	for _, optBytes := range []struct {
		name string
		data []byte
	}{
		{"message", rb.Message},
		{"message-squash", rb.MessageSquash},
		{"message-fixup", rb.MessageFixup},
		{"author-script", authorBytes},
		{"patch", rb.Patch},
		{"current-fixups", fixupBytes},
		{"rewritten-list", rwBytes},
	} {
		if optBytes.data != nil {
			b.writeAtomic("rebase-merge/"+optBytes.name, optBytes.data)
		} else {
			b.removeFile("rebase-merge/" + optBytes.name)
		}
	}
	for _, optID := range []struct {
		name string
		id   object.ID
	}{
		{"amend", rb.Amend},
		{"stopped-sha", rb.StoppedSHA},
		{"autostash", rb.AutoStash},
		{"squash-onto", rb.SquashOnto},
	} {
		if optID.id.IsSet() {
			line, fErr := formatIDLine(format, optID.name, optID.id, false)
			if fErr != nil {
				return StateMutationPlan{}, fErr
			}
			b.writeAtomic("rebase-merge/"+optID.name, line)
		} else {
			b.removeFile("rebase-merge/" + optID.name)
		}
	}
	if len(rb.RewrittenPending) > 0 {
		var pendBuf bytes.Buffer
		for _, pid := range rb.RewrittenPending {
			line, fErr := formatIDLine(format, "RewrittenPending", pid, false)
			if fErr != nil {
				return StateMutationPlan{}, fErr
			}
			pendBuf.Write(line)
		}
		b.writeAtomic("rebase-merge/rewritten-pending", pendBuf.Bytes())
	} else {
		b.removeFile("rebase-merge/rewritten-pending")
	}
	if len(urBytes) > 0 {
		b.writeLocked("rebase-merge/update-refs", urBytes)
	} else {
		b.removeFile("rebase-merge/update-refs")
	}
	if len(rb.RefsToDelete) > 0 {
		var rtdBuf bytes.Buffer
		for _, rn := range rb.RefsToDelete {
			rtdBuf.WriteString(rn.String())
			rtdBuf.WriteByte('\n')
		}
		b.writeAtomic("rebase-merge/refs-to-delete", rtdBuf.Bytes())
	} else {
		b.removeFile("rebase-merge/refs-to-delete")
	}
	if err := planRebaseOptionsFiles(&b, "rebase-merge", false, rb.Options); err != nil {
		return StateMutationPlan{}, err
	}
	if rb.RebaseHead.IsSet() {
		b.setDirectRef("REBASE_HEAD", rb.RebaseHead)
	}
	b.syncDir("rebase-merge")
	b.syncDir(".")
	return b.build(), nil
}

// PlanClearRebaseStoppedStep builds the pure [StateMutationPlan] for [ClearRebaseStoppedStep].
func PlanClearRebaseStoppedStep() StateMutationPlan {
	var b planBuilder
	for _, f := range []string{
		"rebase-merge/amend",
		"rebase-merge/stopped-sha",
		"rebase-merge/author-script",
		"rebase-merge/patch",
		"rebase-merge/message",
		"MERGE_MSG",
	} {
		b.removeFile(f)
	}
	b.deleteRef("AUTO_MERGE")
	b.deleteRef("REBASE_HEAD")
	b.syncDir("rebase-merge")
	b.syncDir(".")
	return b.build()
}

// PlanClearRebaseState builds the pure [StateMutationPlan] for [ClearRebaseState].
func PlanClearRebaseState(refsToDelete []reference.Name, removeRebaseHead bool) StateMutationPlan {
	var b planBuilder
	seen := make(map[string]struct{}, len(refsToDelete)+2)
	for _, rn := range refsToDelete {
		s := rn.String()
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		b.deleteRef(s)
	}
	b.removeDirAll("rebase-merge")
	b.removeDirAll("rebase-apply")
	b.removeFile("MERGE_MSG")
	if _, dup := seen["AUTO_MERGE"]; !dup {
		seen["AUTO_MERGE"] = struct{}{}
		b.deleteRef("AUTO_MERGE")
	}
	if removeRebaseHead {
		if _, dup := seen["REBASE_HEAD"]; !dup {
			b.deleteRef("REBASE_HEAD")
		}
	}
	b.syncDir(".")
	return b.build()
}

// PlanWriteSequencerState builds the pure [StateMutationPlan] for [WriteSequencerState].
func PlanWriteSequencerState(format object.Format, ss SequencerState) (StateMutationPlan, error) {
	if !format.Valid() {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Format", Reason: "valid object.Format (SHA-1 or SHA-256) is required"}
	}
	var headLine []byte
	var safetyBytes []byte
	var optsBytes []byte
	var err error
	if ss.HasDir {
		headLine, err = formatIDLine(format, "Head", ss.Head, true)
		if err != nil {
			return StateMutationPlan{}, err
		}
		if len(ss.Todo) == 0 {
			return StateMutationPlan{}, &InvalidOptionsError{Field: "Todo", Reason: "sequencer/todo must be non-empty when HasDir is true"}
		}
		if ss.AbortSafety.IsSet() {
			safetyBytes, err = formatIDLine(format, "AbortSafety", ss.AbortSafety, false)
			if err != nil {
				return StateMutationPlan{}, err
			}
		}
		if ss.HasOpts {
			optsBytes, err = FormatSequencerOpts(ss.Opts)
			if err != nil {
				return StateMutationPlan{}, err
			}
		}
	}
	if ss.CherryPickHead.IsSet() {
		if _, err := formatIDLine(format, "CHERRY_PICK_HEAD", ss.CherryPickHead, false); err != nil {
			return StateMutationPlan{}, err
		}
	}
	if ss.RevertHead.IsSet() {
		if _, err := formatIDLine(format, "REVERT_HEAD", ss.RevertHead, false); err != nil {
			return StateMutationPlan{}, err
		}
	}

	var b planBuilder
	if ss.HasDir {
		b.mkdirAll("sequencer")
		b.writeAtomic("sequencer/head", headLine)
		if ss.HasAbortSafety || ss.AbortSafety.IsSet() {
			b.writeAtomic("sequencer/abort-safety", safetyBytes)
		}
		if ss.HasOpts {
			b.writeAtomic("sequencer/opts", optsBytes)
		}
		if ss.HasAuxQuiet {
			b.writeAtomic("sequencer/quiet", ss.AuxQuiet)
		}
		if len(ss.AuxAuthorScript) > 0 {
			b.writeAtomic("sequencer/author-script", ss.AuxAuthorScript)
		}
		b.writeAtomic("sequencer/todo", ss.Todo)
		b.syncDir("sequencer")
	}
	if ss.MergeMsg != nil {
		b.writeAtomic("MERGE_MSG", ss.MergeMsg)
	}
	if ss.CherryPickHead.IsSet() {
		b.setDirectRef("CHERRY_PICK_HEAD", ss.CherryPickHead)
	}
	if ss.RevertHead.IsSet() {
		b.setDirectRef("REVERT_HEAD", ss.RevertHead)
	}
	b.syncDir(".")
	return b.build(), nil
}

// PlanConcludeSequencerStep builds the pure [StateMutationPlan] for [ConcludeSequencerStep].
func PlanConcludeSequencerStep(action SequencerAction, removeSequencerDir bool) StateMutationPlan {
	var b planBuilder
	switch action {
	case SequencerPick:
		b.deleteRef("CHERRY_PICK_HEAD")
	case SequencerRevert:
		b.deleteRef("REVERT_HEAD")
	default:
		b.deleteRef("CHERRY_PICK_HEAD")
		b.deleteRef("REVERT_HEAD")
	}
	b.deleteRef("AUTO_MERGE")
	b.removeFile("MERGE_MSG")
	if removeSequencerDir {
		b.removeDirAll("sequencer")
	}
	b.syncDir(".")
	return b.build()
}

// PlanClearSequencerState builds the pure [StateMutationPlan] for [ClearSequencerState].
func PlanClearSequencerState() StateMutationPlan {
	var b planBuilder
	b.removeDirAll("sequencer")
	b.deleteRef("CHERRY_PICK_HEAD")
	b.deleteRef("REVERT_HEAD")
	b.deleteRef("AUTO_MERGE")
	b.removeFile("MERGE_MSG")
	b.syncDir(".")
	return b.build()
}

// PlanWriteAMState builds the pure [StateMutationPlan] for [WriteAMState].
func PlanWriteAMState(format object.Format, am AMState, origHead *object.ID, existingMailNames []string) (StateMutationPlan, error) {
	if !format.Valid() {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Format", Reason: "valid object.Format (SHA-1 or SHA-256) is required"}
	}
	if !am.Applying && !am.Rebasing {
		am.Applying = true
	}
	if err := validateAMState(format, am); err != nil {
		return StateMutationPlan{}, err
	}
	if origHead != nil && !am.Rebasing && origHead.IsSet() {
		if _, err := formatIDLine(format, "OrigHead", *origHead, false); err != nil {
			return StateMutationPlan{}, err
		}
	}
	var b planBuilder
	if origHead != nil && !am.Rebasing {
		if origHead.IsSet() {
			b.setDirectRef("ORIG_HEAD", *origHead)
		} else {
			b.deleteRef("ORIG_HEAD")
		}
	}
	b.mkdirAll("rebase-apply")
	if err := planAMDirContents(&b, format, am, existingMailNames); err != nil {
		return StateMutationPlan{}, err
	}
	b.syncDir("rebase-apply")
	b.syncDir(".")
	return b.build(), nil
}

// PlanAdvanceAMState builds the pure [StateMutationPlan] for [AdvanceAMState].
func PlanAdvanceAMState(format object.Format, newAbortSafety object.ID, nextPatch int) (StateMutationPlan, error) {
	if !format.Valid() {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Format", Reason: "valid object.Format (SHA-1 or SHA-256) is required"}
	}
	if nextPatch <= 0 {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Next", Reason: "nextPatch must be positive"}
	}
	var safetyBytes []byte
	var err error
	if newAbortSafety.IsSet() {
		safetyBytes, err = formatIDLine(format, "AbortSafety", newAbortSafety, false)
		if err != nil {
			return StateMutationPlan{}, err
		}
	}
	var b planBuilder
	for _, f := range []string{
		"rebase-apply/author-script",
		"rebase-apply/final-commit",
		"rebase-apply/original-commit",
		"rebase-apply/patch-merge-index",
	} {
		b.removeFile(f)
	}
	b.deleteRef("REBASE_HEAD")
	b.writeAtomic("rebase-apply/abort-safety", safetyBytes)
	b.writeAtomic("rebase-apply/next", []byte(fmt.Sprintf("%d\n", nextPatch)))
	b.syncDir("rebase-apply")
	return b.build(), nil
}

// PlanClearAMState builds the pure [StateMutationPlan] for [ClearAMState].
func PlanClearAMState() StateMutationPlan {
	var b planBuilder
	b.removeDirAll("rebase-apply")
	b.syncDir(".")
	return b.build()
}

// PlanWriteBisectState builds the pure [StateMutationPlan] for [WriteBisectState].
func PlanWriteBisectState(format object.Format, bs BisectState) (StateMutationPlan, error) {
	if !format.Valid() {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Format", Reason: "valid object.Format (SHA-1 or SHA-256) is required"}
	}
	startLine := bs.Start
	if startLine == "" {
		if !bs.StartBranch.IsZero() {
			startLine = strings.TrimPrefix(bs.StartBranch.String(), "refs/heads/")
		} else if bs.StartCommit.IsSet() {
			startLine = strings.ToLower(bs.StartCommit.String())
		}
	}
	if startLine == "" || strings.ContainsAny(startLine, "\x00\r\n") {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Start", Reason: "non-empty single-line BISECT_START is required"}
	}
	var namesBytes []byte
	var err error
	if bs.HasNames || len(bs.Names) > 0 {
		namesBytes, err = FormatSingleQuotedArgv(bs.Names, true)
		if err != nil {
			return StateMutationPlan{}, err
		}
	}
	if bs.HasTerms && (bs.BadTerm == "" || bs.GoodTerm == "" || bs.BadTerm == bs.GoodTerm) {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Terms", Reason: "BISECT_TERMS requires two distinct non-empty terms"}
	}
	if bs.ResetWhenFound != "" && bs.ResetWhenFound != "original" && bs.ResetWhenFound != "found" {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "ResetWhenFound", Reason: "ResetWhenFound must be empty, original, or found"}
	}
	if bs.ExpectedRev.IsSet() {
		if _, err := formatIDLine(format, "BISECT_EXPECTED_REV", bs.ExpectedRev, false); err != nil {
			return StateMutationPlan{}, err
		}
	}
	if bs.BisectHead.IsSet() {
		if _, err := formatIDLine(format, "BISECT_HEAD", bs.BisectHead, false); err != nil {
			return StateMutationPlan{}, err
		}
	}

	var b planBuilder
	b.writeAtomic("BISECT_START", []byte(startLine+"\n"))
	if namesBytes != nil {
		b.writeAtomic("BISECT_NAMES", namesBytes)
	}
	if bs.HasTerms {
		b.writeAtomic("BISECT_TERMS", []byte(bs.BadTerm+"\n"+bs.GoodTerm+"\n"))
	}
	if bs.AncestorsOK {
		b.writeAtomic("BISECT_ANCESTORS_OK", nil)
	}
	if bs.FirstParent {
		b.writeAtomic("BISECT_FIRST_PARENT", []byte("\n"))
	}
	if bs.ResetWhenFound != "" {
		b.writeAtomic("BISECT_RESET_WHEN_FOUND", []byte(bs.ResetWhenFound+"\n"))
	}
	if bs.Run != nil {
		b.writeAtomic("BISECT_RUN", bs.Run)
	}
	if bs.ExpectedRev.IsSet() {
		b.setDirectRef("BISECT_EXPECTED_REV", bs.ExpectedRev)
	}
	if bs.BisectHead.IsSet() {
		b.setDirectRef("BISECT_HEAD", bs.BisectHead)
	}
	b.writeAtomic("BISECT_LOG", bs.Log)
	b.syncDir(".")
	return b.build(), nil
}

// PlanClearBisectState builds the pure [StateMutationPlan] for [ClearBisectState].
func PlanClearBisectState(bisectRefNames []string) StateMutationPlan {
	var b planBuilder
	for _, f := range []string{
		"BISECT_LOG",
		"BISECT_START",
		"BISECT_NAMES",
		"BISECT_TERMS",
		"BISECT_ANCESTORS_OK",
		"BISECT_FIRST_PARENT",
		"BISECT_RESET_WHEN_FOUND",
		"BISECT_RUN",
	} {
		b.removeFile(f)
	}
	seen := map[string]struct{}{
		"BISECT_EXPECTED_REV": {},
		"BISECT_HEAD":         {},
	}
	b.deleteRef("BISECT_EXPECTED_REV")
	b.deleteRef("BISECT_HEAD")
	for _, rName := range bisectRefNames {
		if _, dup := seen[rName]; dup {
			continue
		}
		seen[rName] = struct{}{}
		b.deleteRef(rName)
	}
	b.syncDir(".")
	return b.build()
}

// PlanWriteNotesMergeState builds the pure [StateMutationPlan] for [WriteNotesMergeState].
func PlanWriteNotesMergeState(format object.Format, ns NotesMergeState, conflictFiles map[object.ID][]byte) (StateMutationPlan, error) {
	if !format.Valid() {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Format", Reason: "valid object.Format (SHA-1 or SHA-256) is required"}
	}
	if !ns.Partial.IsSet() || ns.Partial.Format() != format || ns.Partial.IsNull() {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Partial", Reason: "valid non-null NOTES_MERGE_PARTIAL commit ID is required"}
	}
	if !ns.Incomplete && (ns.Destination.IsZero() || !strings.HasPrefix(ns.Destination.String(), "refs/")) {
		return StateMutationPlan{}, &InvalidOptionsError{Field: "Destination", Reason: "NOTES_MERGE_REF destination must start with \"refs/\""}
	}
	ids := make([]object.ID, 0, len(conflictFiles))
	for id := range conflictFiles {
		if !id.IsSet() || id.Format() != format || id.IsNull() {
			return StateMutationPlan{}, &InvalidOptionsError{Field: "ConflictFiles", Reason: "valid non-null annotated object ID is required"}
		}
		ids = append(ids, id)
	}
	ids = object.NormalizeIDSet(ids)

	var b planBuilder
	b.mkdirAll("NOTES_MERGE_WORKTREE")
	for _, id := range ids {
		b.writeAtomic("NOTES_MERGE_WORKTREE/"+strings.ToLower(id.String()), conflictFiles[id])
	}
	b.syncDir("NOTES_MERGE_WORKTREE")
	b.setDirectRef("NOTES_MERGE_PARTIAL", ns.Partial)
	if !ns.Incomplete {
		b.setSymbolicRef("NOTES_MERGE_REF", ns.Destination)
	}
	b.syncDir(".")
	return b.build(), nil
}

// PlanClearNotesMergeState builds the pure [StateMutationPlan] for [ClearNotesMergeState].
func PlanClearNotesMergeState(worktreeEntries []EntryInfo, hasWorktreeDir bool) StateMutationPlan {
	var b planBuilder
	b.deleteRef("NOTES_MERGE_PARTIAL")
	b.deleteRef("NOTES_MERGE_REF")
	for _, ent := range worktreeEntries {
		p := "NOTES_MERGE_WORKTREE/" + ent.Name
		if ent.Kind == EntryDir {
			b.removeDirAll(p)
		} else {
			b.removeFile(p)
		}
	}
	if hasWorktreeDir {
		b.syncDir("NOTES_MERGE_WORKTREE")
	}
	b.syncDir(".")
	return b.build()
}
