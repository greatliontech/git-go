package replace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	objreplace "github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
)

const (
	// DefaultGraftsPath is the standard relative path of a legacy grafts file
	// inside a repository's common directory (`info/grafts`).
	DefaultGraftsPath = "info/grafts"
)

// Target holds the unwrapped object and reference store capabilities acted on
// by replacement operations.
type Target struct {
	format object.Format
	objs   object.Reader
	refs   reference.Reader
}

// Valid reports whether t holds a valid format and reference reader.
func (t Target) Valid() bool {
	return t.format.Valid() && t.refs != nil
}

// Format returns the hash format of t.
func (t Target) Format() object.Format {
	return t.format
}

// Objects returns the unwrapped [object.Reader] of t, or nil when constructed
// for reference-only operations such as [Delete].
func (t Target) Objects() object.Reader {
	return t.objs
}

// References returns the [reference.Reader] of t.
func (t Target) References() reference.Reader {
	return t.refs
}

// ForStores constructs a [Target] from narrow [object.Reader] (optional for
// [Delete]) and [reference.Reader] capabilities. Mutating operations unwrap
// [reference.Store] and [object.Persister] on demand.
func ForStores(objs object.Reader, refs reference.Reader, format object.Format) (Target, error) {
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "replace.ForStores",
		}
	}
	if format != object.FormatUnset && !format.Valid() {
		return Target{}, &object.InvalidIDError{Format: format}
	}
	var inferred object.Format
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
			oFmt := f.Format()
			if !oFmt.Valid() {
				return Target{}, &object.InvalidIDError{Format: oFmt}
			}
			inferred = oFmt
		}
	}
	if f, ok := reference.UnwrapAs[object.Formatter](refs); ok {
		rFmt := f.Format()
		if !rFmt.Valid() {
			return Target{}, &object.InvalidIDError{Format: rFmt}
		}
		if inferred.Valid() && inferred != rFmt {
			return Target{}, &object.FormatMismatchError{
				Expected: inferred,
				Actual:   rFmt,
			}
		}
		inferred = rFmt
	}
	if format.Valid() {
		if inferred.Valid() && inferred != format {
			return Target{}, &object.FormatMismatchError{
				Expected: inferred,
				Actual:   format,
			}
		}
		inferred = format
	}
	if !inferred.Valid() {
		inferred = object.SHA1
	}
	return Target{
		format: inferred,
		objs:   objs,
		refs:   refs,
	}, nil
}

// ForRepository constructs a [Target] backed by repo's unwrapped
// [repository.Repository.RawObjects] and coordinated
// [repository.Repository.References] view.
func ForRepository(repo *repository.Repository) (Target, error) {
	if repo == nil {
		return Target{}, &InvalidOptionsError{
			Operation: "ForRepository",
			Option:    "Repository",
			Reason:    "nil *repository.Repository",
		}
	}
	objs := repo.RawObjects()
	if objs == nil {
		return Target{}, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "replace.ForRepository",
		}
	}
	refs := repo.References()
	if refs == nil {
		return Target{}, &reference.CapabilityUnavailableError{
			Capability: "reference.Reader",
			Subject:    "replace.ForRepository",
		}
	}
	return ForStores(objs, refs, repo.Format())
}

func (t Target) requireRefStore(op string) (object.Format, reference.Store, error) {
	if !t.format.Valid() {
		if t.refs == nil {
			return object.FormatUnset, nil, &reference.CapabilityUnavailableError{
				Capability: "reference.Store",
				Subject:    "replace." + op,
			}
		}
		return object.FormatUnset, nil, &object.InvalidIDError{Format: t.format}
	}
	if t.refs == nil {
		return object.FormatUnset, nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "replace." + op,
		}
	}
	refStore, ok := reference.UnwrapAs[reference.Store](t.refs)
	if !ok {
		return object.FormatUnset, nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Store",
			Subject:    "replace." + op,
		}
	}
	return t.format, refStore, nil
}

func (t Target) requireCreateCaps(op string) (object.Format, object.Reader, reference.Store, error) {
	if t.objs == nil {
		return object.FormatUnset, nil, nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "replace." + op,
		}
	}
	format, refStore, err := t.requireRefStore(op)
	if err != nil {
		return object.FormatUnset, nil, nil, err
	}
	return format, t.objs, refStore, nil
}

func (t Target) requireMutateAll(op string) (object.Format, object.Reader, object.Persister, reference.Store, error) {
	format, objs, refStore, err := t.requireCreateCaps(op)
	if err != nil {
		return object.FormatUnset, nil, nil, nil, err
	}
	persister, ok := object.UnwrapAs[object.Persister](objs)
	if !ok {
		return object.FormatUnset, nil, nil, nil, &object.CapabilityUnavailableError{
			Capability: "object.Persister",
			Subject:    "replace." + op,
		}
	}
	return format, objs, persister, refStore, nil
}

// ValidateRefBase rejects any replacement namespace outside `refs/replace/`
// (such as `GIT_REPLACE_REF_BASE`) as [*InvalidOptionsError].
func ValidateRefBase(op, refBase string) error {
	if refBase == "" || refBase == "refs/replace" || refBase == objreplace.RefPrefix {
		return nil
	}
	return &InvalidOptionsError{
		Operation: op,
		Option:    "RefBase",
		Value:     refBase,
		Reason:    "replacement namespace outside refs/replace/ is not supported",
	}
}

func attachReflogMeta(ctx context.Context, actor opt.Val[object.Identity], msg string) context.Context {
	if !actor.IsSet() && msg == "" {
		return ctx
	}
	v, _ := actor.Get()
	return reflog.WithLogMetadata(ctx, v, msg)
}

func batchWithWaitBound(updates []reference.Update, waitBound time.Duration) reference.Batch {
	b := reference.Batch{Updates: updates}
	if waitBound > 0 {
		b.LockTimeout = opt.Of(waitBound)
	}
	return b
}

// -----------------------------------------------------------------------------
// Create
// -----------------------------------------------------------------------------

// CreateOptions configures [Create] using plain scalar fields.
type CreateOptions struct {
	Force         bool
	RefBase       string
	Actor         opt.Val[object.Identity]
	Message       string
	LockWaitBound time.Duration
}

// DefaultCreateOptions returns standard [CreateOptions] (`Force: false`).
func DefaultCreateOptions() CreateOptions {
	return CreateOptions{}
}

// CreateResult reports the created or overwritten replacement reference and
// batch outcome.
type CreateResult struct {
	RefName     reference.Name
	OriginalID  object.ID
	TargetID    object.ID
	Kind        object.Kind
	OldValue    reference.Value
	HadOldValue bool
	NewValue    reference.Value
	BatchResult reference.BatchResult
}

// Create installs `refs/replace/<originalID>` -> `replacementID` after
// rejecting alternate namespaces, self-replacement (`originalID ==
// replacementID`, even with `Force: true`), missing unwrapped objects, and
// mismatched `object.Kind`s.
func Create(
	ctx context.Context,
	target Target,
	originalID, replacementID object.ID,
	opts CreateOptions,
) (CreateResult, error) {
	if ctx == nil {
		panic("replace: nil context.Context in Create is misuse")
	}
	if err := ValidateRefBase("Create", opts.RefBase); err != nil {
		return CreateResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return CreateResult{}, &InvalidOptionsError{
			Operation: "Create",
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	format, objs, refStore, err := target.requireCreateCaps("Create")
	if err != nil {
		return CreateResult{}, err
	}
	if err := objreplace.ValidateCreatePair(format, originalID, replacementID); err != nil {
		return CreateResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return CreateResult{}, err
	}

	origObj, err := objs.Object(ctx, originalID)
	if err != nil {
		return CreateResult{}, err
	}
	replObj, err := objs.Object(ctx, replacementID)
	if err != nil {
		return CreateResult{}, err
	}
	if origObj.Kind() != replObj.Kind() {
		return CreateResult{}, &objreplace.TypeMismatchError{
			RequestedID:  originalID,
			OriginalID:   originalID,
			TargetID:     replacementID,
			OriginalKind: origObj.Kind(),
			TargetKind:   replObj.Kind(),
		}
	}

	refName, err := objreplace.RefName(originalID)
	if err != nil {
		return CreateResult{}, err
	}

	oldExp := reference.ExpectNoRef()
	var oldVal reference.Value
	hadOld := false
	if opts.Force {
		rawRefs := reference.RawView(refStore)
		if rawRefs == nil {
			rawRefs = refStore
		}
		curVal, lErr := rawRefs.Lookup(ctx, refName)
		if lErr == nil {
			oldExp = reference.ExpectValue(curVal)
			oldVal = curVal
			hadOld = true
		} else if !errors.Is(lErr, reference.ErrNotExist) {
			return CreateResult{}, lErr
		}
	}

	newVal := reference.MustDirect(replacementID)
	updCtx := attachReflogMeta(ctx, opts.Actor, opts.Message)
	bRes, err := refStore.Update(updCtx, batchWithWaitBound([]reference.Update{{
		Name:    refName,
		Old:     oldExp,
		New:     reference.SetDirect(replacementID),
		NoDeref: true,
	}}, opts.LockWaitBound))
	if err != nil {
		return CreateResult{}, err
	}
	return CreateResult{
		RefName:     refName,
		OriginalID:  originalID,
		TargetID:    replacementID,
		Kind:        origObj.Kind(),
		OldValue:    oldVal,
		HadOldValue: hadOld,
		NewValue:    newVal,
		BatchResult: bRes,
	}, nil
}

// -----------------------------------------------------------------------------
// Delete
// -----------------------------------------------------------------------------

// DeleteOptions configures [Delete] using plain scalar fields.
type DeleteOptions struct {
	RefBase       string
	Actor         opt.Val[object.Identity]
	Message       string
	LockWaitBound time.Duration
}

// DefaultDeleteOptions returns standard [DeleteOptions].
func DefaultDeleteOptions() DeleteOptions {
	return DeleteOptions{}
}

// DeleteRecord describes one deleted replacement reference.
type DeleteRecord struct {
	RefName    reference.Name
	OriginalID object.ID
	OldValue   reference.Value
}

// DeleteResult reports deleted replacement references and the batch outcome.
type DeleteResult struct {
	Deleted     []DeleteRecord
	BatchResult reference.BatchResult
}

// Delete removes the `refs/replace/<id>` references for originalIDs in one
// repository batch with observed value expectations, preserving stored objects
// and failing under the batch contract when a requested replacement reference
// does not exist.
func Delete(
	ctx context.Context,
	target Target,
	originalIDs []object.ID,
	opts DeleteOptions,
) (DeleteResult, error) {
	if ctx == nil {
		panic("replace: nil context.Context in Delete is misuse")
	}
	if err := ValidateRefBase("Delete", opts.RefBase); err != nil {
		return DeleteResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return DeleteResult{}, &InvalidOptionsError{
			Operation: "Delete",
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	format, refStore, err := target.requireRefStore("Delete")
	if err != nil {
		return DeleteResult{}, err
	}
	if len(originalIDs) == 0 {
		return DeleteResult{}, &InvalidOptionsError{
			Operation: "Delete",
			Option:    "OriginalIDs",
			Reason:    "at least one original object ID is required",
		}
	}

	refNames := make([]reference.Name, len(originalIDs))
	seen := make(map[object.ID]struct{}, len(originalIDs))
	for i, id := range originalIDs {
		if err := object.ValidateLookupID(format, id); err != nil {
			return DeleteResult{}, err
		}
		if _, dup := seen[id]; dup {
			return DeleteResult{}, &InvalidOptionsError{
				Operation: "Delete",
				Option:    "OriginalIDs",
				Value:     id.String(),
				Reason:    "duplicate original object ID in delete request",
			}
		}
		seen[id] = struct{}{}
		rn, nErr := objreplace.RefName(id)
		if nErr != nil {
			return DeleteResult{}, nErr
		}
		refNames[i] = rn
	}
	if err := ctx.Err(); err != nil {
		return DeleteResult{}, err
	}

	rawRefs := reference.RawView(refStore)
	if rawRefs == nil {
		rawRefs = refStore
	}
	updates := make([]reference.Update, len(originalIDs))
	records := make([]DeleteRecord, len(originalIDs))
	for i, id := range originalIDs {
		rn := refNames[i]
		curVal, lErr := rawRefs.Lookup(ctx, rn)
		var oldExp reference.Expectation
		if lErr == nil {
			oldExp = reference.ExpectValue(curVal)
			records[i] = DeleteRecord{
				RefName:    rn,
				OriginalID: id,
				OldValue:   curVal,
			}
		} else if errors.Is(lErr, reference.ErrNotExist) {
			// Submit non-absent expectation so the single repository batch fails atomically
			// under the batch contract.
			oldExp = reference.ExpectID(id)
		} else {
			return DeleteResult{}, lErr
		}
		updates[i] = reference.Update{
			Name:    rn,
			Old:     oldExp,
			New:     reference.Delete(),
			NoDeref: true,
		}
	}

	updCtx := attachReflogMeta(ctx, opts.Actor, opts.Message)
	bRes, err := refStore.Update(updCtx, batchWithWaitBound(updates, opts.LockWaitBound))
	if err != nil {
		return DeleteResult{}, err
	}
	return DeleteResult{
		Deleted:     records,
		BatchResult: bRes,
	}, nil
}

// -----------------------------------------------------------------------------
// List
// -----------------------------------------------------------------------------

// ListOptions configures read-only [List] using plain scalar fields.
type ListOptions struct {
	Pattern      string
	Glob         pattern.GlobCompiler
	InspectKinds bool
	RefBase      string
}

// DefaultListOptions returns standard [ListOptions] (`Pattern: "*"`).
func DefaultListOptions() ListOptions {
	return ListOptions{
		Pattern: "*",
	}
}

// ListRecord holds one replacement entry returned by [List].
type ListRecord struct {
	RefName      reference.Name
	OriginalID   object.ID
	TargetID     object.ID
	OriginalKind object.Kind
	TargetKind   object.Kind
	HasKinds     bool
}

// List enumerates `refs/replace/` in reference order, validates canonical
// replacement names and direct values, matches each suffix against opts.Pattern
// (default `"*"`, case-sensitive), and optionally inspects unwrapped object
// kinds when `opts.InspectKinds` is true.
func List(
	ctx context.Context,
	objs object.Reader,
	refs reference.Scanner,
	format object.Format,
	opts ListOptions,
) ([]ListRecord, error) {
	if ctx == nil {
		panic("replace: nil context.Context in List is misuse")
	}
	if err := ValidateRefBase("List", opts.RefBase); err != nil {
		return nil, err
	}
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if refs == nil {
		return nil, &reference.CapabilityUnavailableError{
			Capability: "reference.Scanner",
			Subject:    "replace.List",
		}
	}
	if opts.InspectKinds && objs == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "object.Reader",
			Subject:    "replace.List",
		}
	}
	if fn, ok := opts.Glob.(pattern.GlobCompilerFunc); ok && fn == nil {
		return nil, &InvalidOptionsError{
			Operation: "List",
			Option:    "Glob",
			Reason:    "nil GlobCompilerFunc",
		}
	}

	patStr := opts.Pattern
	if patStr == "" {
		patStr = "*"
	}
	glob := opts.Glob
	if glob == nil {
		glob = wildmatch.Compiler()
	}
	matcher, err := glob.CompileGlob(patStr, pattern.GlobOptions{})
	if err != nil {
		return nil, &InvalidOptionsError{
			Operation: "List",
			Option:    "Pattern",
			Value:     patStr,
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	if matcher == nil {
		return nil, &InvalidOptionsError{
			Operation: "List",
			Option:    "Pattern",
			Value:     patStr,
			Reason:    "glob compiler returned nil Matcher",
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	loadedMap, err := objreplace.LoadFromRefs(ctx, format, refs)
	if err != nil {
		return nil, err
	}

	var out []ListRecord
	for _, entry := range loadedMap.Entries() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		suffix := strings.TrimPrefix(entry.RefName, objreplace.RefPrefix)
		if !matcher.Match(suffix) {
			continue
		}
		rn, nErr := reference.NewName(entry.RefName)
		if nErr != nil {
			return nil, nErr
		}
		rec := ListRecord{
			RefName:    rn,
			OriginalID: entry.OriginalID,
			TargetID:   entry.TargetID,
		}
		if opts.InspectKinds {
			oObj, oErr := objs.Object(ctx, entry.OriginalID)
			if oErr != nil {
				return nil, oErr
			}
			tObj, tErr := objs.Object(ctx, entry.TargetID)
			if tErr != nil {
				return nil, tErr
			}
			rec.OriginalKind = oObj.Kind()
			rec.TargetKind = tObj.Kind()
			rec.HasKinds = true
		}
		out = append(out, rec)
	}
	return out, nil
}

// -----------------------------------------------------------------------------
// Graft, EditRaw, & ConvertGraftFile
// -----------------------------------------------------------------------------

// GraftOptions configures [Graft] using plain scalar fields.
type GraftOptions struct {
	Force         bool
	RefBase       string
	Actor         opt.Val[object.Identity]
	Message       string
	LockWaitBound time.Duration
}

// DefaultGraftOptions returns standard [GraftOptions].
func DefaultGraftOptions() GraftOptions {
	return GraftOptions{}
}

// GraftResult reports the persisted grafted commit and created replacement
// reference.
type GraftResult struct {
	Unchanged         bool
	OriginalID        object.ID
	PersistedCommitID object.ID
	Created           CreateResult
}

func readUnwrappedRawObject(ctx context.Context, objs object.Reader, id object.ID) (object.Kind, []byte, error) {
	obj, err := objs.Object(ctx, id)
	if err != nil {
		return 0, nil, err
	}
	rc, err := obj.Open(ctx)
	if err != nil {
		return 0, nil, err
	}
	data, rErr := io.ReadAll(rc)
	cErr := rc.Close()
	if jErr := errors.Join(rErr, cErr); jErr != nil {
		return 0, nil, jErr
	}
	return obj.Kind(), data, nil
}

type rawHeaderField struct {
	key   string
	lines [][]byte
}

func parseRawCommitHeadersAndBody(origCommitID object.ID, raw []byte) ([]rawHeaderField, []byte, error) {
	var fields []rawHeaderField
	offset := 0
	for offset < len(raw) {
		nl := bytes.IndexByte(raw[offset:], '\n')
		var line []byte
		if nl < 0 {
			line = raw[offset:]
			offset = len(raw)
		} else {
			line = raw[offset : offset+nl+1]
			offset += nl + 1
		}
		// Blank LF line ends the commit header section; remaining bytes are body.
		if len(line) == 1 && line[0] == '\n' {
			return fields, raw[offset-1:], nil
		}
		if len(line) == 0 {
			break
		}
		// Space-led continuation line attaches to the preceding header field.
		if line[0] == ' ' && len(fields) > 0 {
			last := &fields[len(fields)-1]
			last.lines = append(last.lines, line)
			continue
		}
		sp := bytes.IndexByte(line, ' ')
		if sp <= 0 {
			return nil, nil, &MalformedCommitHeaderError{
				RequestedID: origCommitID,
				Reason:      "malformed commit header line",
			}
		}
		key := string(line[:sp])
		fields = append(fields, rawHeaderField{
			key:   key,
			lines: [][]byte{line},
		})
	}
	return fields, nil, nil
}

func extractMergetagTargetID(format object.Format, field rawHeaderField) (object.ID, bool) {
	if len(field.lines) == 0 {
		return object.ID{}, false
	}
	// First line is `mergetag object <hex>\n`.
	first := bytes.TrimPrefix(field.lines[0], []byte("mergetag "))
	var unindented bytes.Buffer
	unindented.Write(first)
	for _, cont := range field.lines[1:] {
		if len(cont) > 0 && cont[0] == ' ' {
			unindented.Write(cont[1:])
		} else {
			unindented.Write(cont)
		}
	}
	payload := unindented.Bytes()
	nl := bytes.IndexByte(payload, '\n')
	firstTagLine := payload
	if nl >= 0 {
		firstTagLine = payload[:nl]
	}
	hexPart, ok := bytes.CutPrefix(firstTagLine, []byte("object "))
	if !ok {
		return object.ID{}, false
	}
	id, err := object.ParseID(format, string(bytes.TrimSpace(hexPart)))
	if err != nil {
		return object.ID{}, false
	}
	return id, true
}

func spliceGraftedCommitBytes(
	format object.Format,
	origCommitID object.ID,
	raw []byte,
	newParents []object.ID,
) ([]byte, error) {
	fields, bodyWithLeadingLF, err := parseRawCommitHeadersAndBody(origCommitID, raw)
	if err != nil {
		return nil, err
	}

	parentSet := make(map[object.ID]bool, len(newParents))
	for _, pid := range newParents {
		parentSet[pid] = true
	}

	var out bytes.Buffer
	out.Grow(len(raw) + len(newParents)*72)
	insertedParents := false

	writeNewParents := func() {
		if insertedParents {
			return
		}
		insertedParents = true
		for _, pid := range newParents {
			out.WriteString("parent ")
			out.WriteString(pid.String())
			out.WriteByte('\n')
		}
	}

	for _, f := range fields {
		switch f.key {
		case "tree":
			for _, l := range f.lines {
				out.Write(l)
			}
			writeNewParents()
		case "parent":
			// Replace original positional parent lines.
			writeNewParents()
		case "gpgsig", "gpgsig-sha256":
			// Strip invalidated signatures and their space-led continuations.
			continue
		case "mergetag":
			// Refuse if a retained mergetag no longer names a supplied parent.
			taggedID, ok := extractMergetagTargetID(format, f)
			if !ok || !parentSet[taggedID] {
				return nil, &PreconditionError{
					Operation:   "Graft",
					RequestedID: origCommitID,
					Rule:        "mergetag-parent-mismatch",
					Reason:      "retained mergetag no longer names any supplied parent commit",
				}
			}
			for _, l := range f.lines {
				out.Write(l)
			}
		default:
			if !insertedParents {
				writeNewParents()
			}
			for _, l := range f.lines {
				out.Write(l)
			}
		}
	}
	if !insertedParents {
		writeNewParents()
	}
	out.Write(bodyWithLeadingLF)
	return out.Bytes(), nil
}

func publishRawReplacementContent(
	ctx context.Context,
	opName string,
	target Target,
	objs object.Reader,
	persister object.Persister,
	format object.Format,
	originalID object.ID,
	kind object.Kind,
	rawPayload []byte,
	allowEqualNoop bool,
	createOpts CreateOptions,
) (object.ID, CreateResult, bool, error) {
	newID, err := object.ComputeID(ctx, format, kind, object.NewBytesContent(rawPayload))
	if err != nil {
		return object.ID{}, CreateResult{}, false, err
	}
	if newID == originalID {
		if allowEqualNoop {
			return originalID, CreateResult{}, true, nil
		}
		return object.ID{}, CreateResult{}, false, &PreconditionError{
			Operation:   opName,
			RequestedID: originalID,
			SelectedID:  newID,
			Rule:        "unchanged-object",
			Reason:      fmt.Sprintf("%s produced original object ID %s unchanged", opName, originalID),
		}
	}

	lazyObj, err := object.NewLazyObject(newID, kind, object.NewBytesContent(bytes.Clone(rawPayload)), objs)
	if err != nil {
		return object.ID{}, CreateResult{}, false, err
	}
	if pErr := persister.Persist(ctx, lazyObj); pErr != nil {
		return object.ID{}, CreateResult{}, false, &PublishFailureError{
			Operation:   opName,
			RequestedID: originalID,
			SelectedID:  newID,
			Unknown:     errors.Is(pErr, object.ErrOutcomeUnknown) || errors.Is(pErr, reference.ErrOutcomeUnknown),
			Cause:       pErr,
		}
	}

	cRes, cErr := Create(ctx, target, originalID, newID, createOpts)
	if cErr != nil {
		return newID, CreateResult{}, false, &PublishFailureError{
			Operation:    opName,
			RequestedID:  originalID,
			SelectedID:   newID,
			PersistedID:  newID,
			HasPersisted: true,
			Unknown:      errors.Is(cErr, object.ErrOutcomeUnknown) || errors.Is(cErr, reference.ErrOutcomeUnknown),
			Cause:        cErr,
		}
	}
	return newID, cRes, false, nil
}

func graftInternal(
	ctx context.Context,
	target Target,
	originalCommitID object.ID,
	parentSpecs []object.ID,
	opts GraftOptions,
	allowEqualNoop bool,
) (GraftResult, error) {
	if err := ValidateRefBase("Graft", opts.RefBase); err != nil {
		return GraftResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return GraftResult{}, &InvalidOptionsError{
			Operation: "Graft",
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	format, objs, persister, _, err := target.requireMutateAll("Graft")
	if err != nil {
		return GraftResult{}, err
	}
	if err := object.ValidateLookupID(format, originalCommitID); err != nil {
		return GraftResult{}, err
	}
	for _, pid := range parentSpecs {
		if err := object.ValidateLookupID(format, pid); err != nil {
			return GraftResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return GraftResult{}, err
	}

	kind, rawOrig, err := readUnwrappedRawObject(ctx, objs, originalCommitID)
	if err != nil {
		return GraftResult{}, err
	}
	if kind != object.KindCommit {
		return GraftResult{}, &object.UnexpectedObjectTypeError{
			ID:       originalCommitID,
			Expected: object.KindCommit,
			Actual:   kind,
		}
	}

	peeledParents := make([]object.ID, len(parentSpecs))
	for i, ps := range parentSpecs {
		pObj, oErr := objs.Object(ctx, ps)
		if oErr != nil {
			return GraftResult{}, oErr
		}
		peeled, pErr := revision.PeelToKind(ctx, object.BindReader(pObj, objs), object.KindCommit)
		if pErr != nil {
			return GraftResult{}, pErr
		}
		peeledParents[i] = peeled.ID()
	}

	spliced, err := spliceGraftedCommitBytes(format, originalCommitID, rawOrig, peeledParents)
	if err != nil {
		return GraftResult{}, err
	}

	newID, cRes, unchanged, err := publishRawReplacementContent(
		ctx,
		"Graft",
		target,
		objs,
		persister,
		format,
		originalCommitID,
		object.KindCommit,
		spliced,
		allowEqualNoop,
		CreateOptions{
			Force:         opts.Force,
			RefBase:       opts.RefBase,
			Actor:         opts.Actor,
			Message:       opts.Message,
			LockWaitBound: opts.LockWaitBound,
		},
	)
	if err != nil {
		return GraftResult{OriginalID: originalCommitID, PersistedCommitID: newID}, err
	}
	if unchanged {
		return GraftResult{
			Unchanged:         true,
			OriginalID:        originalCommitID,
			PersistedCommitID: originalCommitID,
		}, nil
	}
	return GraftResult{
		OriginalID:        originalCommitID,
		PersistedCommitID: newID,
		Created:           cRes,
	}, nil
}

// Graft reads originalCommitID from target.Objects without replacement, splices
// its parent header lines with peeled parentSpecs in caller order (retaining
// duplicate parents, stripping invalidated `gpgsig`/`gpgsig-sha256` headers and
// continuations, and refusing orphaned `mergetag` headers), persists the exact
// spliced commit bytes, and installs `refs/replace/<originalCommitID>`.
func Graft(
	ctx context.Context,
	target Target,
	originalCommitID object.ID,
	parentSpecs []object.ID,
	opts GraftOptions,
) (GraftResult, error) {
	if ctx == nil {
		panic("replace: nil context.Context in Graft is misuse")
	}
	return graftInternal(ctx, target, originalCommitID, parentSpecs, opts, false)
}

// EditRawOptions configures [EditRaw] using plain scalar fields.
type EditRawOptions struct {
	Force         bool
	RefBase       string
	Actor         opt.Val[object.Identity]
	Message       string
	LockWaitBound time.Duration
}

// DefaultEditRawOptions returns standard [EditRawOptions].
func DefaultEditRawOptions() EditRawOptions {
	return EditRawOptions{}
}

// EditRawResult reports the persisted replacement object and created
// replacement reference from [EditRaw].
type EditRawResult struct {
	OriginalID  object.ID
	PersistedID object.ID
	Kind        object.Kind
	Created     CreateResult
}

// EditRaw persists caller-supplied rawPayload bytes under originalID's
// unwrapped `object.Kind` and installs `refs/replace/<originalID>`, refusing
// unchanged content with [*PreconditionError] without spawning an external
// editor.
func EditRaw(
	ctx context.Context,
	target Target,
	originalID object.ID,
	rawPayload []byte,
	opts EditRawOptions,
) (EditRawResult, error) {
	if ctx == nil {
		panic("replace: nil context.Context in EditRaw is misuse")
	}
	if err := ValidateRefBase("EditRaw", opts.RefBase); err != nil {
		return EditRawResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return EditRawResult{}, &InvalidOptionsError{
			Operation: "EditRaw",
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	format, objs, persister, _, err := target.requireMutateAll("EditRaw")
	if err != nil {
		return EditRawResult{}, err
	}
	if err := object.ValidateLookupID(format, originalID); err != nil {
		return EditRawResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return EditRawResult{}, err
	}

	origObj, err := objs.Object(ctx, originalID)
	if err != nil {
		return EditRawResult{}, err
	}
	kind := origObj.Kind()

	newID, cRes, _, err := publishRawReplacementContent(
		ctx,
		"EditRaw",
		target,
		objs,
		persister,
		format,
		originalID,
		kind,
		rawPayload,
		false,
		CreateOptions{
			Force:         opts.Force,
			RefBase:       opts.RefBase,
			Actor:         opts.Actor,
			Message:       opts.Message,
			LockWaitBound: opts.LockWaitBound,
		},
	)
	if err != nil {
		return EditRawResult{OriginalID: originalID, PersistedID: newID, Kind: kind}, err
	}
	return EditRawResult{
		OriginalID:  originalID,
		PersistedID: newID,
		Kind:        kind,
		Created:     cRes,
	}, nil
}

// GraftEntry is one parsed non-comment line from a Git grafts stream.
type GraftEntry struct {
	Line    int
	RawLine string
	Commit  object.ID
	Parents []object.ID
}

// ConvertGraftFileOptions configures [ConvertGraftFile] using plain scalar
// fields.
type ConvertGraftFileOptions struct {
	Force         bool
	GraftsPath    string
	RefBase       string
	Actor         opt.Val[object.Identity]
	Message       string
	LockWaitBound time.Duration
}

// DefaultConvertGraftFileOptions returns standard [ConvertGraftFileOptions]
// (`GraftsPath: "info/grafts"`).
func DefaultConvertGraftFileOptions() ConvertGraftFileOptions {
	return ConvertGraftFileOptions{
		GraftsPath: DefaultGraftsPath,
	}
}

// GraftLineResult describes one processed graft line in [ConvertGrafts] or
// [ConvertGraftFile].
type GraftLineResult struct {
	Line   int
	Result GraftResult
}

// ConvertGraftFileResult reports all processed lines and removal of the input
// grafts file.
type ConvertGraftFileResult struct {
	Lines       []GraftLineResult
	FileRemoved bool
}

type parsedGraftLine struct {
	lineNum int
	raw     string
	tokens  []string
}

func splitGraftTokens(line string) []string {
	var out []string
	start := -1
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ', '\t', '\r', '\n':
			if start >= 0 {
				out = append(out, line[start:i])
				start = -1
			}
		default:
			if start < 0 {
				start = i
			}
		}
	}
	if start >= 0 {
		out = append(out, line[start:])
	}
	return out
}

func scanGraftLines(r io.Reader) ([]parsedGraftLine, error) {
	rawBytes, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var activeLines []parsedGraftLine
	rawStr := string(rawBytes)
	lineNo := 0
	for rest := rawStr; len(rest) > 0; {
		lineNo++
		var line string
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			line = rest
			rest = ""
		}
		trimmedCR := strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(trimmedCR, "#") {
			continue
		}
		tokens := splitGraftTokens(trimmedCR)
		if len(tokens) == 0 {
			continue
		}
		activeLines = append(activeLines, parsedGraftLine{
			lineNum: lineNo,
			raw:     trimmedCR,
			tokens:  tokens,
		})
	}
	return activeLines, nil
}

func parseGraftEntryTokens(format object.Format, pl parsedGraftLine) (GraftEntry, object.ID, error) {
	origID, pErr := object.ParseID(format, pl.tokens[0])
	if pErr != nil {
		return GraftEntry{}, object.ID{}, pErr
	}
	if vErr := object.ValidateLookupID(format, origID); vErr != nil {
		return GraftEntry{}, object.ID{}, vErr
	}
	parents := make([]object.ID, len(pl.tokens)-1)
	for i, tok := range pl.tokens[1:] {
		pid, err := object.ParseID(format, tok)
		if err != nil {
			return GraftEntry{}, origID, err
		}
		if vErr := object.ValidateLookupID(format, pid); vErr != nil {
			return GraftEntry{}, origID, vErr
		}
		parents[i] = pid
	}
	return GraftEntry{
		Line:    pl.lineNum,
		RawLine: pl.raw,
		Commit:  origID,
		Parents: parents,
	}, origID, nil
}

// ParseGrafts parses a grafts stream (`#` comments and blank/whitespace-only
// lines skipped; `<commit-oid> [<parent-oid>...]`) without touching any store
// or filesystem. On a malformed line N, ParseGrafts returns the entries parsed
// before line N together with a [*ConvertError] recording `Line`, `RawLine`,
// `Unattempted` remaining non-comment line numbers, and `Cause`.
func ParseGrafts(format object.Format, r io.Reader) ([]GraftEntry, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}
	if r == nil {
		return nil, &InvalidOptionsError{
			Operation: "ParseGrafts",
			Option:    "Reader",
			Reason:    "nil io.Reader",
		}
	}
	activeLines, err := scanGraftLines(r)
	if err != nil {
		return nil, err
	}
	entries := make([]GraftEntry, 0, len(activeLines))
	for idx, pl := range activeLines {
		ent, origID, pErr := parseGraftEntryTokens(format, pl)
		if pErr != nil {
			var rem []int
			for _, rest := range activeLines[idx+1:] {
				rem = append(rem, rest.lineNum)
			}
			return slices.Clone(entries), newConvertErr("", pl.lineNum, pl.raw, origID, nil, rem, false, pErr)
		}
		entries = append(entries, ent)
	}
	return entries, nil
}

// ConvertGrafts reads a grafts stream from r, skips blank/whitespace-only and
// `#`-prefixed lines, and applies each `<commit> [<parent>...]` line in source
// order via [Graft] (treating unchanged grafts as no-ops), preserving
// partial-progress [*ConvertError] reporting without touching any filesystem
// tree.
func ConvertGrafts(
	ctx context.Context,
	target Target,
	r io.Reader,
	opts GraftOptions,
) ([]GraftLineResult, error) {
	if ctx == nil {
		panic("replace: nil context.Context in ConvertGrafts is misuse")
	}
	if err := ValidateRefBase("ConvertGrafts", opts.RefBase); err != nil {
		return nil, err
	}
	if opts.LockWaitBound < 0 {
		return nil, &InvalidOptionsError{
			Operation: "ConvertGrafts",
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	format, _, _, _, err := target.requireMutateAll("ConvertGrafts")
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, &InvalidOptionsError{
			Operation: "ConvertGrafts",
			Option:    "Reader",
			Reason:    "nil io.Reader",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	activeLines, err := scanGraftLines(r)
	if err != nil {
		return nil, err
	}

	var completed []GraftLineResult
	for idx, pl := range activeLines {
		remLineNums := func() []int {
			var out []int
			for _, rem := range activeLines[idx+1:] {
				out = append(out, rem.lineNum)
			}
			return out
		}
		if err := ctx.Err(); err != nil {
			return slices.Clone(completed),
				newConvertErr("", pl.lineNum, pl.raw, object.ID{}, completed, remLineNums(), false, err)
		}
		ent, origID, pErr := parseGraftEntryTokens(format, pl)
		if pErr != nil {
			return slices.Clone(completed),
				newConvertErr("", pl.lineNum, pl.raw, origID, completed, remLineNums(), false, pErr)
		}

		gRes, gErr := graftInternal(ctx, target, ent.Commit, ent.Parents, opts, true)
		if gErr != nil {
			return slices.Clone(completed),
				newConvertErr("", pl.lineNum, pl.raw, ent.Commit, completed, remLineNums(), false, gErr)
		}
		completed = append(completed, GraftLineResult{
			Line:   pl.lineNum,
			Result: gRes,
		})
	}
	return completed, nil
}

// ConvertGraftFile reads `info/grafts` (or `opts.GraftsPath`) from commonTree,
// delegates line-by-line conversion to [ConvertGrafts], and removes the grafts
// file from commonTree only after every line succeeds.
func ConvertGraftFile(
	ctx context.Context,
	target Target,
	commonTree filetree.Tree,
	opts ConvertGraftFileOptions,
) (ConvertGraftFileResult, error) {
	if ctx == nil {
		panic("replace: nil context.Context in ConvertGraftFile is misuse")
	}
	if err := ValidateRefBase("ConvertGraftFile", opts.RefBase); err != nil {
		return ConvertGraftFileResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return ConvertGraftFileResult{}, &InvalidOptionsError{
			Operation: "ConvertGraftFile",
			Option:    "LockWaitBound",
			Reason:    "negative LockWaitBound",
		}
	}
	if _, _, _, _, err := target.requireMutateAll("ConvertGraftFile"); err != nil {
		return ConvertGraftFileResult{}, err
	}
	if commonTree == nil {
		return ConvertGraftFileResult{}, &object.CapabilityUnavailableError{
			Capability: "filetree.Tree",
			Subject:    "replace.ConvertGraftFile",
		}
	}
	graftsPath := opts.GraftsPath
	if graftsPath == "" {
		graftsPath = DefaultGraftsPath
	}
	if _, vErr := filetree.ValidatePath(graftsPath, false); vErr != nil {
		return ConvertGraftFileResult{}, &InvalidOptionsError{
			Operation: "ConvertGraftFile",
			Option:    "GraftsPath",
			Value:     graftsPath,
			Cause:     vErr,
		}
	}
	if err := ctx.Err(); err != nil {
		return ConvertGraftFileResult{}, err
	}

	rawBytes, err := commonTree.ReadFile(ctx, graftsPath)
	if err != nil {
		return ConvertGraftFileResult{}, err
	}

	completed, convErr := ConvertGrafts(ctx, target, bytes.NewReader(rawBytes), GraftOptions{
		Force:         opts.Force,
		RefBase:       opts.RefBase,
		Actor:         opts.Actor,
		Message:       opts.Message,
		LockWaitBound: opts.LockWaitBound,
	})
	if convErr != nil {
		var ce *ConvertError
		if errors.As(convErr, &ce) && ce != nil {
			ce.Path = graftsPath
			ce.InputFileRetained = true
		}
		return ConvertGraftFileResult{Lines: slices.Clone(completed)}, convErr
	}

	if err := commonTree.Remove(ctx, graftsPath); err != nil {
		ce := &ConvertError{
			Path:              graftsPath,
			Completed:         slices.Clone(completed),
			InputFileRetained: !errors.Is(err, filetree.ErrOutcomeUnknown),
			UnknownRemove:     errors.Is(err, filetree.ErrOutcomeUnknown),
			Cause:             err,
		}
		return ConvertGraftFileResult{Lines: slices.Clone(completed)}, ce
	}
	return ConvertGraftFileResult{
		Lines:       completed,
		FileRemoved: true,
	}, nil
}
