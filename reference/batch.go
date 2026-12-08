package reference

import (
	"context"
	"errors"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
)

// ExpectationKind classifies an [Update]'s Old precondition.
type ExpectationKind uint8

const (
	// ExpectAnything accepts any prior reference state, including absence.
	ExpectAnything ExpectationKind = 0
	// ExpectAbsent requires the reference to be absent.
	ExpectAbsent ExpectationKind = 1
	// ExpectDirect requires the reference to hold a specific direct [object.ID].
	ExpectDirect ExpectationKind = 2
	// ExpectSymbolic requires the reference to hold a specific symbolic target [Name].
	ExpectSymbolic ExpectationKind = 3
)

// Expectation specifies the precondition on a reference's prior stored Value.
// Its zero value is [ExpectAnything] (unconstrained).
type Expectation struct {
	kind   ExpectationKind
	id     object.ID
	target Name
}

// ExpectAny constructs an unconstrained precondition accepting any prior state.
func ExpectAny() Expectation { return Expectation{kind: ExpectAnything} }

// ExpectNoRef constructs a precondition requiring the reference to be absent.
func ExpectNoRef() Expectation { return Expectation{kind: ExpectAbsent} }

// ExpectID constructs a direct-value precondition without upfront validation or
// panic so [Updater.Update] reports invalid operands in batch validation order.
func ExpectID(id object.ID) Expectation { return Expectation{kind: ExpectDirect, id: id} }

// ExpectValue constructs a precondition matching v's direct object ID or
// symbolic target without upfront validation or panic so [Updater.Update]
// reports invalid operands in batch validation order.
func ExpectValue(v Value) Expectation {
	if v.IsSymbolic() {
		return ExpectTarget(v.Target())
	}
	return ExpectID(v.TargetID())
}

// ExpectTarget constructs a symbolic-target precondition without upfront
// validation or panic so [Updater.Update] reports invalid operands in batch
// validation order.
func ExpectTarget(t Name) Expectation { return Expectation{kind: ExpectSymbolic, target: t} }

// Kind returns the classification of e.
func (e Expectation) Kind() ExpectationKind { return e.kind }

// ID returns the expected object ID when e has kind [ExpectDirect], or the zero ID otherwise.
func (e Expectation) ID() object.ID { return e.id }

// Target returns the expected symbolic target when e has kind [ExpectSymbolic], or the zero Name otherwise.
func (e Expectation) Target() Name { return e.target }

// String formats e for diagnostic display.
func (e Expectation) String() string {
	switch e.kind {
	case ExpectAnything:
		return "<any>"
	case ExpectAbsent:
		return "<absent>"
	case ExpectDirect:
		return e.id.String()
	case ExpectSymbolic:
		return "ref: " + e.target.String()
	default:
		return "<invalid>"
	}
}

// UpdateKind classifies an [Update]'s proposed New state.
type UpdateKind uint8

const (
	// UpdateUnset is the invalid zero-value [UpdateKind].
	UpdateUnset UpdateKind = 0
	// UpdateSet assigns a direct or symbolic [Value] to the reference.
	UpdateSet UpdateKind = 1
	// UpdateDelete removes the reference.
	UpdateDelete UpdateKind = 2
	// UpdateUnchanged verifies preconditions while leaving the reference unchanged.
	UpdateUnchanged UpdateKind = 3
)

// NewState specifies the post-state of an [Update]: setting a [Value], deleting
// the reference, or leaving it unchanged (verify-only). Its zero value is
// invalid ([UpdateUnset]) so omitted New states cannot accidentally delete.
type NewState struct {
	kind  UpdateKind
	value Value
}

// SetValue constructs a [NewState] setting the reference to v.
func SetValue(v Value) NewState { return NewState{kind: UpdateSet, value: v} }

// SetDirect constructs a direct [NewState] without upfront validation or panic
// so [Updater.Update] reports invalid operands in batch validation order.
func SetDirect(id object.ID) NewState {
	return NewState{kind: UpdateSet, value: Value{kind: ValueDirect, id: id}}
}

// SetSymbolic constructs a symbolic [NewState] without upfront validation or
// panic so [Updater.Update] reports invalid operands in batch validation order.
func SetSymbolic(t Name) NewState {
	return NewState{kind: UpdateSet, value: Value{kind: ValueSymbolic, target: t}}
}

// Delete constructs a [NewState] deleting the reference.
func Delete() NewState { return NewState{kind: UpdateDelete} }

// Unchanged constructs a verify-only [NewState] leaving the reference unchanged.
func Unchanged() NewState { return NewState{kind: UpdateUnchanged} }

// Kind returns the classification of s.
func (s NewState) Kind() UpdateKind { return s.kind }

// Value returns the proposed [Value] when s has kind [UpdateSet], or the zero Value otherwise.
func (s NewState) Value() Value { return s.value }

// Update is one item of a batch passed to [Updater.Update].
type Update struct {
	Name    Name
	Old     Expectation
	New     NewState
	NoDeref bool
}

// CloneUpdate returns a value copy of u.
func CloneUpdate(u Update) Update {
	return u
}

// CloneUpdatePtr returns a heap-allocated copy of u for error metadata.
func CloneUpdatePtr(u Update) *Update {
	cp := u
	return &cp
}

// Batch configures a call to [Updater.Update].
type Batch struct {
	Updates            []Update
	Partial            bool
	MaxSymrefDepth     int
	LockTimeout        opt.Val[time.Duration] // optional per-call writer lock wait bound; opt.Of(0) forces immediate non-blocking attempt
	Callback           TransactionHook
	SuppressCommitNote bool // suppresses PhaseCommitted notification (e.g. initial repo creation batch)
	SkipObjectCheck    bool // skips target-object type/existence checks (e.g. store-to-store Migrate)
}

// UpdateOutcome records the per-update result of a [Batch] (especially partial batches).
type UpdateOutcome struct {
	Index    int
	Update   Update
	Target   Name
	Applied  bool
	Rejected bool
	Kind     ErrorKind
	Found    Value
	HasFound bool
	Err      error
}

// WriteEffect describes one reference or metadata mutation of a [Batch].
type WriteEffect struct {
	Original             Name
	Target               Name
	Value                Value
	Deleted              bool
	Unchanged            bool
	NonReferenceMetadata bool
}

// BatchResult reports the outcome of [Updater.Update].
type BatchResult struct {
	Profile         string
	Outcomes        []UpdateOutcome
	Effects         []WriteEffect
	NotificationErr error
}

// Apply is a convenience helper executing a non-partial batch of updates.
func Apply(ctx context.Context, u Updater, updates ...Update) error {
	_, err := u.Update(ctx, Batch{Updates: updates})
	return err
}

// SnapshotEntry describes one stored entry in a reference snapshot.
// ExcludedFromEach marks a stored non-broken native operand outside reference
// membership that [Scanner.Each] omits, preserving its namespace presence
// without treating it as a broken reference eligible for unconstrained deletion.
type SnapshotEntry struct {
	Value            Value
	Broken           bool
	ExcludedFromEach bool
	BrokenDetail     string
	RawBytes         []byte
}

// ValidateExpectationSyntax checks a standalone Expectation's symbolic target
// name before cancellation.
func ValidateExpectationSyntax(ctx context.Context, srcName Name, exp Expectation, v Validator) error {
	if exp.Kind() != ExpectSymbolic {
		return nil
	}
	target := exp.Target()
	if _, err := NewName(target.String()); err != nil {
		return &InvalidNameError{Name: target.String(), Reason: "invalid symbolic expectation target"}
	}
	if v != nil {
		if err := v.Validate(ctx, ValidationRequest{
			Op:           ValidateOpStoredTarget,
			OriginalName: srcName,
			StoredTarget: target.String(),
		}); err != nil {
			var inv *InvalidNameError
			if errors.As(err, &inv) {
				return &InvalidNameError{Name: target.String(), Reason: inv.Reason}
			}
			return err
		}
	}
	return nil
}

// ValidateExpectationDirectID checks that an ExpectDirect expectation holds a
// non-null object ID matching format.
func ValidateExpectationDirectID(format object.Format, name Name, exp Expectation) error {
	if exp.Kind() != ExpectDirect {
		return nil
	}
	id := exp.ID()
	if !id.IsSet() || id.IsNull() || id.Format() != format {
		return &InvalidNewValueError{Name: name, Reason: "invalid expected object ID"}
	}
	return nil
}

// CheckExpectation compares exp against cur/exists for name, attaching optional
// batch Update and Index metadata when u is non-nil.
func CheckExpectation(
	name Name,
	exp Expectation,
	cur SnapshotEntry,
	exists bool,
	format object.Format,
	u *Update,
	idx int,
) error {
	var uCopy *Update
	if u != nil {
		uCopy = CloneUpdatePtr(*u)
	}
	switch exp.Kind() {
	case ExpectAnything:
		return nil
	case ExpectAbsent:
		if exists {
			var found Value
			if !cur.Broken {
				found = cur.Value
			}
			return &AlreadyExistsError{Name: name, Found: found, Update: uCopy, Index: idx}
		}
		return nil
	case ExpectDirect:
		if !exp.ID().IsSet() || exp.ID().IsNull() || exp.ID().Format() != format {
			return &InvalidNewValueError{Name: name, Reason: "invalid expected object ID", Update: uCopy, Index: idx}
		}
		if !exists {
			return &NotExistError{Name: name, Update: uCopy, Index: idx}
		}
		if cur.Broken {
			return &CorruptError{Location: name.String(), Detail: cur.BrokenDetail}
		}
		if !cur.Value.IsDirect() || cur.Value.TargetID() != exp.ID() {
			return &WrongOldValueError{Name: name, Expected: exp, Found: cur.Value, Update: uCopy, Index: idx}
		}
		return nil
	case ExpectSymbolic:
		if !exists {
			return &NotExistError{Name: name, Update: uCopy, Index: idx}
		}
		if cur.Broken {
			return &CorruptError{Location: name.String(), Detail: cur.BrokenDetail}
		}
		if cur.Value.IsDirect() {
			return &ExpectedSymbolicError{Name: name, Expected: exp.Target(), Found: cur.Value, Update: uCopy, Index: idx}
		}
		if cur.Value.Target() != exp.Target() {
			return &WrongOldValueError{Name: name, Expected: exp, Found: cur.Value, Update: uCopy, Index: idx}
		}
		return nil
	default:
		return nil
	}
}

// ValidateStoredSymbolicTarget checks that a stored symbolic target string
// satisfies wire-framing invariants and any active validator's stored-target
// domain, returning [*CorruptError] on domain/wire violations and propagating
// operational validator errors unchanged.
func ValidateStoredSymbolicTarget(ctx context.Context, src Name, target string, v Validator) error {
	if _, err := NewName(target); err != nil {
		return &CorruptError{Location: src.String(), Detail: err.Error()}
	}
	if v != nil {
		if err := v.Validate(ctx, ValidationRequest{
			Op:           ValidateOpStoredTarget,
			OriginalName: src,
			StoredTarget: target,
		}); err != nil {
			if errors.Is(err, ErrInvalidName) {
				return &CorruptError{Location: src.String(), Detail: err.Error()}
			}
			return err
		}
	}
	return nil
}

// EffectiveSnapshotEntry projects e through the active validator's stored
// symbolic-target domain: if e is already broken its Value is cleared, if e
// holds a symbolic target rejected with [ErrInvalidName] or [*CorruptError] it
// is projected as a broken entry with zero Value, and any non-corrupt
// operational error from v is propagated unchanged.
func EffectiveSnapshotEntry(ctx context.Context, rawName string, e SnapshotEntry, v Validator) (SnapshotEntry, error) {
	if e.Broken {
		e.Value = Value{}
		return e, nil
	}
	if e.Value.IsSymbolic() {
		if err := ValidateStoredSymbolicTarget(ctx, RawName(rawName), e.Value.Target().String(), v); err != nil {
			if !errors.Is(err, ErrCorrupt) {
				return SnapshotEntry{}, err
			}
			return SnapshotEntry{
				Broken:           true,
				ExcludedFromEach: e.ExcludedFromEach,
				BrokenDetail:     err.Error(),
				RawBytes:         []byte(e.Value.Target().String()),
			}, nil
		}
	}
	return e, nil
}

// CheckEffectiveStoredRefDomain checks whether a stored reference (name, val)
// belongs to v's lookup name and stored symbolic-target domains, coercing
// policy rejections ([ErrInvalidName]) to [*CorruptError] while propagating
// operational validator errors unchanged.
func CheckEffectiveStoredRefDomain(ctx context.Context, v Validator, name Name, val Value) error {
	if vErr := ValidateName(ctx, ValidateOpLookup, name, v); vErr != nil {
		if errors.Is(vErr, ErrInvalidName) {
			return &CorruptError{Location: name.String(), Detail: vErr.Error()}
		}
		return vErr
	}
	if !val.IsSymbolic() {
		return nil
	}
	return ValidateStoredSymbolicTarget(ctx, name, val.Target().String(), v)
}

// InspectEffectiveStoreRef reads name from rawReader and projects any stored
// entry through v's lookup name and stored symbolic-target domains, returning
// (entry, exists, err) where corrupt or domain-rejected stored entries are
// represented with Broken=true and zero Value.
func InspectEffectiveStoreRef(ctx context.Context, rawReader Reader, v Validator, name Name) (SnapshotEntry, bool, error) {
	val, err := rawReader.Lookup(ctx, name)
	if err != nil {
		if errors.Is(err, ErrNotExist) {
			return SnapshotEntry{}, false, nil
		}
		if errors.Is(err, ErrCorrupt) {
			if vErr := ValidateName(ctx, ValidateOpLookup, name, v); vErr != nil && !errors.Is(vErr, ErrInvalidName) {
				return SnapshotEntry{}, false, vErr
			}
			return SnapshotEntry{Broken: true, BrokenDetail: err.Error()}, true, nil
		}
		return SnapshotEntry{}, false, err
	}
	if vErr := ValidateName(ctx, ValidateOpLookup, name, v); vErr != nil {
		if !errors.Is(vErr, ErrInvalidName) {
			return SnapshotEntry{}, false, vErr
		}
		return SnapshotEntry{Broken: true, BrokenDetail: vErr.Error()}, true, nil
	}
	eff, effErr := EffectiveSnapshotEntry(ctx, name.String(), SnapshotEntry{Value: val}, v)
	if effErr != nil {
		return SnapshotEntry{}, false, effErr
	}
	return eff, true, nil
}
