package reflog

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// Retention describes whether reflog history is recorded and whether it
// survives reference deletion.
type Retention uint8

const (
	// RetentionNone indicates that reflog history is not supported.
	RetentionNone Retention = 0
	// RetentionDeletedOnRefDelete indicates that reflog history is deleted when its reference is deleted.
	RetentionDeletedOnRefDelete Retention = 1
	// RetentionSurvivesSymbolicDelete indicates that reflog history survives deletion of a symbolic reference.
	RetentionSurvivesSymbolicDelete Retention = 2
	// RetentionSurvivesAllDeletes indicates that reflog history survives reference deletion unless explicitly deleted.
	RetentionSurvivesAllDeletes Retention = 3
)

// Properties states the observable reflog behavioral guarantees of a store.
type Properties struct {
	Retention      Retention
	MaxEntryBytes  int            // max len(Name)+len(Email)+len(Message), 0 if bounded by record bytes
	MaxRecordBytes int            // max uncompressed log record bytes (e.g. reftable 16,770,000), 0 if N/A
	TrackedSymref  reference.Name // optional default symbolic reference dual-logged on target updates
	RetargetSymref reference.Name // optional default symbolic reference retargeted on rename
}

// PropertyReporter is implemented by stores that state their reflog [Properties].
type PropertyReporter interface {
	ReflogProperties() Properties
}

// PropertiesOf extracts reflog [Properties] from s or any wrapped store.
func PropertiesOf(s any) (Properties, bool) {
	if pr, ok := reference.UnwrapAs[PropertyReporter](s); ok {
		return pr.ReflogProperties(), true
	}
	return Properties{}, false
}

type (
	// Reader reads the newest-first reflog entries for a reference.
	Reader interface {
		History(ctx context.Context, name reference.Name) ([]Entry, error)
	}
	// Checker reports whether a reflog exists for a reference.
	Checker interface {
		HasHistory(ctx context.Context, name reference.Name) (bool, error)
	}
	// Lister enumerates reference names that currently hold reflog history in unsigned-byte order.
	Lister interface {
		HistoryNames(ctx context.Context) ([]reference.Name, error)
	}
	// BatchUpdater applies a batch of reference updates paired with per-update reflog inputs.
	BatchUpdater interface {
		UpdateWithLog(ctx context.Context, batch Batch) (BatchResult, error)
	}
	// Appender appends a standalone reflog entry without mutating stored reference values.
	Appender interface {
		AppendHistory(ctx context.Context, req AppendRequest) error
	}
	// Deleter deletes an entire reflog or selected newest-first ordinals.
	Deleter interface {
		DeleteHistory(ctx context.Context, req DeleteRequest) (Result, error)
	}
	// Transferrer renames or copies a direct reference together with its reflog history.
	Transferrer interface {
		TransferHistory(ctx context.Context, req TransferRequest) (Result, error)
	}
	// Importer replaces a reference's reflog with an oldest-first slice of entries.
	Importer interface {
		ImportHistory(ctx context.Context, name reference.Name, oldestFirst []Entry) error
	}
	// HistoryReader composes the read-only reflog capabilities ([Reader], [Checker], and [Lister]).
	HistoryReader interface {
		Reader
		Checker
		Lister
	}
	// Store composes all read and write reflog capabilities.
	Store interface {
		HistoryReader
		BatchUpdater
		Appender
		Deleter
		Transferrer
		Importer
	}
)

// AppendRequest configures [Appender.AppendHistory].
type AppendRequest struct {
	Name        reference.Name
	OldID       object.ID
	NewID       object.ID
	Committer   object.Identity
	Message     string
	LockTimeout opt.Val[time.Duration]
}

// Expectation specifies an optional precondition on the complete newest-first
// reflog state before [Deleter.DeleteHistory] or [Transferrer.TransferHistory].
// Its zero value ([ExpectAny]) is unconstrained.
type Expectation struct {
	set     bool
	exists  bool
	entries []Entry
}

// ExpectAny returns an unconstrained history [Expectation] accepting any prior state.
func ExpectAny() Expectation { return Expectation{} }

// ExpectAbsent returns a history [Expectation] requiring the reflog to be absent.
func ExpectAbsent() Expectation { return Expectation{set: true} }

// ExpectEntries returns a history [Expectation] requiring an existing reflog
// whose newest-first entries match newestFirst.
func ExpectEntries(newestFirst []Entry) Expectation {
	return Expectation{
		set:     true,
		exists:  true,
		entries: slices.Clone(newestFirst),
	}
}

// ExpectState returns a history [Expectation] requiring reflog existence equal
// to exists and, when exists is true, newest-first entries matching newestFirst.
func ExpectState(exists bool, newestFirst []Entry) Expectation {
	if !exists {
		return ExpectAbsent()
	}
	return ExpectEntries(newestFirst)
}

// IsSet reports whether e enforces a history precondition (false for [ExpectAny]).
func (e Expectation) IsSet() bool { return e.set }

// Exists reports whether e requires the reflog to exist when [Expectation.IsSet] is true.
func (e Expectation) Exists() bool { return e.exists }

// Entries returns a copy of the expected newest-first entries when [Expectation.Exists] is true.
func (e Expectation) Entries() []Entry { return slices.Clone(e.entries) }

// EntryCount returns the number of expected entries without allocating.
func (e Expectation) EntryCount() int { return len(e.entries) }

// Matches reports whether (logExists, newestFirst) satisfies e (always true when !e.IsSet()).
func (e Expectation) Matches(logExists bool, newestFirst []Entry) bool {
	if !e.set {
		return true
	}
	return logExists == e.exists && slices.Equal(newestFirst, e.entries)
}

// Step records one completed or failed step of a history operation.
type Step struct {
	Kind    string
	Name    reference.Name
	Applied bool
}

// Result reports the detailed effects of [Deleter.DeleteHistory] or [Transferrer.TransferHistory].
type Result struct {
	Source           reference.Name
	Destination      reference.Name
	SelectedEntries  []Entry
	SelectedOrdinals []int
	RemovedEntries   []Entry
	Rewritten        []Entry // newest-first retained entries
	OldSourceRef     reference.Value
	HadSourceRef     bool
	NewSourceRef     reference.Value
	HasSourceRef     bool
	OldDestRef       reference.Value
	HadDestRef       bool
	NewDestRef       reference.Value
	HasDestRef       bool
	LogExists        bool
	CompletedSteps   []Step
}

// HistoryMode selects whether an operation records a reflog entry when
// updating a reference.
type HistoryMode uint8

const (
	// HistoryDisabled requests no operation-supplied reflog entry unless
	// selected by an attached store [HistoryPolicy] or [WithRecordHistory].
	HistoryDisabled HistoryMode = 0
	// HistoryIfExists appends a reflog entry only when a reflog already exists
	// for the target reference (or when selected by store [HistoryPolicy]).
	HistoryIfExists HistoryMode = 1
	// HistoryAlways creates or appends a reflog entry whenever the update
	// changes the reference state.
	HistoryAlways HistoryMode = 2
)

// Valid reports whether m is a defined [HistoryMode].
func (m HistoryMode) Valid() bool {
	switch m {
	case HistoryDisabled, HistoryIfExists, HistoryAlways:
		return true
	default:
		return false
	}
}

// String returns the canonical name of m.
func (m HistoryMode) String() string {
	switch m {
	case HistoryDisabled:
		return "disabled"
	case HistoryIfExists:
		return "if-exists"
	case HistoryAlways:
		return "always"
	default:
		return "unknown"
	}
}

// HistoryPolicy decides whether a state-changing update to name records a
// reflog entry when no explicit per-update [Input] is attached.
type HistoryPolicy interface {
	ShouldLog(ctx context.Context, name reference.Name, refExists bool) (bool, error)
}

// HistoryPolicyFunc adapts an ordinary function to [HistoryPolicy]. A nil
// HistoryPolicyFunc reports (false, nil).
type HistoryPolicyFunc func(ctx context.Context, name reference.Name, refExists bool) (bool, error)

// ShouldLog invokes f(ctx, name, refExists) when non-nil, returning (false, nil)
// when f is nil and ctx.Err() when ctx is cancelled.
func (f HistoryPolicyFunc) ShouldLog(ctx context.Context, name reference.Name, refExists bool) (bool, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in HistoryPolicyFunc.ShouldLog is misuse")
	}
	if f == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return f(ctx, name, refExists)
}

// HistoryPolicyReporter is implemented by stores or decorators that apply a
// default [HistoryPolicy] to state-changing updates.
type HistoryPolicyReporter interface {
	HistoryPolicy() HistoryPolicy
}

// HistoryPolicyOf extracts the active [HistoryPolicy] from s or any wrapped
// store, returning (nil, false) when none is configured.
func HistoryPolicyOf(s any) (HistoryPolicy, bool) {
	if r, ok := reference.UnwrapAs[HistoryPolicyReporter](s); ok {
		if p := r.HistoryPolicy(); p != nil {
			if fn, isFn := p.(HistoryPolicyFunc); isFn && fn == nil {
				return nil, false
			}
			return p, true
		}
	}
	return nil, false
}

type (
	logMetadataKey   struct{}
	recordHistoryKey struct{}
)

type logMetadataValue struct {
	committer object.Identity
	message   string
}

// WithLogMetadata attaches reflog committer identity (including timestamp) and
// message metadata to ctx for batches evaluated under [HistoryPolicy] or
// [WithRecordHistory].
func WithLogMetadata(ctx context.Context, committer object.Identity, message string) context.Context {
	if ctx == nil {
		panic("reflog: nil context.Context in WithLogMetadata is misuse")
	}
	return context.WithValue(ctx, logMetadataKey{}, logMetadataValue{
		committer: committer,
		message:   message,
	})
}

// LogMetadataFromContext extracts the committer identity and message attached
// by [WithLogMetadata], if any.
func LogMetadataFromContext(ctx context.Context) (object.Identity, string, bool) {
	if ctx == nil {
		panic("reflog: nil context.Context in LogMetadataFromContext is misuse")
	}
	v, ok := ctx.Value(logMetadataKey{}).(logMetadataValue)
	if !ok {
		return object.Identity{}, "", false
	}
	return v.committer, v.message, true
}

// WithRecordHistory returns a derived context requiring reflog history entries
// on all state-changing updates of a policy-managed batch regardless of default
// [HistoryPolicy].
func WithRecordHistory(ctx context.Context) context.Context {
	if ctx == nil {
		panic("reflog: nil context.Context in WithRecordHistory is misuse")
	}
	return context.WithValue(ctx, recordHistoryKey{}, true)
}

// RecordHistoryFromContext reports whether ctx requires reflog recording via
// [WithRecordHistory].
func RecordHistoryFromContext(ctx context.Context) bool {
	if ctx == nil {
		panic("reflog: nil context.Context in RecordHistoryFromContext is misuse")
	}
	v, _ := ctx.Value(recordHistoryKey{}).(bool)
	return v
}

// IncludeInHistoryNames reports whether name belongs to HistoryNames under v,
// checking wire framing ([reference.NewName]), [reference.IncludeInScan], and
// (when v is non-nil) [reference.ValidateOpHistory] admission. Policy rejections
// ([reference.ErrInvalidName]) return (false, nil); operational errors (such as
// context cancellation) are returned.
func IncludeInHistoryNames(ctx context.Context, name reference.Name, v reference.Validator) (bool, error) {
	if !reference.IncludeInScan(v, name.String()) {
		return false, nil
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, v); err != nil {
		if errors.Is(err, reference.ErrInvalidName) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
