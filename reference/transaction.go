package reference

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/greatliontech/git-go/object"
)

// TransactionPhase identifies the lifecycle stage of a [TransactionHook] invocation.
type TransactionPhase string

const (
	// PhasePreparing runs before locks or state mutations are prepared.
	PhasePreparing TransactionPhase = "preparing"
	// PhasePrepared runs while locks are held and updates are validated, before publication.
	PhasePrepared TransactionPhase = "prepared"
	// PhaseCommitted runs after a batch has been durably published.
	PhaseCommitted TransactionPhase = "committed"
	// PhaseAborted runs when a batch is aborted after [PhasePreparing] began.
	PhaseAborted TransactionPhase = "aborted"
)

// TransactionUpdate carries immutable per-update phase data for [TransactionHook]
// and [FormatHookLines].
type TransactionUpdate struct {
	Original      Update
	TargetName    Name
	CurrentValue  Value
	CurrentExists bool
	DeferredLock  bool
	Rejected      bool
}

// TransactionUnit describes a layout-internal transaction unit (such as files' packed-refs).
type TransactionUnit struct {
	Kind          string
	UpdateIndices []int
}

// TransactionEvent is delivered to a [TransactionHook] at preparing, prepared,
// committed, and aborted phases.
type TransactionEvent struct {
	Phase       TransactionPhase
	Updates     []TransactionUpdate
	HeldLocks   []string
	LayoutUnits []TransactionUnit
}

// TransactionHook observes or gates a batch at preparing, prepared, committed, or aborted.
type TransactionHook interface {
	OnTransaction(ctx context.Context, event TransactionEvent) error
}

// TransactionHookFunc adapts a function to [TransactionHook].
type TransactionHookFunc func(ctx context.Context, event TransactionEvent) error

// OnTransaction invokes f(ctx, event), or returns nil when f is nil.
func (f TransactionHookFunc) OnTransaction(ctx context.Context, event TransactionEvent) error {
	if ctx == nil {
		panic("reference: nil context.Context in OnTransaction is misuse")
	}
	if f == nil {
		return nil
	}
	return f(ctx, event)
}

// TransactionAuthorizer is optionally implemented by a [TransactionHook] whose
// execution permission must be verified before [PhasePreparing] runs. Any
// authorization error returned by AuthorizeTransaction aborts the batch
// directly without invoking [PhasePreparing] or [PhaseAborted] and without
// wrapping the error in [*HookRefusedError].
type TransactionAuthorizer interface {
	AuthorizeTransaction(ctx context.Context) error
}

type wrappedTransactionHook struct {
	fn func(context.Context, TransactionEvent) error
}

func (w wrappedTransactionHook) OnTransaction(ctx context.Context, event TransactionEvent) error {
	return w.fn(ctx, event)
}

type wrappedAuthTransactionHook struct {
	auth TransactionAuthorizer
	fn   func(context.Context, TransactionEvent) error
}

func (w wrappedAuthTransactionHook) AuthorizeTransaction(ctx context.Context) error {
	return w.auth.AuthorizeTransaction(ctx)
}

func (w wrappedAuthTransactionHook) OnTransaction(ctx context.Context, event TransactionEvent) error {
	return w.fn(ctx, event)
}

// WrapTransactionHook adapts fn into a [TransactionHook] while preserving
// [TransactionAuthorizer] when inner implements it. WrapTransactionHook panics
// if fn is nil.
func WrapTransactionHook(inner TransactionHook, fn func(context.Context, TransactionEvent) error) TransactionHook {
	if fn == nil {
		panic("reference: nil callback in WrapTransactionHook is misuse")
	}
	if !isNilTransactionHook(inner) {
		if auth, ok := inner.(TransactionAuthorizer); ok {
			return wrappedAuthTransactionHook{auth: auth, fn: fn}
		}
	}
	return wrappedTransactionHook{fn: fn}
}

func isNilTransactionHook(h TransactionHook) bool {
	if h == nil {
		return true
	}
	fn, ok := h.(TransactionHookFunc)
	return ok && fn == nil
}

type chainedTransactionHook struct {
	id    *byte
	hooks []TransactionHook
}

func (c chainedTransactionHook) AuthorizeTransaction(ctx context.Context) error {
	for _, h := range c.hooks {
		if auth, ok := h.(TransactionAuthorizer); ok {
			if err := auth.AuthorizeTransaction(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c chainedTransactionHook) OnTransaction(ctx context.Context, event TransactionEvent) error {
	cloneEvent := func() TransactionEvent {
		return TransactionEvent{
			Phase:       event.Phase,
			Updates:     CloneTransactionUpdates(event.Updates),
			HeldLocks:   slices.Clone(event.HeldLocks),
			LayoutUnits: cloneTransactionUnits(event.LayoutUnits),
		}
	}
	switch event.Phase {
	case PhasePreparing:
		sess := txChainFromContext(ctx)
		if sess != nil {
			sess.setStarted(c.id, 0)
		}
		for i, h := range c.hooks {
			if sess != nil {
				sess.setStarted(c.id, i+1)
			}
			if err := h.OnTransaction(ctx, cloneEvent()); err != nil {
				return err
			}
		}
		return nil
	case PhaseCommitted:
		var errs []error
		for _, h := range c.hooks {
			if err := h.OnTransaction(ctx, cloneEvent()); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	case PhaseAborted:
		hooks := c.hooks
		if sess := txChainFromContext(ctx); sess != nil {
			if n, tracked := sess.startedCount(c.id); tracked {
				hooks = c.hooks[:n]
			}
		}
		var errs []error
		for _, h := range hooks {
			if err := h.OnTransaction(ctx, cloneEvent()); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	default:
		for _, h := range c.hooks {
			if err := h.OnTransaction(ctx, cloneEvent()); err != nil {
				return err
			}
		}
		return nil
	}
}

// ChainTransactionHooks composes non-nil hooks in order, returning nil when no
// non-nil hooks are supplied and returning the sole hook directly when only one
// non-nil hook is supplied. Authorization checks run in order before any
// [PhasePreparing] notification; [PhasePreparing] and [PhasePrepared] stop at
// the first error; [PhaseCommitted] notifies all hooks and [PhaseAborted]
// notifies all hooks that received [PhasePreparing], joining any returned errors.
func ChainTransactionHooks(hooks ...TransactionHook) TransactionHook {
	active := make([]TransactionHook, 0, len(hooks))
	for _, h := range hooks {
		if isNilTransactionHook(h) {
			continue
		}
		if ch, ok := h.(chainedTransactionHook); ok {
			active = append(active, ch.hooks...)
			continue
		}
		active = append(active, h)
	}
	switch len(active) {
	case 0:
		return nil
	case 1:
		return active[0]
	default:
		return chainedTransactionHook{
			id:    new(byte),
			hooks: active,
		}
	}
}

// CloneTransactionUpdates returns a deep copy of updates so a [TransactionHook]
// cannot mutate subsequent phase events or returned BatchResult data.
func CloneTransactionUpdates(updates []TransactionUpdate) []TransactionUpdate {
	if updates == nil {
		return nil
	}
	out := make([]TransactionUpdate, len(updates))
	for i, tu := range updates {
		tu.Original = CloneUpdate(tu.Original)
		out[i] = tu
	}
	return out
}

// FormatHookLines formats transaction updates into Git's reference-transaction
// stdin wire format ("<old> <new> <name>\n").
func FormatHookLines(format object.Format, phase TransactionPhase, updates []TransactionUpdate) []byte {
	nullHex := NullID(format).String()
	var buf bytes.Buffer
	for _, u := range updates {
		if u.Rejected && phase != PhasePreparing {
			continue
		}
		var oldStr string
		switch u.Original.Old.Kind() {
		case ExpectDirect:
			oldStr = u.Original.Old.ID().String()
		case ExpectSymbolic:
			oldStr = "ref:" + u.Original.Old.Target().String()
		default:
			oldStr = nullHex
		}

		var newStr string
		switch u.Original.New.Kind() {
		case UpdateSet:
			v := u.Original.New.Value()
			if v.IsDirect() {
				newStr = v.TargetID().String()
			} else if v.IsSymbolic() {
				newStr = "ref:" + v.Target().String()
			} else {
				newStr = nullHex
			}
		default:
			newStr = nullHex
		}

		nameStr := u.Original.Name.String()
		if phase != PhasePreparing && !u.TargetName.IsZero() {
			nameStr = u.TargetName.String()
		}

		buf.WriteString(oldStr)
		buf.WriteByte(' ')
		buf.WriteString(newStr)
		buf.WriteByte(' ')
		buf.WriteString(nameStr)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

type (
	txSessionKey struct{}
	txChainKey   struct{}
)

func txSessionFromContext(ctx context.Context) *TransactionSession {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(txSessionKey{}).(*TransactionSession)
	return s
}

func txChainFromContext(ctx context.Context) *TransactionSession {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(txChainKey{}).(*TransactionSession)
	return s
}

// TransactionSession coordinates [TransactionHook] lifecycle notifications
// across the preparing, prepared, committed, and aborted phases of a [Batch],
// guaranteeing at most one [PhaseAborted] delivery and respecting
// [Batch.SuppressCommitNote].
type TransactionSession struct {
	batch           Batch
	activeBatch     Batch
	prepTx          []TransactionUpdate
	preparedUnits   []TransactionUnit
	preparingRan    bool
	preparingCalled bool
	started         map[*byte]int
	aborted         bool
}

func (s *TransactionSession) withContext(ctx context.Context) context.Context {
	if txSessionFromContext(ctx) == s {
		return ctx
	}
	return context.WithValue(ctx, txSessionKey{}, s)
}

func (s *TransactionSession) callbackContext(ctx context.Context) context.Context {
	out := WithoutTransactionSession(ctx)
	if txChainFromContext(out) == s {
		return out
	}
	return context.WithValue(out, txChainKey{}, s)
}

// WithoutTransactionSession returns a context cleared of any attached
// [TransactionSession] so internal sub-batches run independently of an outer
// batch's hook lifecycle.
func WithoutTransactionSession(ctx context.Context) context.Context {
	if ctx == nil {
		panic("reference: nil context.Context in WithoutTransactionSession is misuse")
	}
	if txSessionFromContext(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, txSessionKey{}, (*TransactionSession)(nil))
}

func (s *TransactionSession) setStarted(chainID *byte, count int) {
	if s == nil || chainID == nil {
		return
	}
	if s.started == nil {
		s.started = make(map[*byte]int, 2)
	}
	s.started[chainID] = count
}

func (s *TransactionSession) startedCount(chainID *byte) (int, bool) {
	if s == nil || chainID == nil || s.started == nil {
		return 0, false
	}
	n, ok := s.started[chainID]
	return n, ok
}

// NewTransactionSession constructs a [TransactionSession] for batch with a deep
// copy of batch.Updates as its initial preparing-phase transaction items.
func NewTransactionSession(batch Batch) *TransactionSession {
	prepTx := make([]TransactionUpdate, len(batch.Updates))
	for i, u := range batch.Updates {
		prepTx[i] = TransactionUpdate{Original: CloneUpdate(u)}
	}
	return &TransactionSession{
		batch:       batch,
		activeBatch: batch,
		prepTx:      prepTx,
	}
}

// EnsureTransactionSession returns any [TransactionSession] already attached to
// ctx when batch.Callback is non-nil (rebinding its active batch for subsequent
// phases), or constructs a new [TransactionSession] and attaches it to the
// returned context when batch.Callback is non-nil.
func EnsureTransactionSession(ctx context.Context, batch Batch) (*TransactionSession, context.Context) {
	if ctx == nil {
		panic("reference: nil context.Context in EnsureTransactionSession is misuse")
	}
	if isNilTransactionHook(batch.Callback) {
		return NewTransactionSession(batch), WithoutTransactionSession(ctx)
	}
	if s := txSessionFromContext(ctx); s != nil {
		s.activeBatch = batch
		return s, ctx
	}
	s := NewTransactionSession(batch)
	return s, s.withContext(ctx)
}

// Preparing verifies [TransactionAuthorizer.AuthorizeTransaction] (when
// implemented by batch.Callback), delivers [PhasePreparing], and checks context
// cancellation afterward when cancelSubject is non-empty. Preparing is
// idempotent once run on s. Authorization failure returns directly without
// delivering [PhaseAborted] or wrapping in [*HookRefusedError]. On callback
// refusal or post-callback cancellation, it delivers [PhaseAborted] with the
// initial updates and returns the resulting [BatchResult] and error.
func (s *TransactionSession) Preparing(ctx context.Context, cancelSubject string) (BatchResult, error) {
	if s.preparingRan {
		return BatchResult{}, nil
	}
	if isNilTransactionHook(s.batch.Callback) {
		return BatchResult{}, nil
	}
	s.preparingRan = true
	s.preparingCalled = false
	cbCtx := s.callbackContext(ctx)
	if auth, ok := s.batch.Callback.(TransactionAuthorizer); ok {
		if err := auth.AuthorizeTransaction(cbCtx); err != nil {
			return BatchResult{}, err
		}
	}
	s.preparingCalled = true
	if err := s.batch.Callback.OnTransaction(cbCtx, TransactionEvent{
		Phase:   PhasePreparing,
		Updates: CloneTransactionUpdates(s.prepTx),
	}); err != nil {
		noteErr := s.AbortInitial(cbCtx)
		return BatchResult{NotificationErr: noteErr}, &HookRefusedError{
			Phase:           PhasePreparing,
			Reason:          err.Error(),
			Cause:           err,
			NotificationErr: noteErr,
		}
	}
	if cancelSubject != "" {
		if err := checkContext(ctx); err != nil {
			noteErr := s.AbortInitial(cbCtx)
			return BatchResult{NotificationErr: noteErr}, err
		}
	}
	return BatchResult{}, nil
}

// Prepared delivers [PhasePrepared] when batch.Callback is non-nil and checks
// context cancellation afterward when cancelSubject is non-empty. On callback
// refusal or post-callback cancellation, it invokes release (when non-nil)
// before delivering [PhaseAborted] with tx.
func (s *TransactionSession) Prepared(
	ctx context.Context,
	tx []TransactionUpdate,
	heldLocks []string,
	units []TransactionUnit,
	cancelSubject string,
	release func(),
) (BatchResult, error) {
	cb := s.activeBatch.Callback
	if isNilTransactionHook(cb) {
		return BatchResult{}, nil
	}
	if !s.preparingRan {
		s.preparingRan = true
		s.preparingCalled = true
	}
	cbCtx := s.callbackContext(ctx)
	if err := cb.OnTransaction(cbCtx, TransactionEvent{
		Phase:       PhasePrepared,
		Updates:     CloneTransactionUpdates(tx),
		HeldLocks:   slices.Clone(heldLocks),
		LayoutUnits: cloneTransactionUnits(units),
	}); err != nil {
		if release != nil {
			release()
		}
		noteErr := s.Abort(cbCtx, tx)
		return BatchResult{NotificationErr: noteErr}, &HookRefusedError{
			Phase:           PhasePrepared,
			Reason:          err.Error(),
			Cause:           err,
			NotificationErr: noteErr,
		}
	}
	s.preparedUnits = cloneTransactionUnits(units)
	if cancelSubject != "" {
		if err := checkContext(ctx); err != nil {
			if release != nil {
				release()
			}
			noteErr := s.Abort(cbCtx, tx)
			return BatchResult{NotificationErr: noteErr}, err
		}
	}
	return BatchResult{}, nil
}

// AbortInitial delivers [PhaseAborted] with the session's initial updates at
// most once across the session lifetime.
func (s *TransactionSession) AbortInitial(ctx context.Context) error {
	return s.abortWithCallback(ctx, s.batch.Callback, s.prepTx)
}

// Abort delivers [PhaseAborted] with tx at most once across the session lifetime.
func (s *TransactionSession) Abort(ctx context.Context, tx []TransactionUpdate) error {
	return s.abortWithCallback(ctx, s.activeBatch.Callback, tx)
}

func (s *TransactionSession) abortWithCallback(ctx context.Context, cb TransactionHook, tx []TransactionUpdate) error {
	if isNilTransactionHook(cb) || s.aborted {
		return nil
	}
	if s.preparingRan && !s.preparingCalled {
		return nil
	}
	s.aborted = true
	cbCtx := s.callbackContext(ctx)
	return cb.OnTransaction(cbCtx, TransactionEvent{
		Phase:       PhaseAborted,
		Updates:     CloneTransactionUpdates(tx),
		LayoutUnits: cloneTransactionUnits(s.preparedUnits),
	})
}

// Commit delivers [PhaseCommitted] with tx unless batch.Callback is nil or
// batch.SuppressCommitNote is true.
func (s *TransactionSession) Commit(ctx context.Context, tx []TransactionUpdate) error {
	cb := s.activeBatch.Callback
	if isNilTransactionHook(cb) || s.activeBatch.SuppressCommitNote {
		return nil
	}
	cbCtx := s.callbackContext(ctx)
	return cb.OnTransaction(cbCtx, TransactionEvent{
		Phase:       PhaseCommitted,
		Updates:     CloneTransactionUpdates(tx),
		LayoutUnits: cloneTransactionUnits(s.preparedUnits),
	})
}

func cloneTransactionUnits(units []TransactionUnit) []TransactionUnit {
	if units == nil {
		return nil
	}
	out := make([]TransactionUnit, len(units))
	for i, u := range units {
		out[i] = TransactionUnit{
			Kind:          u.Kind,
			UpdateIndices: slices.Clone(u.UpdateIndices),
		}
	}
	return out
}
