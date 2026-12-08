package statefiles

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// WriteOptions configures native state-file writers and clearers.
type WriteOptions struct {
	// Format is the repository's storage hash format (SHA-1 or SHA-256).
	// When FormatUnset, writers infer Format from refs when refs implements
	// [object.Formatter].
	Format object.Format
	// LockWaitBound bounds exclusive `.lock` acquisition (`git-rebase-todo.lock`,
	// `update-refs.lock`). Zero requests non-blocking immediate acquisition.
	LockWaitBound time.Duration
}

// DefaultWriteOptions returns default [WriteOptions] with Format left unset so
// writers infer SHA-1 or SHA-256 automatically from refs.
func DefaultWriteOptions() WriteOptions {
	return WriteOptions{}
}

func resolveWriteFormat(refs reference.Updater, opts WriteOptions) (object.Format, error) {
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
		return object.FormatUnset, &InvalidOptionsError{
			Field:  "Format",
			Reason: fmt.Sprintf("options format %s does not match reference updater format %s", format, refFmt.Format()),
		}
	}
	if !format.Valid() {
		return object.FormatUnset, &InvalidOptionsError{
			Field:  "Format",
			Reason: "valid object.Format (SHA-1 or SHA-256) is required",
		}
	}
	if opts.LockWaitBound < 0 {
		return object.FormatUnset, &InvalidOptionsError{
			Field:  "LockWaitBound",
			Reason: "LockWaitBound must be non-negative",
		}
	}
	return format, nil
}

func rawRefUpdater(refs reference.Updater) reference.Updater {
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

func formatIDLine(format object.Format, field string, id object.ID, allowNull bool) ([]byte, error) {
	if !id.IsSet() || id.Format() != format || (!allowNull && id.IsNull()) {
		return nil, &InvalidOptionsError{
			Field:  field,
			Reason: fmt.Sprintf("valid %s object ID is required", format),
		}
	}
	return []byte(strings.ToLower(id.String()) + "\n"), nil
}

func writeAtomicWrapped(ctx context.Context, tree WritableStateTree, path string, data []byte) error {
	if err := tree.WriteFileAtomic(ctx, path, data); err != nil {
		return wrapWriteErr(path, "write", err)
	}
	return nil
}

func writeLockedFile(ctx context.Context, tree WritableStateTree, path string, data []byte, waitBound time.Duration) error {
	lk, err := tree.AcquireLock(ctx, path, waitBound)
	if err != nil {
		return wrapWriteErr(path+".lock", "lock", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = lk.Rollback()
		}
	}()
	if len(data) > 0 {
		if _, wErr := lk.Write(data); wErr != nil {
			return wrapWriteErr(path+".lock", "write", wErr)
		}
	}
	if cErr := lk.Commit(ctx); cErr != nil {
		return wrapWriteErr(path, "commit", cErr)
	}
	committed = true
	return nil
}

func removeFileIfExists(ctx context.Context, tree WritableStateTree, path string) error {
	err := tree.RemoveFile(ctx, path)
	if err == nil || errors.Is(err, ErrNoEntry) {
		return nil
	}
	return wrapWriteErr(path, "remove", err)
}

func removeDirIfExists(ctx context.Context, tree WritableStateTree, path string) error {
	err := tree.RemoveDirAll(ctx, path)
	if err == nil || errors.Is(err, ErrNoEntry) {
		return nil
	}
	return wrapWriteErr(path, "removedir", err)
}

func syncDirWrapped(ctx context.Context, tree WritableStateTree, path string) error {
	if err := tree.SyncDir(ctx, path); err != nil && !errors.Is(err, ErrNoEntry) {
		return wrapWriteErr(path, "syncdir", err)
	}
	return nil
}

func wrapWriteErr(path, op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, ErrLockHeld) {
		var lhe *LockHeldError
		if errors.As(err, &lhe) && lhe != nil {
			return err
		}
		return &LockHeldError{Path: path, Cause: err}
	}
	return wrapStorageErr(path, op, err)
}

// SetRootRef writes a direct object-ID root or private worktree reference (such
// as `AUTO_MERGE`, `ORIG_HEAD`, `CHERRY_PICK_HEAD`, `REVERT_HEAD`,
// `REBASE_HEAD`, `MERGE_AUTOSTASH`, `CHECKOUT_AUTOSTASH_HEAD`,
// `BISECT_EXPECTED_REV`, `BISECT_HEAD`, `NOTES_MERGE_PARTIAL`, or
// `refs/rewritten/<label>`) through refs without dereferencing symbolic
// targets.
func SetRootRef(
	ctx context.Context,
	refs reference.Updater,
	name string,
	id object.ID,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in SetRootRef is misuse")
	}
	if refs == nil {
		return &InvalidOptionsError{Field: "Refs", Reason: "non-nil reference.Updater is required"}
	}
	format, err := resolveWriteFormat(refs, opts)
	if err != nil {
		return err
	}
	if _, err := formatIDLine(format, name, id, false); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw := rawRefUpdater(refs)
	_, uErr := raw.Update(ctx, reference.Batch{
		SkipObjectCheck: true,
		Updates: []reference.Update{{
			Name:    reference.RawName(name),
			Old:     reference.ExpectAny(),
			New:     reference.SetDirect(id),
			NoDeref: true,
		}},
	})
	if uErr != nil {
		return wrapRefReadErr(name, "update", uErr)
	}
	return nil
}

// SetSymbolicRootRef writes a symbolic root reference (such as
// `NOTES_MERGE_REF` -> `refs/notes/...`) through refs without dereferencing an
// existing symbolic target.
func SetSymbolicRootRef(
	ctx context.Context,
	refs reference.Updater,
	name string,
	target reference.Name,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in SetSymbolicRootRef is misuse")
	}
	if refs == nil {
		return &InvalidOptionsError{Field: "Refs", Reason: "non-nil reference.Updater is required"}
	}
	if target.IsZero() || !strings.HasPrefix(target.String(), "refs/") {
		return &InvalidOptionsError{Field: name, Reason: "symbolic target must be a full refs/* name"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw := rawRefUpdater(refs)
	_, uErr := raw.Update(ctx, reference.Batch{
		SkipObjectCheck: true,
		Updates: []reference.Update{{
			Name:    reference.RawName(name),
			Old:     reference.ExpectAny(),
			New:     reference.SetSymbolic(target),
			NoDeref: true,
		}},
	})
	if uErr != nil {
		return wrapRefReadErr(name, "update", uErr)
	}
	return nil
}

// DeleteRootRef deletes a root or private worktree reference through refs with
// `NoDeref: true` (so deleting `NOTES_MERGE_REF` never deletes the destination
// notes ref!).
func DeleteRootRef(
	ctx context.Context,
	refs reference.Updater,
	name string,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in DeleteRootRef is misuse")
	}
	if refs == nil {
		return &InvalidOptionsError{Field: "Refs", Reason: "non-nil reference.Updater is required"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw := rawRefUpdater(refs)
	_, uErr := raw.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    reference.RawName(name),
			Old:     reference.ExpectAny(),
			New:     reference.Delete(),
			NoDeref: true,
		}},
	})
	if uErr != nil {
		return wrapRefReadErr(name, "delete", uErr)
	}
	return nil
}

var (
	cWeekdays = [7]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
	cMonths   = [12]string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
)

func formatCLocaleCommitDate(when object.RecordedTime) string {
	loc := time.FixedZone("recorded", int(when.OffsetMinutes)*60)
	tm := time.Unix(when.Seconds, 0).In(loc)
	sign := '+'
	off := int(when.OffsetMinutes)
	if off < 0 {
		sign = '-'
		off = -off
	}
	return fmt.Sprintf(
		"%s %s %d %02d:%02d:%02d %04d %c%02d%02d",
		cWeekdays[tm.Weekday()],
		cMonths[tm.Month()-1],
		tm.Day(),
		tm.Hour(),
		tm.Minute(),
		tm.Second(),
		tm.Year(),
		sign,
		off/60,
		off%60,
	)
}

func isASCIIBlankByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	default:
		return false
	}
}

func stripTrailingASCIIWhitespace(line []byte) []byte {
	end := len(line)
	for end > 0 && isASCIIBlankByte(line[end-1]) {
		end--
	}
	return line[:end]
}

// SquashCommitEntry describes one squashed commit formatted into `SQUASH_MSG`.
type SquashCommitEntry struct {
	ID           object.ID
	ShortParents []string
	Author       object.Identity
	Message      []byte
}

// FormatSquashMessage formats `SQUASH_MSG` in C locale for `merge --squash`.
func FormatSquashMessage(entries []SquashCommitEntry) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("Squashed commit of the following:\n")
	for i, ent := range entries {
		if !ent.ID.IsSet() || ent.ID.IsNull() {
			return nil, &InvalidOptionsError{
				Field:  fmt.Sprintf("Entries[%d].ID", i),
				Reason: "valid non-null commit ID is required",
			}
		}
		buf.WriteString("\ncommit ")
		buf.WriteString(strings.ToLower(ent.ID.String()))
		buf.WriteByte('\n')
		if len(ent.ShortParents) >= 2 {
			buf.WriteString("Merge: ")
			buf.WriteString(strings.Join(ent.ShortParents, " "))
			buf.WriteByte('\n')
		}
		fmt.Fprintf(&buf, "Author: %s <%s>\n", ent.Author.Name, ent.Author.Email)
		fmt.Fprintf(&buf, "Date:   %s\n", formatCLocaleCommitDate(ent.Author.When))

		var rawLines [][]byte
		for rest := ent.Message; len(rest) > 0; {
			nl := bytes.IndexByte(rest, '\n')
			if nl < 0 {
				rawLines = append(rawLines, rest)
				break
			}
			rawLines = append(rawLines, rest[:nl])
			rest = rest[nl+1:]
		}
		firstNonBlank := -1
		lastNonBlank := -1
		for idx, ln := range rawLines {
			if len(stripTrailingASCIIWhitespace(ln)) > 0 {
				if firstNonBlank < 0 {
					firstNonBlank = idx
				}
				lastNonBlank = idx
			}
		}
		if firstNonBlank >= 0 {
			buf.WriteByte('\n')
			for idx := firstNonBlank; idx <= lastNonBlank; idx++ {
				stripped := stripTrailingASCIIWhitespace(rawLines[idx])
				buf.WriteString("    ")
				buf.Write(stripped)
				buf.WriteByte('\n')
			}
		}
	}
	return buf.Bytes(), nil
}

// WriteMergeState publishes native merge state (`ORIG_HEAD`, `AUTO_MERGE`,
// `MERGE_AUTOSTASH`, `SQUASH_MSG`, and — for non-squash merges in native
// write order — `MERGE_HEAD`, `MERGE_MODE`, and `MERGE_MSG`).
func WriteMergeState(
	ctx context.Context,
	tree WritableStateTree,
	refs reference.Updater,
	ms MergeState,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in WriteMergeState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	format, err := resolveWriteFormat(refs, opts)
	if err != nil {
		return err
	}
	plan, err := PlanWriteMergeState(format, ms)
	if err != nil {
		return err
	}
	return ApplyStateMutationPlan(ctx, tree, refs, plan, opts.LockWaitBound)
}

// ConcludeMergeState withdraws `MERGE_HEAD`, `MERGE_MSG`, `MERGE_MODE`,
// `SQUASH_MSG`, and `AUTO_MERGE` after a merge commit is durable while
// retaining `ORIG_HEAD`.
func ConcludeMergeState(ctx context.Context, tree WritableStateTree, refs reference.Updater) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in ConcludeMergeState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	return ApplyStateMutationPlan(ctx, tree, refs, PlanConcludeMergeState(), 0)
}

// ClearMergeState removes merge state files and `AUTO_MERGE` (plus
// `MERGE_AUTOSTASH` when clearAutoStash is true) on `merge --abort` or `merge
// --quit`, retaining `ORIG_HEAD`.
func ClearMergeState(ctx context.Context, tree WritableStateTree, refs reference.Updater, clearAutoStash bool) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in ClearMergeState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	return ApplyStateMutationPlan(ctx, tree, refs, PlanClearMergeState(clearAutoStash), 0)
}

func formatCurrentFixups(format object.Format, recs []FixupRecord) ([]byte, error) {
	if len(recs) == 0 {
		return nil, nil
	}
	var sb strings.Builder
	for i, r := range recs {
		if !r.ID.IsSet() || r.ID.Format() != format || r.ID.IsNull() {
			return nil, &InvalidOptionsError{Field: "CurrentFixups", Reason: "valid non-null commit ID is required"}
		}
		if i > 0 {
			sb.WriteByte('\n')
		}
		switch r.Kind {
		case FixupSquash:
			sb.WriteString("squash ")
		case FixupFixupAmendMessage:
			sb.WriteString("fixup -c ")
		case FixupFixup:
			sb.WriteString("fixup ")
		default:
			return nil, &InvalidOptionsError{Field: "CurrentFixups", Reason: "unknown FixupKind"}
		}
		sb.WriteString(strings.ToLower(r.ID.String()))
	}
	return []byte(sb.String()), nil
}

func formatRewrittenPairs(format object.Format, pairs []RewrittenPair) ([]byte, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	var sb strings.Builder
	for _, p := range pairs {
		if !p.OldID.IsSet() || p.OldID.Format() != format || p.OldID.IsNull() ||
			!p.NewID.IsSet() || p.NewID.Format() != format || p.NewID.IsNull() {
			return nil, &InvalidOptionsError{Field: "RewrittenList", Reason: "valid non-null old/new commit IDs are required"}
		}
		sb.WriteString(strings.ToLower(p.OldID.String()))
		sb.WriteByte(' ')
		sb.WriteString(strings.ToLower(p.NewID.String()))
		sb.WriteByte('\n')
	}
	return []byte(sb.String()), nil
}

func formatUpdateRefRecords(format object.Format, recs []UpdateRefRecord) ([]byte, error) {
	if len(recs) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(recs)
	slices.SortFunc(sorted, func(a, b UpdateRefRecord) int {
		return reference.Compare(a.Ref, b.Ref)
	})
	nullHex := strings.Repeat("0", format.HexSize())
	var sb strings.Builder
	for i, r := range sorted {
		if r.Ref.IsZero() || !strings.HasPrefix(r.Ref.String(), "refs/") {
			return nil, &InvalidOptionsError{Field: "UpdateRefs", Reason: "update-refs target must be a full refs/* name"}
		}
		if i > 0 && sorted[i-1].Ref == r.Ref {
			return nil, &InvalidOptionsError{Field: "UpdateRefs", Reason: fmt.Sprintf("duplicate update-refs target %q", r.Ref)}
		}
		beforeHex := nullHex
		if r.BeforeID.IsSet() {
			if r.BeforeID.Format() != format {
				return nil, &InvalidOptionsError{Field: "UpdateRefs", Reason: "BeforeID format mismatch"}
			}
			beforeHex = strings.ToLower(r.BeforeID.String())
		}
		afterHex := nullHex
		if r.AfterID.IsSet() {
			if r.AfterID.Format() != format {
				return nil, &InvalidOptionsError{Field: "UpdateRefs", Reason: "AfterID format mismatch"}
			}
			afterHex = strings.ToLower(r.AfterID.String())
		}
		sb.WriteString(r.Ref.String())
		sb.WriteByte('\n')
		sb.WriteString(beforeHex)
		sb.WriteByte('\n')
		sb.WriteString(afterHex)
		sb.WriteByte('\n')
	}
	return []byte(sb.String()), nil
}

func validateRebaseOptions(ro RebaseOptions) error {
	if ro.HasGPGSign && strings.ContainsAny(ro.GPGSignOpt, "\x00\r\n") {
		return &InvalidOptionsError{
			Field:  "Options.GPGSignOpt",
			Reason: "GPGSignOpt must not contain NUL, CR, or LF bytes",
		}
	}
	for i, tr := range ro.Trailers {
		if tr == "" || strings.ContainsAny(tr, "\x00\r\n") {
			return &InvalidOptionsError{
				Field:  fmt.Sprintf("Options.Trailers[%d]", i),
				Reason: "trailer argument must be non-empty and contain no NUL, CR, or LF bytes",
			}
		}
	}
	if ro.Strategy != "" && strings.ContainsAny(ro.Strategy, "\x00\r\n") {
		return &InvalidOptionsError{
			Field:  "Options.Strategy",
			Reason: "Strategy must not contain NUL, CR, or LF bytes",
		}
	}
	if len(ro.StrategyOpts) > 0 {
		if _, err := FormatStrategyOpts(ro.StrategyOpts); err != nil {
			return err
		}
	}
	return nil
}

func listExistingMailNames(ctx context.Context, tree StateTree) []string {
	existing, err := tree.ReadDir(ctx, "rebase-apply")
	if err != nil {
		return nil
	}
	var names []string
	for _, ent := range existing {
		if ent.Kind == EntryRegular && isNumberedMailFilename(ent.Name) {
			names = append(names, ent.Name)
		}
	}
	return names
}

// WriteRebaseState publishes `rebase-merge/` (or `rebase-apply/` when
// `rb.Backend == RebaseBackendApply`) and any `REBASE_HEAD` root reference,
// using `git-rebase-todo.lock` and `update-refs.lock` where native Git takes
// per-file `.lock` files.
func WriteRebaseState(
	ctx context.Context,
	tree WritableStateTree,
	refs reference.Updater,
	rb RebaseState,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in WriteRebaseState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	format, err := resolveWriteFormat(refs, opts)
	if err != nil {
		return err
	}
	plan, err := PlanWriteRebaseState(format, rb, nil)
	if err != nil {
		return err
	}
	if opts.LockWaitBound < 0 {
		return &InvalidOptionsError{Field: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	if plan.HasRefUpdates() && refs == nil {
		return &InvalidOptionsError{Field: "Refs", Reason: "non-nil reference.Updater is required when reference updates are emitted"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if rb.Backend == RebaseBackendApply && rb.AM != nil {
		plan, err = PlanWriteRebaseState(format, rb, listExistingMailNames(ctx, tree))
		if err != nil {
			return err
		}
	}
	return ApplyStateMutationPlan(ctx, tree, refs, plan, opts.LockWaitBound)
}

// AdvanceRebaseTodoCursor moves consumedLine into `rebase-merge/done`, updates
// `rebase-merge/git-rebase-todo` under `git-rebase-todo.lock`, and writes
// `msgnum` and `end` without clamping `msgnum` to at most `end`.
func AdvanceRebaseTodoCursor(
	ctx context.Context,
	tree WritableStateTree,
	consumedLine []byte,
	remainingTodo []byte,
	msgNum int,
	endCount int,
	waitBound time.Duration,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in AdvanceRebaseTodoCursor is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	if msgNum <= 0 || endCount <= 0 {
		return &InvalidOptionsError{Field: "MsgNum", Reason: "msgNum and endCount must be positive"}
	}
	if waitBound < 0 {
		return &InvalidOptionsError{Field: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	prevDone, err := tree.ReadFile(ctx, "rebase-merge/done")
	if err != nil && !errors.Is(err, ErrNoEntry) {
		return wrapStorageErr("rebase-merge/done", "read", err)
	}
	newDone := make([]byte, 0, len(prevDone)+len(consumedLine)+1)
	newDone = append(newDone, prevDone...)
	newDone = append(newDone, consumedLine...)
	if len(newDone) > 0 && newDone[len(newDone)-1] != '\n' {
		newDone = append(newDone, '\n')
	}
	var b planBuilder
	b.writeAtomic("rebase-merge/done", newDone)
	b.writeLocked("rebase-merge/git-rebase-todo", remainingTodo)
	b.writeAtomic("rebase-merge/msgnum", []byte(fmt.Sprintf("%d\n", msgNum)))
	b.writeAtomic("rebase-merge/end", []byte(fmt.Sprintf("%d\n", endCount)))
	b.syncDir("rebase-merge")
	return ApplyStateMutationPlan(ctx, tree, nil, b.build(), waitBound)
}

// WriteRebaseUpdateRefs updates `rebase-merge/update-refs` under
// `update-refs.lock` (sorted by reference name), or removes the file when
// records is empty.
func WriteRebaseUpdateRefs(
	ctx context.Context,
	tree WritableStateTree,
	records []UpdateRefRecord,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in WriteRebaseUpdateRefs is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	format, err := resolveWriteFormat(nil, opts)
	if err != nil {
		return err
	}
	urBytes, err := formatUpdateRefRecords(format, records)
	if err != nil {
		return err
	}
	var b planBuilder
	if len(urBytes) == 0 {
		b.removeFile("rebase-merge/update-refs")
	} else {
		b.writeLocked("rebase-merge/update-refs", urBytes)
	}
	b.syncDir("rebase-merge")
	return ApplyStateMutationPlan(ctx, tree, nil, b.build(), opts.LockWaitBound)
}

// ClearRebaseStoppedStep removes stopped-step files (`amend`, `stopped-sha`,
// `author-script`, `patch`, `message`, `MERGE_MSG`, `AUTO_MERGE`,
// `REBASE_HEAD`) when advancing `rebase --continue` without removing the
// enclosing `rebase-merge/` directory.
func ClearRebaseStoppedStep(ctx context.Context, tree WritableStateTree, refs reference.Updater) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in ClearRebaseStoppedStep is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	return ApplyStateMutationPlan(ctx, tree, refs, PlanClearRebaseStoppedStep(), 0)
}

// ClearRebaseState removes `refs-to-delete` labels, `rebase-merge/` and
// `rebase-apply/` directories, `MERGE_MSG`, `AUTO_MERGE`, and (when
// removeRebaseHead is true, as on `rebase --abort`) `REBASE_HEAD`, while
// retaining `ORIG_HEAD`.
func ClearRebaseState(
	ctx context.Context,
	tree WritableStateTree,
	refs reference.Updater,
	removeRebaseHead bool,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in ClearRebaseState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	if refs == nil {
		return &InvalidOptionsError{Field: "Refs", Reason: "non-nil reference.Updater is required when reference updates are emitted"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var refsToDelete []reference.Name
	if rtdBytes, err := tree.ReadFile(ctx, "rebase-merge/refs-to-delete"); err == nil && len(rtdBytes) > 0 {
		if names, pErr := parseRefNameLines(KindRebase, "rebase-merge/refs-to-delete", rtdBytes); pErr == nil {
			refsToDelete = names
		}
	}
	return ApplyStateMutationPlan(ctx, tree, refs, PlanClearRebaseState(refsToDelete, removeRebaseHead), 0)
}

// WriteSequencerState publishes multi-step `sequencer/` (`head`,
// `abort-safety`, `opts`, `todo`) and/or current-step `CHERRY_PICK_HEAD`,
// `REVERT_HEAD`, and `MERGE_MSG` files.
func WriteSequencerState(
	ctx context.Context,
	tree WritableStateTree,
	refs reference.Updater,
	ss SequencerState,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in WriteSequencerState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	format, err := resolveWriteFormat(refs, opts)
	if err != nil {
		return err
	}
	plan, err := PlanWriteSequencerState(format, ss)
	if err != nil {
		return err
	}
	return ApplyStateMutationPlan(ctx, tree, refs, plan, opts.LockWaitBound)
}

// ConcludeSequencerStep clears the current-step head (`CHERRY_PICK_HEAD` for
// [SequencerPick], `REVERT_HEAD` for [SequencerRevert] — preserving any
// coexisting `MERGE_HEAD` or unrelated step head!), `AUTO_MERGE`, and
// `MERGE_MSG`, and removes `sequencer/` iff `sequencer/todo` exists with at
// most one line (zero bytes after its first LF).
func ConcludeSequencerStep(
	ctx context.Context,
	tree WritableStateTree,
	refs reference.Updater,
	action SequencerAction,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in ConcludeSequencerStep is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	if refs == nil {
		return &InvalidOptionsError{Field: "Refs", Reason: "non-nil reference.Updater is required when reference updates are emitted"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	removeSeqDir := false
	if todoBytes, err := tree.ReadFile(ctx, "sequencer/todo"); err == nil {
		nl := bytes.IndexByte(todoBytes, '\n')
		removeSeqDir = nl < 0 || nl == len(todoBytes)-1
	}
	return ApplyStateMutationPlan(ctx, tree, refs, PlanConcludeSequencerStep(action, removeSeqDir), 0)
}

// AdvanceSequencerState removes the completed leading line from
// `sequencer/todo` (or removes `sequencer/` when no further lines remain) and
// updates `sequencer/abort-safety` to newAbortSafety while keeping
// `sequencer/head` unchanged.
func AdvanceSequencerState(
	ctx context.Context,
	tree WritableStateTree,
	newAbortSafety object.ID,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in AdvanceSequencerState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	format, err := resolveWriteFormat(nil, opts)
	if err != nil {
		return err
	}
	var safetyBytes []byte
	if newAbortSafety.IsSet() {
		safetyBytes, err = formatIDLine(format, "AbortSafety", newAbortSafety, false)
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	todoBytes, err := tree.ReadFile(ctx, "sequencer/todo")
	if err != nil {
		return wrapStorageErr("sequencer/todo", "read", err)
	}
	nl := bytes.IndexByte(todoBytes, '\n')
	var b planBuilder
	if nl < 0 || nl == len(todoBytes)-1 {
		b.removeDirAll("sequencer")
		b.syncDir(".")
		return ApplyStateMutationPlan(ctx, tree, nil, b.build(), opts.LockWaitBound)
	}
	b.writeAtomic("sequencer/todo", todoBytes[nl+1:])
	b.writeAtomic("sequencer/abort-safety", safetyBytes)
	b.syncDir("sequencer")
	return ApplyStateMutationPlan(ctx, tree, nil, b.build(), opts.LockWaitBound)
}

// ClearSequencerState removes `sequencer/`, `CHERRY_PICK_HEAD`, `REVERT_HEAD`,
// `AUTO_MERGE`, and `MERGE_MSG` on abandonment.
func ClearSequencerState(ctx context.Context, tree WritableStateTree, refs reference.Updater) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in ClearSequencerState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	return ApplyStateMutationPlan(ctx, tree, refs, PlanClearSequencerState(), 0)
}

// SequencerTodoEntry describes one `pick` or `revert` line formatted into
// `sequencer/todo`.
type SequencerTodoEntry struct {
	Action  SequencerAction
	ID      object.ID
	Subject string
}

// AbbreviateSequencerIDs computes unique lowercase hexadecimal abbreviations
// for ids starting from minAbbrev (defaulting to 7 when minAbbrev <= 0) and
// lengthening each prefix until it is unambiguous both within ids and in
// resolver when non-nil, up to full hash width.
func AbbreviateSequencerIDs(
	ctx context.Context,
	resolver object.PrefixResolver,
	ids []object.ID,
	minAbbrev int,
) (map[object.ID]string, error) {
	if ctx == nil {
		panic("statefiles: nil context.Context in AbbreviateSequencerIDs is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	startWidth := minAbbrev
	if startWidth <= 0 {
		startWidth = 7
	} else if startWidth < 4 {
		startWidth = 4
	}
	hexByID := make(map[object.ID]string, len(ids))
	unique := make([]object.ID, 0, len(ids))
	for i, id := range ids {
		if !id.IsSet() || id.IsNull() {
			return nil, &InvalidOptionsError{
				Field:  fmt.Sprintf("IDs[%d]", i),
				Reason: "valid non-null commit ID is required",
			}
		}
		if _, exists := hexByID[id]; !exists {
			hexByID[id] = strings.ToLower(id.String())
			unique = append(unique, id)
		}
	}
	out := make(map[object.ID]string, len(unique))
	for _, id := range unique {
		hex := hexByID[id]
		n := startWidth
		if n > len(hex) {
			n = len(hex)
		}
		for n < len(hex) {
			prefix := hex[:n]
			collides := false
			for _, other := range unique {
				if other != id && strings.HasPrefix(hexByID[other], prefix) {
					collides = true
					break
				}
			}
			if collides {
				n++
				continue
			}
			if resolver != nil {
				resolved, rErr := resolver.ResolvePrefix(ctx, prefix)
				if rErr != nil {
					if errors.Is(rErr, object.ErrAmbiguousPrefix) {
						n++
						continue
					}
					if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
						return nil, rErr
					}
					if !errors.Is(rErr, object.ErrNotFound) {
						return nil, wrapStorageErr("sequencer/todo", "resolve-prefix", rErr)
					}
				} else if resolved != id {
					n++
					continue
				}
			}
			break
		}
		out[id] = hex[:n]
	}
	return out, nil
}

// FormatSequencerTodo formats `sequencer/todo` lines with unique lowercase
// hexadecimal commit abbreviations.
func FormatSequencerTodo(
	ctx context.Context,
	resolver object.PrefixResolver,
	entries []SequencerTodoEntry,
	minAbbrev int,
) ([]byte, error) {
	if ctx == nil {
		panic("statefiles: nil context.Context in FormatSequencerTodo is misuse")
	}
	ids := make([]object.ID, len(entries))
	for i, ent := range entries {
		if ent.Action != SequencerPick && ent.Action != SequencerRevert {
			return nil, &InvalidOptionsError{
				Field:  fmt.Sprintf("Entries[%d].Action", i),
				Reason: "sequencer todo action must be SequencerPick or SequencerRevert",
			}
		}
		ids[i] = ent.ID
	}
	abbrevs, err := AbbreviateSequencerIDs(ctx, resolver, ids, minAbbrev)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, ent := range entries {
		buf.WriteString(ent.Action.String())
		buf.WriteByte(' ')
		buf.WriteString(abbrevs[ent.ID])
		subj := ent.Subject
		if nl := strings.IndexAny(subj, "\r\n"); nl >= 0 {
			subj = subj[:nl]
		}
		if subj != "" {
			buf.WriteByte(' ')
			buf.WriteString(subj)
		}
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// FormatNotesMergeMessage formats the commit message of `NOTES_MERGE_PARTIAL`
// (`Merged notes from <remote> into <local>` followed, when conflictIDs is
// non-empty, by `\n\nConflicts:\n\t<full-oid>\n...` sorted in ascending
// object-ID order with no additional trailing LF).
func FormatNotesMergeMessage(
	localRef reference.Name,
	remoteRef reference.Name,
	conflictIDs []object.ID,
) ([]byte, error) {
	if remoteRef.IsZero() || !strings.HasPrefix(remoteRef.String(), "refs/") {
		return nil, &InvalidOptionsError{Field: "RemoteRef", Reason: "remote notes reference must start with \"refs/\""}
	}
	return FormatNotesMergeCommitMessage(localRef, remoteRef.String(), conflictIDs)
}

// FormatNotesMergeCommitMessage formats a notes merge commit message using an
// arbitrary non-empty remote operand spelling (such as a full `refs/notes/*`
// reference, raw commit object ID, or revision expression) alongside localRef.
func FormatNotesMergeCommitMessage(
	localRef reference.Name,
	remoteSpelling string,
	conflictIDs []object.ID,
) ([]byte, error) {
	if localRef.IsZero() || !strings.HasPrefix(localRef.String(), "refs/") {
		return nil, &InvalidOptionsError{Field: "LocalRef", Reason: "local notes reference must start with \"refs/\""}
	}
	remoteSpelling = strings.TrimSpace(remoteSpelling)
	if remoteSpelling == "" || strings.ContainsAny(remoteSpelling, "\r\n\x00") {
		return nil, &InvalidOptionsError{Field: "RemoteSpelling", Reason: "non-empty single-line remote spelling is required"}
	}
	for i, id := range conflictIDs {
		if !id.IsSet() || id.IsNull() {
			return nil, &InvalidOptionsError{
				Field:  fmt.Sprintf("ConflictIDs[%d]", i),
				Reason: "valid non-null annotated object ID is required",
			}
		}
	}
	sorted := object.NormalizeIDSet(conflictIDs)
	var buf bytes.Buffer
	buf.WriteString("Merged notes from ")
	buf.WriteString(remoteSpelling)
	buf.WriteString(" into ")
	buf.WriteString(localRef.String())
	if len(sorted) > 0 {
		buf.WriteString("\n\nConflicts:\n")
		for _, id := range sorted {
			buf.WriteByte('\t')
			buf.WriteString(strings.ToLower(id.String()))
			buf.WriteByte('\n')
		}
	}
	return buf.Bytes(), nil
}

func tfBytes(b bool) []byte {
	if b {
		return []byte("t\n")
	}
	return []byte("f\n")
}

func isNumberedMailFilename(name string) bool {
	if len(name) < 4 {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

func validateAMState(format object.Format, am AMState) error {
	if am.Next <= 0 || am.Last <= 0 {
		return &InvalidOptionsError{Field: "Next", Reason: "AM Next and Last counts must be positive"}
	}
	if _, err := FormatSingleQuotedArgv(am.ApplyOpt, false); err != nil {
		return err
	}
	if am.Author != nil {
		if _, err := FormatAuthorScript(*am.Author, true); err != nil {
			return err
		}
	}
	if _, err := formatRewrittenPairs(format, am.Rewritten); err != nil {
		return err
	}
	if am.AbortSafety.IsSet() {
		if _, err := formatIDLine(format, "AbortSafety", am.AbortSafety, false); err != nil {
			return err
		}
	}
	if am.OriginalCommit.IsSet() {
		if _, err := formatIDLine(format, "OriginalCommit", am.OriginalCommit, false); err != nil {
			return err
		}
	}
	for n := range am.Mails {
		if n <= 0 {
			return &InvalidOptionsError{Field: "Mails", Reason: "mail patch number must be positive"}
		}
	}
	if am.Keep != "" && am.Keep != "t" && am.Keep != "f" && am.Keep != "b" {
		return &InvalidOptionsError{Field: "Keep", Reason: "Keep must be empty, t, f, or b"}
	}
	if am.Scissors != "" && am.Scissors != "t" && am.Scissors != "f" {
		return &InvalidOptionsError{Field: "Scissors", Reason: "Scissors must be empty, t, or f"}
	}
	if am.QuotedCR != "" && am.QuotedCR != "nowarn" && am.QuotedCR != "warn" && am.QuotedCR != "strip" {
		return &InvalidOptionsError{Field: "QuotedCR", Reason: "QuotedCR must be empty, nowarn, warn, or strip"}
	}
	return nil
}

// WriteAMState publishes standalone `rebase-apply/` state in exact start order:
// split mails, options, `applying` marker, and `abort-safety` before `next` and
// `last`.
func WriteAMState(
	ctx context.Context,
	tree WritableStateTree,
	refs reference.Updater,
	am AMState,
	origHead *object.ID,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in WriteAMState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	format, err := resolveWriteFormat(refs, opts)
	if err != nil {
		return err
	}
	plan, err := PlanWriteAMState(format, am, origHead, nil)
	if err != nil {
		return err
	}
	if plan.HasRefUpdates() && refs == nil {
		return &InvalidOptionsError{Field: "Refs", Reason: "non-nil reference.Updater is required when reference updates are emitted"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	plan, err = PlanWriteAMState(format, am, origHead, listExistingMailNames(ctx, tree))
	if err != nil {
		return err
	}
	return ApplyStateMutationPlan(ctx, tree, refs, plan, opts.LockWaitBound)
}

// AdvanceAMState removes `author-script`, `final-commit`, `original-commit`,
// and `REBASE_HEAD`, updates `abort-safety`, and increments `next` while
// retaining numbered mail files until the `am` sequence ends.
func AdvanceAMState(
	ctx context.Context,
	tree WritableStateTree,
	refs reference.Updater,
	newAbortSafety object.ID,
	nextPatch int,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in AdvanceAMState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	format, err := resolveWriteFormat(refs, opts)
	if err != nil {
		return err
	}
	plan, err := PlanAdvanceAMState(format, newAbortSafety, nextPatch)
	if err != nil {
		return err
	}
	return ApplyStateMutationPlan(ctx, tree, refs, plan, opts.LockWaitBound)
}

// ClearAMState removes `rebase-apply/` after reference/index/file changes are
// durable while keeping `ORIG_HEAD`.
func ClearAMState(ctx context.Context, tree WritableStateTree) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in ClearAMState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	return ApplyStateMutationPlan(ctx, tree, nil, PlanClearAMState(), 0)
}

// WriteBisectState publishes `BISECT_START` and `BISECT_NAMES` before
// `BISECT_LOG` (because `BISECT_LOG` is the active-detection file!), along with
// any terms, markers, and expected/head root references.
func WriteBisectState(
	ctx context.Context,
	tree WritableStateTree,
	refs reference.Updater,
	bs BisectState,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in WriteBisectState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	format, err := resolveWriteFormat(refs, opts)
	if err != nil {
		return err
	}
	plan, err := PlanWriteBisectState(format, bs)
	if err != nil {
		return err
	}
	return ApplyStateMutationPlan(ctx, tree, refs, plan, opts.LockWaitBound)
}

// ClearBisectState removes only bisection-owned `BISECT_*` files and
// `refs/bisect/*` references while leaving any concurrent merge or sequence
// record untouched.
func ClearBisectState(ctx context.Context, tree WritableStateTree, refs reference.Updater) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in ClearBisectState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	if refs == nil {
		return &InvalidOptionsError{Field: "Refs", Reason: "non-nil reference.Updater is required when reference updates are emitted"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var bisectRefNames []string
	if raw := rawRefUpdater(refs); raw != nil {
		if scanner, ok := reference.UnwrapAs[reference.Scanner](raw); ok {
			_ = scanner.Each(ctx, "refs/bisect/", func(r reference.Ref) error {
				bisectRefNames = append(bisectRefNames, r.Name)
				return nil
			})
		}
	}
	return ApplyStateMutationPlan(ctx, tree, refs, PlanClearBisectState(bisectRefNames), 0)
}

// WriteNotesMergeState installs notes-merge conflict state in exact native
// installation order: `NOTES_MERGE_WORKTREE` and its `<annotated-oid>` conflict
// files first, then `NOTES_MERGE_PARTIAL`, then symbolic `NOTES_MERGE_REF`.
func WriteNotesMergeState(
	ctx context.Context,
	tree WritableStateTree,
	refs reference.Updater,
	ns NotesMergeState,
	conflictFiles map[object.ID][]byte,
	opts WriteOptions,
) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in WriteNotesMergeState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	format, err := resolveWriteFormat(refs, opts)
	if err != nil {
		return err
	}
	plan, err := PlanWriteNotesMergeState(format, ns, conflictFiles)
	if err != nil {
		return err
	}
	return ApplyStateMutationPlan(ctx, tree, refs, plan, opts.LockWaitBound)
}

// ClearNotesMergeState deletes `NOTES_MERGE_PARTIAL` and symbolic
// `NOTES_MERGE_REF` itself (`NoDeref: true`, never deleting the destination
// notes reference!), then removes all contents of `NOTES_MERGE_WORKTREE` while
// retaining the empty top-level `NOTES_MERGE_WORKTREE` directory.
func ClearNotesMergeState(ctx context.Context, tree WritableStateTree, refs reference.Updater) error {
	if ctx == nil {
		panic("statefiles: nil context.Context in ClearNotesMergeState is misuse")
	}
	if tree == nil {
		return &InvalidOptionsError{Field: "Tree", Reason: "nil WritableStateTree"}
	}
	if refs == nil {
		return &InvalidOptionsError{Field: "Refs", Reason: "non-nil reference.Updater is required when reference updates are emitted"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := tree.ReadDir(ctx, "NOTES_MERGE_WORKTREE")
	hasDir := err == nil
	if err != nil && !errors.Is(err, ErrNoEntry) {
		return wrapStorageErr("NOTES_MERGE_WORKTREE", "readdir", err)
	}
	return ApplyStateMutationPlan(ctx, tree, refs, PlanClearNotesMergeState(entries, hasDir), 0)
}
