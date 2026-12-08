package credential

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
)

// Request describes a destination-scoped credential lookup.
type Request struct {
	Destination      Destination
	Username         string
	WWWAuth          []string
	State            []string
	GSSAPIDelegation string
	UseHTTPPath      bool
	Now              time.Time
}

// Validate checks `r` for missing destination or forbidden control bytes.
func (r Request) Validate() error {
	if r.Destination.IsZero() {
		return &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "destination",
			Reason: "request destination is required",
		}
	}
	if hasForbiddenControl(r.Username) {
		return &InvalidCredentialError{
			Destination: r.Destination,
			Phase:       PhaseValidate,
			Field:       "username",
			Reason:      "request username contains NUL, CR, or LF",
		}
	}
	if hasForbiddenControl(r.GSSAPIDelegation) {
		return &InvalidCredentialError{
			Destination: r.Destination,
			Phase:       PhaseValidate,
			Field:       "GSSAPIDelegation",
			Reason:      "request GSSAPIDelegation contains NUL, CR, or LF",
		}
	}
	for _, ch := range r.WWWAuth {
		if hasForbiddenControl(ch) {
			return &InvalidCredentialError{
				Destination: r.Destination,
				Phase:       PhaseValidate,
				Field:       "wwwauth[]",
				Reason:      "WWW-Authenticate header contains NUL, CR, or LF",
			}
		}
	}
	for _, st := range r.State {
		if hasForbiddenControl(st) {
			return &InvalidCredentialError{
				Destination: r.Destination,
				Phase:       PhaseValidate,
				Field:       "state[]",
				Reason:      "request state[] header contains NUL, CR, or LF",
			}
		}
	}
	return nil
}

// String redacts secret `State` headers in diagnostic output.
func (r Request) String() string {
	return fmt.Sprintf("Request{dest=%s, user=%q, wwwauth=%d, state=%d}", r.Destination.DisplayString(), r.Username, len(r.WWWAuth), len(r.State))
}

// GoString redacts secret `State` headers in `%#v` output.
func (r Request) GoString() string { return r.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` redact secrets.
func (r Request) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, r.String()) }

// OutcomeKind distinguishes authentication approval from rejection.
type OutcomeKind uint8

const (
	// OutcomeApproved indicates that the peer accepted the credential.
	OutcomeApproved OutcomeKind = 1
	// OutcomeRejected indicates that the peer rejected the credential.
	OutcomeRejected OutcomeKind = 2
)

// Valid reports whether k is [OutcomeApproved] or [OutcomeRejected].
func (k OutcomeKind) Valid() bool {
	return k == OutcomeApproved || k == OutcomeRejected
}

// String returns `"approved"` or `"rejected"`.
func (k OutcomeKind) String() string {
	switch k {
	case OutcomeApproved:
		return "approved"
	case OutcomeRejected:
		return "rejected"
	default:
		return fmt.Sprintf("OutcomeKind(%d)", k)
	}
}

// Outcome carries the private approval/rejection verdict back to the answering
// [Source].
type Outcome struct {
	Kind        OutcomeKind
	Destination Destination
	Credential  Credential
	UseHTTPPath bool
	Now         time.Time
}

// Validate checks `o` for a valid [OutcomeKind], a non-zero effective
// [Destination], and origin/path compatibility when both `o.Destination` and
// `o.Credential` are set.
func (o Outcome) Validate() error {
	if !o.Kind.Valid() {
		return &InvalidCredentialError{
			Destination: o.Destination,
			Phase:       PhaseValidate,
			Field:       "Kind",
			Reason:      "outcome Kind must be OutcomeApproved or OutcomeRejected",
		}
	}
	dest := o.Destination
	if dest.IsZero() {
		dest = o.Credential.Destination()
	}
	if dest.IsZero() {
		return &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "Destination",
			Reason: "outcome requires a non-zero Destination",
		}
	}
	if !o.Destination.IsZero() && !o.Credential.IsZero() {
		if !o.Credential.Destination().SameOrigin(o.Destination) ||
			!PathCovers(o.Credential.Destination().Path(), o.Destination.Path()) {
			return &InvalidCredentialError{
				Destination: o.Destination,
				Phase:       PhaseValidate,
				Field:       "Destination",
				Reason:      "outcome credential origin or path does not cover outcome destination",
			}
		}
	}
	return nil
}

// String redacts secret fields if Outcome is ever formatted diagnostically.
func (o Outcome) String() string {
	return fmt.Sprintf("Outcome{kind=%s, dest=%s, cred=%s}", o.Kind, o.Destination.DisplayString(), o.Credential.RedactedSummary())
}

// GoString redacts secret fields if Outcome is formatted with `%#v`.
func (o Outcome) GoString() string { return o.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` redact secrets.
func (o Outcome) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, o.String()) }

// NoticeKind classifies non-fatal credential events (such as skipped ephemeral
// cache entries).
type NoticeKind string

const (
	// NoticeCacheSkippedEphemeral indicates that an ephemeral credential was not cached.
	NoticeCacheSkippedEphemeral NoticeKind = "cache-skipped-ephemeral"
	// NoticeCacheSkippedIncomplete indicates that a credential without complete basic or authorization material was not cached.
	NoticeCacheSkippedIncomplete NoticeKind = "cache-skipped-incomplete"
)

// Notice reports a secret-free diagnostic notice to an optional [NoticeSink].
type Notice struct {
	Kind        NoticeKind
	Destination Destination
	Source      string
	Message     string
}

// NoticeSink receives secret-free credential notices.
type NoticeSink interface {
	NotifyCredential(n Notice)
}

// NoticeSinkFunc adapts an ordinary function to [NoticeSink].
type NoticeSinkFunc func(n Notice)

// NotifyCredential invokes f(n) when f is non-nil.
func (f NoticeSinkFunc) NotifyCredential(n Notice) {
	if f == nil {
		return
	}
	f(n)
}

// Source supplies credentials for a [Request] (`found == false, err == nil`
// means explicit decline) and receives private [Outcome] reports.
type Source interface {
	Name() string
	Get(ctx context.Context, req Request) (cred Credential, found bool, err error)
	ReportOutcome(ctx context.Context, outcome Outcome) error
}

// GetterFunc adapts a stateless lookup function into a [Source] whose
// [Source.ReportOutcome] is a no-op.
type GetterFunc func(ctx context.Context, req Request) (Credential, bool, error)

// Name returns `"getter-func"`.
func (f GetterFunc) Name() string {
	if f == nil {
		return "getter-func"
	}
	return "getter-func"
}

// Get invokes f(ctx, req), declining if f is nil.
func (f GetterFunc) Get(ctx context.Context, req Request) (Credential, bool, error) {
	if ctx == nil {
		panic("credential: nil context.Context in GetterFunc.Get is misuse")
	}
	if err := req.Validate(); err != nil {
		return Credential{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return Credential{}, false, err
	}
	if f == nil {
		return Credential{}, false, nil
	}
	return f(ctx, req)
}

// ReportOutcome is a no-op for stateless [GetterFunc] adapters after validating `outcome`.
func (f GetterFunc) ReportOutcome(ctx context.Context, outcome Outcome) error {
	if ctx == nil {
		panic("credential: nil context.Context in GetterFunc.ReportOutcome is misuse")
	}
	if err := outcome.Validate(); err != nil {
		return err
	}
	if f == nil {
		return ctx.Err()
	}
	return ctx.Err()
}

// Answer bundles a selected [Credential] with the answering [Source] and the
// concrete request [Destination] so callers report approval (`ApproveOnce`) or
// rejection (`Reject`) strictly to that source.
type Answer struct {
	credential  Credential
	requestDest Destination
	source      Source
	approved    bool
}

// Credential returns the selected [Credential].
func (a *Answer) Credential() Credential {
	if a == nil {
		return Credential{}
	}
	return a.credential
}

// Destination returns the concrete request [Destination] for which this answer
// was selected.
func (a *Answer) Destination() Destination {
	if a == nil {
		return Destination{}
	}
	if !a.requestDest.IsZero() {
		return a.requestDest
	}
	return a.credential.Destination()
}

// SourceName returns the answering source's diagnostic name.
func (a *Answer) SourceName() string {
	if a == nil || a.source == nil {
		return ""
	}
	return a.source.Name()
}

// String redacts secrets across diagnostic formatting.
func (a *Answer) String() string {
	if a == nil {
		return "Answer{<nil>}"
	}
	return fmt.Sprintf("Answer{source=%q, dest=%s, cred=%s, approved=%v}", a.SourceName(), a.Destination().DisplayString(), a.credential.RedactedSummary(), a.approved)
}

// GoString redacts secrets in `%#v` output.
func (a *Answer) GoString() string { return a.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` never reflect
// into unexported secret-bearing fields.
func (a *Answer) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, a.String()) }

// ApproveOnce reports [OutcomeApproved] at most once to the answering source,
// retaining any reporting failure as [*SourceFailedError].
func (a *Answer) ApproveOnce(ctx context.Context, useHTTPPath bool, now time.Time) error {
	if ctx == nil {
		panic("credential: nil context.Context in Answer.ApproveOnce is misuse")
	}
	if a == nil || a.source == nil || a.approved || a.credential.IsZero() || a.credential.Continue() {
		return nil
	}
	dest := a.Destination()
	if _, hasExp := a.credential.Expiry(); hasExp && now.IsZero() {
		return &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseApprove,
			Source:      a.source.Name(),
			Field:       "Now",
			Reason:      "current time Now is required to approve an expiring credential",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.approved = true
	err := a.source.ReportOutcome(ctx, Outcome{
		Kind:        OutcomeApproved,
		Destination: dest,
		Credential:  a.credential,
		UseHTTPPath: useHTTPPath,
		Now:         now,
	})
	if err != nil {
		return wrapSourceOutcomeError(ctx, a.source.Name(), PhaseApprove, dest, err, a.credential.Secrets()...)
	}
	return nil
}

// Reject reports [OutcomeRejected] to the answering source, retaining any
// reporting failure as [*SourceFailedError].
func (a *Answer) Reject(ctx context.Context, useHTTPPath bool, now time.Time) error {
	if ctx == nil {
		panic("credential: nil context.Context in Answer.Reject is misuse")
	}
	if a == nil || a.source == nil || a.credential.IsZero() {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dest := a.Destination()
	err := a.source.ReportOutcome(ctx, Outcome{
		Kind:        OutcomeRejected,
		Destination: dest,
		Credential:  a.credential,
		UseHTTPPath: useHTTPPath,
		Now:         now,
	})
	if err != nil {
		return wrapSourceOutcomeError(ctx, a.source.Name(), PhaseReject, dest, err, a.credential.Secrets()...)
	}
	return nil
}

func wrapSourceOutcomeError(ctx context.Context, sourceName string, phase Phase, dest Destination, err error, secrets ...string) error {
	if cErr, ok := callerCancellationError(ctx, err, secrets...); ok {
		return cErr
	}
	if errors.Is(err, ErrInvalidCredential) || errors.Is(err, ErrProgramRefused) || errors.Is(err, ErrSourceFailed) {
		return redactPassthroughError(err, secrets...)
	}
	return &SourceFailedError{
		Destination: dest,
		Phase:       phase,
		Source:      sourceName,
		Cause:       RedactError(err, secrets...),
	}
}

// Select queries `sources` in order for `req`:
//   - Invalid `req.Destination` or control bytes in `req` fail with
//     [*InvalidCredentialError] BEFORE checking `ctx.Err`.
//   - Expired answers (`cred.ExpiredAt(req.Now)`) are discarded and `s.Get` is
//     given one opportunity to answer anew before moving to the next source.
//   - Any source returning a non-nil error stops composition immediately.
//   - If all sources decline, returns (nil, false, nil) when required is
//     false, or [*NoCredentialError] when required is true.
func Select(ctx context.Context, req Request, required bool, sources ...Source) (*Answer, bool, error) {
	if ctx == nil {
		panic("credential: nil context.Context in Select is misuse")
	}
	if err := req.Validate(); err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	for _, src := range sources {
		if src == nil {
			continue
		}
		if fn, ok := src.(GetterFunc); ok && fn == nil {
			continue
		}
		for attempt := range 2 {
			_ = attempt
			cred, found, err := src.Get(ctx, req)
			if err != nil {
				if cErr, ok := callerCancellationError(ctx, err, req.State...); ok {
					return nil, false, cErr
				}
				if errors.Is(err, ErrNoCredential) || errors.Is(err, ErrInvalidCredential) ||
					errors.Is(err, ErrProgramRefused) || errors.Is(err, ErrSourceFailed) {
					return nil, false, redactPassthroughError(err, req.State...)
				}
				return nil, false, &SourceFailedError{
					Destination: req.Destination,
					Phase:       PhaseGet,
					Source:      RedactText(src.Name(), req.State...),
					Cause:       RedactError(err, req.State...),
				}
			}
			if !found {
				break
			}
			if !cred.Destination().SameOrigin(req.Destination) || !PathCovers(cred.Destination().Path(), req.Destination.Path()) {
				return nil, false, &InvalidCredentialError{
					Destination: req.Destination,
					Phase:       PhaseGet,
					Source:      src.Name(),
					Field:       "destination",
					Reason:      fmt.Sprintf("source %q returned credential bound to %s for request %s", src.Name(), cred.Destination().DisplayString(), req.Destination.DisplayString()),
				}
			}
			if _, hasExp := cred.Expiry(); hasExp {
				if req.Now.IsZero() {
					return nil, false, &InvalidCredentialError{
						Destination: req.Destination,
						Phase:       PhaseGet,
						Source:      src.Name(),
						Field:       "Now",
						Reason:      "current time Now is required to evaluate credential expiry",
					}
				}
				if cred.ExpiredAt(req.Now) {
					// Discard expired credential and allow source one fresh attempt after
					// rejecting/evicting the expired value.
					_ = src.ReportOutcome(ctx, Outcome{
						Kind:        OutcomeRejected,
						Destination: req.Destination,
						Credential:  cred,
						UseHTTPPath: req.UseHTTPPath,
						Now:         req.Now,
					})
					continue
				}
			}
			return &Answer{
				credential:  cred,
				requestDest: req.Destination,
				source:      src,
			}, true, nil
		}
	}

	if !required {
		return nil, false, nil
	}
	return nil, false, &NoCredentialError{
		Destination: req.Destination,
		Phase:       PhaseGet,
	}
}

// FixedTokenOptions configures optional parameters on [NewFixedTokenSource]
// using plain scalar fields.
type FixedTokenOptions struct {
	Name       string
	Username   string
	AuthScheme string
	Ephemeral  bool
}

// DefaultFixedTokenOptions returns standard [FixedTokenOptions].
func DefaultFixedTokenOptions() FixedTokenOptions {
	return FixedTokenOptions{}
}

// FixedTokenSource returns a fixed password/token or explicit authorization
// scheme ONLY for its assigned [Destination].
type FixedTokenSource struct {
	name string
	cred Credential
}

// NewFixedTokenSource validates `(dest, token, opts)` and constructs a
// [FixedTokenSource].
func NewFixedTokenSource(dest Destination, token string, opts FixedTokenOptions) (*FixedTokenSource, error) {
	if dest.IsZero() {
		return nil, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "Destination",
			Reason: "FixedTokenSource requires an explicit Destination",
		}
	}
	if token == "" {
		return nil, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "Token",
			Reason:      "FixedTokenSource requires a non-empty Token",
		}
	}
	var cred Credential
	var err error
	if opts.AuthScheme != "" {
		cred, err = NewAuthorization(dest, opts.AuthScheme, token, AuthOptions{
			Username:  opts.Username,
			Ephemeral: opts.Ephemeral,
		})
	} else {
		cred, err = NewBasic(dest, opts.Username, token, BasicOptions{
			Ephemeral: opts.Ephemeral,
		})
	}
	if err != nil {
		return nil, err
	}
	name := opts.Name
	if name == "" {
		name = "fixed-token"
	}
	return &FixedTokenSource{
		name: name,
		cred: cred,
	}, nil
}

// Name returns the fixed source's diagnostic name.
func (s *FixedTokenSource) Name() string {
	if s == nil {
		return "fixed-token"
	}
	return s.name
}

// String redacts secret fields in diagnostic output.
func (s *FixedTokenSource) String() string {
	if s == nil {
		return "FixedTokenSource{<nil>}"
	}
	return fmt.Sprintf("FixedTokenSource{name=%q, cred=%s}", s.name, s.cred.RedactedSummary())
}

// GoString redacts secret fields in `%#v` output.
func (s *FixedTokenSource) GoString() string { return s.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` never reflect
// into unexported secret-bearing fields.
func (s *FixedTokenSource) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.String()) }

// Get returns the fixed credential only when `req.Destination` matches the
// assigned origin and path.
func (s *FixedTokenSource) Get(ctx context.Context, req Request) (Credential, bool, error) {
	if ctx == nil {
		panic("credential: nil context.Context in FixedTokenSource.Get is misuse")
	}
	if err := req.Validate(); err != nil {
		return Credential{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return Credential{}, false, err
	}
	if s == nil || !s.cred.Destination().SameOrigin(req.Destination) || !PathCovers(s.cred.Destination().Path(), req.Destination.Path()) {
		return Credential{}, false, nil
	}
	if req.Username != "" && s.cred.Username() != "" && s.cred.Username() != req.Username {
		return Credential{}, false, nil
	}
	out := s.cred
	scopedDest, err := req.Destination.WithPath(s.cred.Destination().Path())
	if err != nil {
		return Credential{}, false, err
	}
	out.destination = scopedDest
	return out, true, nil
}

// ReportOutcome is a no-op on [FixedTokenSource] after validating `outcome`.
func (s *FixedTokenSource) ReportOutcome(ctx context.Context, outcome Outcome) error {
	if ctx == nil {
		panic("credential: nil context.Context in FixedTokenSource.ReportOutcome is misuse")
	}
	if err := outcome.Validate(); err != nil {
		return err
	}
	return ctx.Err()
}

// SSHHostKeyVerifier verifies a remote SSH server's host key for a specific
// [Destination].
type SSHHostKeyVerifier interface {
	VerifyHostKey(ctx context.Context, dest Destination, algorithm string, rawPublicKey []byte) error
}

// SSHHostKeyVerifierFunc adapts an ordinary function to [SSHHostKeyVerifier].
type SSHHostKeyVerifierFunc func(ctx context.Context, dest Destination, algorithm string, rawPublicKey []byte) error

// VerifyHostKey invokes f, failing with [ErrServerUnverified] if f is nil.
func (f SSHHostKeyVerifierFunc) VerifyHostKey(ctx context.Context, dest Destination, algorithm string, rawPublicKey []byte) error {
	if ctx == nil {
		panic("credential: nil context.Context in SSHHostKeyVerifierFunc.VerifyHostKey is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f == nil {
		return &ServerUnverifiedError{
			Destination: dest,
			Phase:       PhaseVerify,
			Mechanism:   "ssh-host-key",
			Reason:      "no SSHHostKeyVerifier configured",
		}
	}
	return f(ctx, dest, algorithm, slices.Clone(rawPublicKey))
}

// VerifySSHHostKey runs `verifier` for `dest`, refusing nil verifiers and
// classifying rejections as [*ServerUnverifiedError].
func VerifySSHHostKey(ctx context.Context, verifier SSHHostKeyVerifier, dest Destination, algorithm string, rawPublicKey []byte) error {
	if ctx == nil {
		panic("credential: nil context.Context in VerifySSHHostKey is misuse")
	}
	if dest.IsZero() {
		return &InvalidCredentialError{Phase: PhaseVerify, Field: "destination", Reason: "destination is required"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if verifier == nil {
		return &ServerUnverifiedError{
			Destination: dest,
			Phase:       PhaseVerify,
			Mechanism:   "ssh-host-key",
			Reason:      "SSH host-key verifier is required",
		}
	}
	if fn, ok := verifier.(SSHHostKeyVerifierFunc); ok && fn == nil {
		return &ServerUnverifiedError{
			Destination: dest,
			Phase:       PhaseVerify,
			Mechanism:   "ssh-host-key",
			Reason:      "SSH host-key verifier is required",
		}
	}
	if err := verifier.VerifyHostKey(ctx, dest, algorithm, rawPublicKey); err != nil {
		if cErr, ok := callerCancellationError(ctx, err); ok {
			return cErr
		}
		if errors.Is(err, ErrServerUnverified) {
			return redactPassthroughError(err)
		}
		return &ServerUnverifiedError{
			Destination: dest,
			Phase:       PhaseVerify,
			Mechanism:   "ssh-host-key",
			Cause:       RedactError(err),
		}
	}
	return nil
}

// TLSPeerVerifier verifies a TLS peer's DER-encoded certificate chain for a
// specific [Destination].
type TLSPeerVerifier interface {
	VerifyPeerCertificates(ctx context.Context, dest Destination, rawCerts [][]byte) error
}

// TLSPeerVerifierFunc adapts an ordinary function to [TLSPeerVerifier].
type TLSPeerVerifierFunc func(ctx context.Context, dest Destination, rawCerts [][]byte) error

// VerifyPeerCertificates invokes f, failing with [ErrServerUnverified] if f is nil.
func (f TLSPeerVerifierFunc) VerifyPeerCertificates(ctx context.Context, dest Destination, rawCerts [][]byte) error {
	if ctx == nil {
		panic("credential: nil context.Context in TLSPeerVerifierFunc.VerifyPeerCertificates is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f == nil {
		return &ServerUnverifiedError{
			Destination: dest,
			Phase:       PhaseVerify,
			Mechanism:   "tls",
			Reason:      "no TLSPeerVerifier configured",
		}
	}
	cloned := make([][]byte, len(rawCerts))
	for i, der := range rawCerts {
		cloned[i] = slices.Clone(der)
	}
	return f(ctx, dest, cloned)
}

// TLSVerifyOptions configures destination-bound TLS peer verification using
// plain scalar fields.
type TLSVerifyOptions struct {
	InsecureSkipVerify bool
}

// DefaultTLSVerifyOptions returns standard [TLSVerifyOptions] with peer
// verification enforced (`InsecureSkipVerify: false`).
func DefaultTLSVerifyOptions() TLSVerifyOptions {
	return TLSVerifyOptions{}
}

// VerifyTLSPeer verifies `rawCerts` for `dest` via `verifier` unless
// `opts.InsecureSkipVerify` was explicitly selected by the caller, classifying
// missing verifiers, empty chains, or verification failures as
// [*ServerUnverifiedError].
func VerifyTLSPeer(ctx context.Context, verifier TLSPeerVerifier, dest Destination, rawCerts [][]byte, opts TLSVerifyOptions) error {
	if ctx == nil {
		panic("credential: nil context.Context in VerifyTLSPeer is misuse")
	}
	if dest.IsZero() || dest.Hostname() == "" {
		return &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseVerify,
			Field:       "destination",
			Reason:      "TLS verification requires a non-empty destination hostname",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.InsecureSkipVerify {
		return nil
	}
	if verifier == nil {
		return &ServerUnverifiedError{
			Destination: dest,
			Phase:       PhaseVerify,
			Mechanism:   "tls",
			Reason:      "explicit TLSPeerVerifier is required when InsecureSkipVerify is false",
		}
	}
	if fn, ok := verifier.(TLSPeerVerifierFunc); ok && fn == nil {
		return &ServerUnverifiedError{
			Destination: dest,
			Phase:       PhaseVerify,
			Mechanism:   "tls",
			Reason:      "explicit TLSPeerVerifier is required when InsecureSkipVerify is false",
		}
	}
	if len(rawCerts) == 0 {
		return &ServerUnverifiedError{
			Destination: dest,
			Phase:       PhaseVerify,
			Mechanism:   "tls",
			Reason:      "peer presented no TLS certificates",
		}
	}
	if err := verifier.VerifyPeerCertificates(ctx, dest, rawCerts); err != nil {
		if cErr, ok := callerCancellationError(ctx, err); ok {
			return cErr
		}
		if errors.Is(err, ErrServerUnverified) {
			return redactPassthroughError(err)
		}
		return &ServerUnverifiedError{
			Destination: dest,
			Phase:       PhaseVerify,
			Mechanism:   "tls",
			Cause:       RedactError(err),
		}
	}
	return nil
}
