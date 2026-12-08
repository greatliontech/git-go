package transport

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
)

// NonceStatus classifies the result of checking a push certificate's nonce
// against the server's issued challenge, secret, repository identity, clock,
// and slop window.
type NonceStatus string

const (
	// NonceUnchecked indicates that no push-certificate nonce verification was performed.
	NonceUnchecked NonceStatus = ""
	// NonceOK indicates that the push-certificate nonce matched the current server nonce.
	NonceOK NonceStatus = "OK"
	// NonceBad indicates that the push-certificate nonce was malformed or failed HMAC verification.
	NonceBad NonceStatus = "BAD"
	// NonceMissing indicates that the push certificate omitted a nonce when the server advertised one.
	NonceMissing NonceStatus = "MISSING"
	// NonceSlop indicates that the push-certificate nonce verified within the configured timestamp slop window.
	NonceSlop NonceStatus = "SLOP"
	// NonceUnsolicited indicates that a push certificate included a nonce when none was advertised.
	NonceUnsolicited NonceStatus = "UNSOLICITED"
)

// Valid reports whether s is one of the five terminal [NonceStatus] constants.
func (s NonceStatus) Valid() bool {
	switch s {
	case NonceOK, NonceBad, NonceMissing, NonceSlop, NonceUnsolicited:
		return true
	default:
		return false
	}
}

// String returns the canonical wire/hook status string of s.
func (s NonceStatus) String() string { return string(s) }

// NonceCodec computes a push-certificate challenge nonce for a repository hash
// format, repository identity, host secret, and positive Unix timestamp.
type NonceCodec interface {
	IssueNonce(format object.Format, identity string, secret []byte, timestampSeconds int64) (string, error)
}

// NonceCodecFunc adapts a plain function to [NonceCodec].
type NonceCodecFunc func(format object.Format, identity string, secret []byte, timestampSeconds int64) (string, error)

// IssueNonce invokes f, failing with [*InvalidServingPolicyError] when f is nil.
func (f NonceCodecFunc) IssueNonce(format object.Format, identity string, secret []byte, timestampSeconds int64) (string, error) {
	if f == nil {
		return "", &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.Codec",
			Reason:  "nil NonceCodecFunc",
		}
	}
	return f(format, identity, secret, timestampSeconds)
}

// DefaultNonceCodec returns the default [NonceCodec] using standard RFC 2104
// HMAC (HMAC-SHA-1 or HMAC-SHA-256 matching format) keyed by secret over
// `<identity>:<timestamp>`.
func DefaultNonceCodec() NonceCodec {
	return NonceCodecFunc(issueStandardPushCertNonce)
}

// GitCompatNonceCodec returns an opt-in [NonceCodec] for mixed-fleet stateless
// HTTP receive-pack deployments matching native Git's argument order, which uses
// `<identity>:<timestamp>` as the HMAC key over the host secret seed.
func GitCompatNonceCodec() NonceCodec {
	return NonceCodecFunc(issueGitCompatPushCertNonce)
}

// PushCertNonceOptions holds the explicit host secret, stable repository
// identity, clock source, permitted slop in seconds, optional previously
// issued challenge nonce, and optional [NonceCodec] (defaulting to
// [DefaultNonceCodec]) for push-certificate serving.
//
// Zero SlopSeconds permits zero clock-skew difference in stateless mode; an
// empty Secret disables push-cert advertisement unless IssuedNonce is supplied.
type PushCertNonceOptions struct {
	Secret      []byte
	Identity    string
	Clock       object.Clock
	SlopSeconds int64
	IssuedNonce string
	Codec       NonceCodec
}

// DefaultPushCertNonceOptions returns explicit default [PushCertNonceOptions].
func DefaultPushCertNonceOptions() PushCertNonceOptions {
	return PushCertNonceOptions{}
}

// NonceEvidence records the complete diagnostic evidence produced by checking a
// push certificate's nonce.
type NonceEvidence struct {
	ChallengeAdvertised  bool
	Status               NonceStatus
	IssuedNonce          string
	ReceivedNonce        string
	HookChallengeNonce   string
	Identity             string
	CurrentTime          int64
	IssuedTime           int64
	HasIssuedTime        bool
	CertTimestamp        int64
	HasCertTimestamp     bool
	SignedAgeSeconds     int64
	PermittedSlopSeconds int64
}

// NoncePolicy decides whether a push certificate's [NonceEvidence] is accepted
// for a push.
type NoncePolicy interface {
	AcceptNonce(ev NonceEvidence) error
}

// NoncePolicyFunc adapts a plain function to [NoncePolicy].
type NoncePolicyFunc func(ev NonceEvidence) error

// AcceptNonce invokes f(ev), accepting when f is nil.
func (f NoncePolicyFunc) AcceptNonce(ev NonceEvidence) error {
	if f == nil {
		return nil
	}
	return f(ev)
}

// StrictNoncePolicy returns a [NoncePolicy] that accepts [NonceOK] (including
// stateless challenges accepted within permitted slop) and rejects every other
// [NonceStatus] with [*NonceBadError].
func StrictNoncePolicy() NoncePolicy {
	return NoncePolicyFunc(func(ev NonceEvidence) error {
		if ev.Status == NonceOK {
			return nil
		}
		return &NonceBadError{
			Status:        ev.Status,
			IssuedNonce:   ev.IssuedNonce,
			ReceivedNonce: ev.ReceivedNonce,
			SlopSeconds:   ev.SignedAgeSeconds,
			PermittedSlop: ev.PermittedSlopSeconds,
			Reason:        fmt.Sprintf("push certificate nonce rejected (%s)", ev.Status),
		}
	})
}

// IssuePushCertNonce computes an RFC 2104 HMAC timestamp nonce in format
// (`<decimal-seconds>-<lowercase-hex-mac>`) using [DefaultNonceCodec] (secret
// as the HMAC key and `<identity>:<timestamp>` as the HMAC message).
func IssuePushCertNonce(format object.Format, identity string, secret []byte, timestampSeconds int64) (string, error) {
	return issueStandardPushCertNonce(format, identity, secret, timestampSeconds)
}

func issueStandardPushCertNonce(format object.Format, identity string, secret []byte, timestampSeconds int64) (string, error) {
	return issueHMACPushCertNonce(format, identity, secret, timestampSeconds, false)
}

func issueGitCompatPushCertNonce(format object.Format, identity string, secret []byte, timestampSeconds int64) (string, error) {
	return issueHMACPushCertNonce(format, identity, secret, timestampSeconds, true)
}

func issueHMACPushCertNonce(format object.Format, identity string, secret []byte, timestampSeconds int64, gitCompatKeyOrder bool) (string, error) {
	if !format.Valid() {
		return "", &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Format",
			Reason:  fmt.Sprintf("invalid object format %v for push-cert nonce", format),
		}
	}
	if len(secret) == 0 {
		return "", &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.Secret",
			Reason:  "push-cert nonce secret must not be empty",
		}
	}
	if timestampSeconds <= 0 {
		return "", &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.Timestamp",
			Value:   strconv.FormatInt(timestampSeconds, 10),
			Reason:  "push-cert nonce timestamp must be positive Unix seconds",
		}
	}
	if strings.ContainsAny(identity, "\x00\n") {
		return "", &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.Identity",
			Reason:  "push-cert repository identity must not contain NUL or LF",
		}
	}
	identTS := fmt.Appendf(nil, "%s:%d", identity, timestampSeconds)
	key, msg := secret, identTS
	if gitCompatKeyOrder {
		key, msg = identTS, secret
	}
	macHex, err := computeFormatHMAC(format, key, msg)
	if err != nil {
		return "", err
	}
	nonce := fmt.Sprintf("%d-%s", timestampSeconds, macHex)
	if err := ValidatePushCertNonce(nonce, pktline.DirectionWrite, ServiceReceivePack, ProtocolV0, "advertisement"); err != nil {
		return "", &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce",
			Reason:  err.Error(),
			Cause:   err,
		}
	}
	return nonce, nil
}

func issuePushCertNonceWithCodec(codec NonceCodec, format object.Format, identity string, secret []byte, timestampSeconds int64) (string, error) {
	if codec == nil {
		return issueStandardPushCertNonce(format, identity, secret, timestampSeconds)
	}
	nonce, err := codec.IssueNonce(format, identity, secret, timestampSeconds)
	if err != nil {
		return "", err
	}
	if err := ValidatePushCertNonce(nonce, pktline.DirectionWrite, ServiceReceivePack, ProtocolV0, "advertisement"); err != nil {
		return "", &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.Codec",
			Reason:  err.Error(),
			Cause:   err,
		}
	}
	return nonce, nil
}

func computeFormatHMAC(format object.Format, key, message []byte) (string, error) {
	mac, err := object.NewHMAC(format, key)
	if err != nil {
		return "", &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Format",
			Reason:  fmt.Sprintf("invalid object format %v for push-cert nonce", format),
			Cause:   err,
		}
	}
	_, _ = mac.Write(message)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func constantTimeEqualStrings(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func parsePositiveNonceTimestamp(nonce string) (int64, string, bool) {
	dash := strings.IndexByte(nonce, '-')
	if dash <= 0 {
		return 0, "", false
	}
	tsPart := nonce[:dash]
	macPart := nonce[dash+1:]
	if tsPart[0] < '1' || tsPart[0] > '9' || macPart == "" {
		return 0, "", false
	}
	for i := range len(tsPart) {
		if tsPart[i] < '0' || tsPart[i] > '9' {
			return 0, "", false
		}
	}
	ts, err := strconv.ParseInt(tsPart, 10, 64)
	if err != nil || ts <= 0 {
		return 0, "", false
	}
	return ts, macPart, true
}

func absInt64WithinLimit(diff int64, limit int64) bool {
	if limit < 0 {
		return false
	}
	if diff == math.MinInt64 {
		return false
	}
	if diff < 0 {
		diff = -diff
	}
	return diff <= limit
}

// ExtractRawCertificateNonce extracts the `nonce <val>` header from raw push
// certificate bytes before full grammar validation so diagnostic MISSING or
// UNSOLICITED nonce evidence can be computed even on malformed envelopes.
func ExtractRawCertificateNonce(raw []byte) (nonce string, found bool) {
	pos := 0
	first := true
	for pos < len(raw) {
		nl := bytes.IndexByte(raw[pos:], '\n')
		if nl < 0 {
			break
		}
		line := string(raw[pos : pos+nl])
		pos += nl + 1
		if first {
			first = false
			continue
		}
		if line == "" {
			break
		}
		if strings.HasPrefix(line, "nonce ") {
			return strings.TrimPrefix(line, "nonce "), true
		}
	}
	return "", false
}

// CheckPushCertNonce evaluates a received push-certificate nonce in constant
// time against the issued challenge (for continuous conversations) or stateless
// HMAC timestamp and slop rules (for stateless round-based conversations).
func CheckPushCertNonce(
	format object.Format,
	receivedNonce string,
	hasNonceHeader bool,
	challengeAdvertised bool,
	stateless bool,
	opts PushCertNonceOptions,
) (NonceEvidence, error) {
	if !format.Valid() {
		return NonceEvidence{}, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Format",
			Reason:  "invalid object format for nonce check",
		}
	}
	if opts.SlopSeconds < 0 {
		return NonceEvidence{}, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "SlopSeconds",
			Value:   strconv.FormatInt(opts.SlopSeconds, 10),
			Reason:  "negative permitted nonce slop",
		}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return NonceEvidence{}, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.Clock",
			Reason:  "nil object.ClockFunc",
		}
	}
	if fn, ok := opts.Codec.(NonceCodecFunc); ok && fn == nil {
		return NonceEvidence{}, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Nonce.Codec",
			Reason:  "nil NonceCodecFunc",
		}
	}

	var now time.Time
	if opts.Clock != nil {
		now = opts.Clock.Now()
	}
	if now.IsZero() {
		now = time.Now()
	}
	curSec := now.Unix()
	ev := NonceEvidence{
		ChallengeAdvertised:  challengeAdvertised,
		IssuedNonce:          opts.IssuedNonce,
		ReceivedNonce:        receivedNonce,
		HookChallengeNonce:   opts.IssuedNonce,
		Identity:             opts.Identity,
		CurrentTime:          curSec,
		PermittedSlopSeconds: opts.SlopSeconds,
	}
	if issuedTS, _, ok := parsePositiveNonceTimestamp(opts.IssuedNonce); ok {
		ev.IssuedTime = issuedTS
		ev.HasIssuedTime = true
	}
	if certTS, _, ok := parsePositiveNonceTimestamp(receivedNonce); ok {
		ev.CertTimestamp = certTS
		ev.HasCertTimestamp = true
	}

	if !hasNonceHeader {
		ev.Status = NonceMissing
		return ev, nil
	}
	if !challengeAdvertised || opts.IssuedNonce == "" {
		ev.Status = NonceUnsolicited
		return ev, nil
	}

	if constantTimeEqualStrings(opts.IssuedNonce, receivedNonce) {
		ev.Status = NonceOK
		ev.HookChallengeNonce = opts.IssuedNonce
		if ev.HasCertTimestamp {
			ev.SignedAgeSeconds = curSec - ev.CertTimestamp
		}
		return ev, nil
	}

	if !stateless {
		ev.Status = NonceBad
		return ev, nil
	}

	if !ev.HasCertTimestamp {
		ev.Status = NonceBad
		return ev, nil
	}
	expected, err := issuePushCertNonceWithCodec(opts.Codec, format, opts.Identity, opts.Secret, ev.CertTimestamp)
	if err != nil || !constantTimeEqualStrings(expected, receivedNonce) {
		ev.Status = NonceBad
		return ev, nil
	}

	diff := curSec - ev.CertTimestamp
	ev.SignedAgeSeconds = diff
	if absInt64WithinLimit(diff, opts.SlopSeconds) {
		ev.Status = NonceOK
		ev.HookChallengeNonce = receivedNonce
	} else {
		ev.Status = NonceSlop
		ev.HookChallengeNonce = opts.IssuedNonce
	}
	return ev, nil
}

// CertificateEvidence holds the parsed push certificate, auxiliary blob ID
// (computed in memory from [PushCertificate.WireBytes] without persisting to
// the repository), cryptographic signature verdict, status letter, and nonce
// evidence passed to verdicts, pre-commit policy hooks, and external hooks.
type CertificateEvidence struct {
	Present          bool
	Certificate      PushCertificate
	BlobID           object.ID
	SignatureChecked bool
	SignatureVerdict signature.Verdict
	StatusCode       byte
	Nonce            NonceEvidence
}

func deriveCertStatusCode(checked bool, v signature.Verdict) byte {
	if !checked || !v.Signed {
		return 'N'
	}
	raw := string(v.RawStatus)
	for line := range strings.SplitSeq(raw, "\n") {
		trimmed := strings.TrimPrefix(strings.TrimSuffix(line, "\r"), "[GNUPG:] ")
		switch {
		case strings.HasPrefix(trimmed, "GOODSIG "):
			return 'G'
		case strings.HasPrefix(trimmed, "BADSIG "):
			return 'B'
		case strings.HasPrefix(trimmed, "ERRSIG "):
			return 'E'
		case strings.HasPrefix(trimmed, "EXPSIG "):
			return 'X'
		case strings.HasPrefix(trimmed, "EXPKEYSIG "):
			return 'Y'
		case strings.HasPrefix(trimmed, "REVKEYSIG "):
			return 'R'
		}
	}
	if v.Valid {
		return 'G'
	}
	return 'B'
}

// VerifyPushCertificate splits and cryptographically verifies cert through
// verifier (when non-nil), computes its in-memory Git blob ID without writing
// to storage, and evaluates its nonce evidence.
func VerifyPushCertificate(
	ctx context.Context,
	format object.Format,
	cert PushCertificate,
	verifier signature.Verifier,
	challengeAdvertised bool,
	stateless bool,
	nonceOpts PushCertNonceOptions,
) (CertificateEvidence, error) {
	if ctx == nil {
		panic("transport: nil context.Context in VerifyPushCertificate is misuse")
	}
	if !format.Valid() {
		return CertificateEvidence{}, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Format",
			Reason:  "invalid object format for push certificate verification",
		}
	}
	if cert.IsZero() {
		return CertificateEvidence{}, &ProtocolError{
			Service:    ServiceReceivePack,
			Version:    ProtocolV0,
			HasVersion: true,
			Phase:      "push-cert",
			Direction:  pktline.DirectionRead,
			Field:      "Certificate",
			Reason:     "zero PushCertificate",
		}
	}
	nonceEv, err := CheckPushCertNonce(format, cert.Nonce(), cert.Nonce() != "", challengeAdvertised, stateless, nonceOpts)
	if err != nil {
		return CertificateEvidence{}, err
	}
	if err := ctx.Err(); err != nil {
		return CertificateEvidence{}, err
	}

	wireBytes := cert.WireBytes()
	blobID, err := object.ComputeID(ctx, format, object.KindBlob, object.NewBytesContent(wireBytes))
	if err != nil {
		return CertificateEvidence{}, err
	}

	ev := CertificateEvidence{
		Present:     true,
		Certificate: cert,
		BlobID:      blobID,
		StatusCode:  'N',
		Nonce:       nonceEv,
	}

	if fn, ok := verifier.(signature.VerifierFunc); ok && fn == nil {
		verifier = nil
	}
	if verifier != nil {
		split := signature.Split{
			Format:    format,
			Signed:    true,
			SigFormat: cert.SignatureFormat(),
			Payload:   cert.SignedPayload(),
			Signature: cert.Signature(),
		}
		verdict, vErr := signature.VerifySplit(ctx, split, verifier)
		if vErr != nil {
			if ctx.Err() != nil && (errors.Is(vErr, context.Canceled) || errors.Is(vErr, context.DeadlineExceeded)) {
				return CertificateEvidence{}, ctx.Err()
			}
			return CertificateEvidence{}, vErr
		}
		ev.SignatureChecked = true
		ev.SignatureVerdict = verdict
		ev.StatusCode = deriveCertStatusCode(true, verdict)
	}
	return ev, nil
}

// TakeoverSelector represents one parsed `receive.procReceiveRefs` selection
// rule (`[modifiers:]prefix` where modifiers before the first `:` select `a`
// for creation, `d` for deletion, `m` for modification, and `!` for inverse
// prefix matching, and trailing `/` bytes on prefix are stripped).
type TakeoverSelector struct {
	Raw       string
	Prefix    string
	Add       bool
	Delete    bool
	Modify    bool
	NegateRef bool
}

// ParseTakeoverSelector parses raw into a [TakeoverSelector] without glob
// expansion, ignoring unrecognized modifier letters before the first colon as
// Git does.
func ParseTakeoverSelector(raw string) TakeoverSelector {
	sel := TakeoverSelector{Raw: raw}
	mods, prefixPart, hasColon := strings.Cut(raw, ":")
	if hasColon {
		for i := range len(mods) {
			switch mods[i] {
			case 'a':
				sel.Add = true
			case 'd':
				sel.Delete = true
			case 'm':
				sel.Modify = true
			case '!':
				sel.NegateRef = true
			}
		}
	} else {
		prefixPart = raw
		sel.Add = true
		sel.Delete = true
		sel.Modify = true
	}
	sel.Prefix = strings.TrimRight(prefixPart, "/")
	return sel
}

// ParseTakeoverSelectors parses a slice of raw `receive.procReceiveRefs` strings.
func ParseTakeoverSelectors(raws ...string) []TakeoverSelector {
	if len(raws) == 0 {
		return nil
	}
	out := make([]TakeoverSelector, len(raws))
	for i, r := range raws {
		out[i] = ParseTakeoverSelector(r)
	}
	return out
}

func matchesTakeoverPrefix(refName, prefix string) bool {
	if !strings.HasPrefix(refName, prefix) {
		return false
	}
	rem := refName[len(prefix):]
	return rem == "" || rem[0] == '/'
}

// MatchTakeoverSelectors reports whether cmd matches at least one selector in
// selectors by logical OR over action class and literal slash-bounded prefix.
func MatchTakeoverSelectors(selectors []TakeoverSelector, cmd PushCommand) bool {
	isAdd := cmd.Old.IsNull() && !cmd.New.IsNull()
	isDel := !cmd.Old.IsNull() && cmd.New.IsNull()
	isMod := !cmd.Old.IsNull() && !cmd.New.IsNull()
	refStr := cmd.Ref.String()

	for _, sel := range selectors {
		switch {
		case isAdd && !sel.Add:
			continue
		case isDel && !sel.Delete:
			continue
		case isMod && !sel.Modify:
			continue
		case !isAdd && !isDel && !isMod:
			continue
		}
		matched := matchesTakeoverPrefix(refStr, sel.Prefix)
		if sel.NegateRef {
			matched = !matched
		}
		if matched {
			return true
		}
	}
	return false
}

// TakeoverOutcomeKind classifies a takeover function's or `proc-receive` hook's
// decision for one selected command.
type TakeoverOutcomeKind uint8

const (
	// TakeoverOutcomeUnknown indicates an unset or unrecognized takeover outcome.
	TakeoverOutcomeUnknown TakeoverOutcomeKind = 0
	// TakeoverOutcomeAccepted indicates that the takeover handler accepted and applied the command.
	TakeoverOutcomeAccepted TakeoverOutcomeKind = 1
	// TakeoverOutcomeRejected indicates that the takeover handler rejected the command.
	TakeoverOutcomeRejected TakeoverOutcomeKind = 2
	// TakeoverOutcomeFallThrough delegates the command back to ordinary server reference updates.
	TakeoverOutcomeFallThrough TakeoverOutcomeKind = 3
)

// Valid reports whether k is a defined [TakeoverOutcomeKind] value.
func (k TakeoverOutcomeKind) Valid() bool {
	return k <= TakeoverOutcomeFallThrough
}

// String returns the canonical name of k.
func (k TakeoverOutcomeKind) String() string {
	switch k {
	case TakeoverOutcomeUnknown:
		return "unknown"
	case TakeoverOutcomeAccepted:
		return "accepted"
	case TakeoverOutcomeRejected:
		return "rejected"
	case TakeoverOutcomeFallThrough:
		return "fall-through"
	default:
		return fmt.Sprintf("TakeoverOutcomeKind(%d)", k)
	}
}

// TakeoverDestinationReport describes one actual destination metadata record
// reported after an `ok` reply by a takeover function or `proc-receive` hook.
type TakeoverDestinationReport struct {
	Ref          reference.Name
	HasRef       bool
	OldOID       object.ID
	HasOldOID    bool
	NewOID       object.ID
	HasNewOID    bool
	ForcedUpdate bool
}

// TakeoverCommandResult holds the terminal outcome and optional destination
// reports for one selected coalesced command returned by [PushTakeover] or
// [RunProcReceiveExchange].
type TakeoverCommandResult struct {
	Ref          reference.Name
	Outcome      TakeoverOutcomeKind
	Reason       string
	Destinations []TakeoverDestinationReport
}

// RunProcReceiveExchange executes the version-1 `proc-receive` pkt-line wire
// exchange over `(r, w)` for selected commands, returning one
// [TakeoverCommandResult] per command in commands order or a
// [*PushHookRefusedError] on protocol/handshake/completeness failure.
func RunProcReceiveExchange(
	ctx context.Context,
	r io.Reader,
	w io.Writer,
	closeStdin func() error,
	format object.Format,
	atomic bool,
	pushOptionsNegotiated bool,
	pushOptions []string,
	commands []PushCommand,
	limits WireLimits,
) ([]TakeoverCommandResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in RunProcReceiveExchange is misuse")
	}
	if !format.Valid() {
		return nil, &InvalidServingPolicyError{
			Service: ServiceReceivePack,
			Field:   "Format",
			Reason:  "invalid object format for proc-receive exchange",
		}
	}
	if err := ValidateWireLimits(limits, pktline.DirectionWrite, ServiceReceivePack, opt.Of(ProtocolV0), "proc-receive"); err != nil {
		return nil, err
	}
	if r == nil || w == nil {
		return nil, &PushHookRefusedError{
			Hook:     "proc-receive",
			Commands: slices.Clone(commands),
			Reason:   "nil proc-receive stream",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	pw, err := NewProtocolWriter(w, ServiceReceivePack, opt.Of(ProtocolV0), "proc-receive-handshake", limits)
	if err != nil {
		return nil, err
	}
	pr, err := NewProtocolReader(r, ServiceReceivePack, opt.Of(ProtocolV0), "proc-receive-handshake", limits)
	if err != nil {
		return nil, err
	}

	// 1. Handshake: `version=1[NUL features] LF` + flush.
	var feats []string
	if atomic {
		feats = append(feats, "atomic")
	}
	if pushOptionsNegotiated {
		feats = append(feats, "push-options")
	}
	verPayload := "version=1\n"
	if len(feats) > 0 {
		verPayload = "version=1\x00" + strings.Join(feats, " ") + "\n"
	}
	if _, err := pw.WriteData(ctx, []byte(verPayload)); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &PushHookRefusedError{
			Hook:     "proc-receive",
			Commands: slices.Clone(commands),
			Reason:   "failed writing version handshake to proc-receive hook",
			Cause:    err,
		}
	}
	if err := pw.WriteFlush(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &PushHookRefusedError{
			Hook:     "proc-receive",
			Commands: slices.Clone(commands),
			Reason:   "failed flushing version handshake to proc-receive hook",
			Cause:    err,
		}
	}

	sawVersion1 := false
	hookWantPushOptions := false
	for {
		pkt, rErr := pr.ReadPacket(ctx)
		if rErr != nil {
			if ctx.Err() != nil && (errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded)) {
				return nil, ctx.Err()
			}
			return nil, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: slices.Clone(commands),
				Reason:   "failed negotiating version with proc-receive hook",
				Cause:    rErr,
			}
		}
		if pkt.Kind == pktline.KindFlush {
			break
		}
		if pkt.Kind != pktline.KindData {
			return nil, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: slices.Clone(commands),
				Reason:   fmt.Sprintf("unexpected %s control packet in proc-receive handshake", pkt.Kind),
			}
		}
		rawLine := strings.TrimSuffix(string(pkt.Payload), "\n")
		beforeNUL, afterNUL, hasNUL := strings.Cut(rawLine, "\x00")
		if hasNUL && strings.IndexByte(afterNUL, 0) >= 0 {
			return nil, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: slices.Clone(commands),
				Reason:   "multiple NUL bytes in proc-receive version reply",
			}
		}
		if !strings.HasPrefix(beforeNUL, "version=") {
			return nil, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: slices.Clone(commands),
				Reason:   fmt.Sprintf("unexpected proc-receive handshake packet %q", beforeNUL),
			}
		}
		verVal := strings.TrimPrefix(beforeNUL, "version=")
		if verVal != "1" {
			return nil, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: slices.Clone(commands),
				Reason:   fmt.Sprintf("unsupported proc-receive version %q", verVal),
			}
		}
		sawVersion1 = true
		if hasNUL {
			for tok := range strings.FieldsSeq(afterNUL) {
				switch tok {
				case "push-options":
					if !pushOptionsNegotiated {
						return nil, &PushHookRefusedError{
							Hook:     "proc-receive",
							Commands: slices.Clone(commands),
							Reason:   "proc-receive selected unoffered push-options feature",
						}
					}
					hookWantPushOptions = true
				case "atomic":
					if !atomic {
						return nil, &PushHookRefusedError{
							Hook:     "proc-receive",
							Commands: slices.Clone(commands),
							Reason:   "proc-receive selected unoffered atomic feature",
						}
					}
				default:
					return nil, &PushHookRefusedError{
						Hook:     "proc-receive",
						Commands: slices.Clone(commands),
						Reason:   fmt.Sprintf("proc-receive selected unknown feature %q", tok),
					}
				}
			}
		}
	}
	if !sawVersion1 {
		return nil, &PushHookRefusedError{
			Hook:     "proc-receive",
			Commands: slices.Clone(commands),
			Reason:   "proc-receive hook omitted required version=1 reply",
		}
	}

	// 2. Send commands WITHOUT trailing LF, then flush; then push-options (exact
	// bytes) + flush if selected.
	pw.ResetPhase("proc-receive-commands")
	for _, cmd := range commands {
		cmdWire := fmt.Sprintf("%s %s %s", cmd.Old.String(), cmd.New.String(), cmd.Ref.String())
		if _, err := pw.WriteData(ctx, []byte(cmdWire)); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: slices.Clone(commands),
				Reason:   "failed writing commands to proc-receive hook",
				Cause:    err,
			}
		}
	}
	if err := pw.WriteFlush(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &PushHookRefusedError{
			Hook:     "proc-receive",
			Commands: slices.Clone(commands),
			Reason:   "failed flushing commands to proc-receive hook",
			Cause:    err,
		}
	}

	if hookWantPushOptions {
		pw.ResetPhase("proc-receive-options")
		for _, opt := range pushOptions {
			if _, err := pw.WriteData(ctx, []byte(opt)); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, &PushHookRefusedError{
					Hook:     "proc-receive",
					Commands: slices.Clone(commands),
					Reason:   "failed writing push-options to proc-receive hook",
					Cause:    err,
				}
			}
		}
		if err := pw.WriteFlush(ctx); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: slices.Clone(commands),
				Reason:   "failed flushing push-options to proc-receive hook",
				Cause:    err,
			}
		}
	}
	if closeStdin != nil {
		_ = closeStdin()
	}

	// 3. Read replies through terminal flush.
	pr.ResetPhase("proc-receive-replies")
	results := make([]TakeoverCommandResult, len(commands))
	indexByRef := make(map[string]int, len(commands))
	reported := make([]bool, len(commands))
	okCount := make([]int, len(commands))
	for i, cmd := range commands {
		results[i] = TakeoverCommandResult{
			Ref:     cmd.Ref,
			Outcome: TakeoverOutcomeUnknown,
		}
		if _, exists := indexByRef[cmd.Ref.String()]; !exists {
			indexByRef[cmd.Ref.String()] = i
		}
	}

	currentIdx := -1
	currentOK := false
	var protoErrReason string

	for {
		pkt, rErr := pr.ReadPacket(ctx)
		if rErr != nil {
			if ctx.Err() != nil && (errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded)) {
				return results, ctx.Err()
			}
			return results, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: slices.Clone(commands),
				Reason:   "proc-receive reply stream ended before terminal flush",
				Cause:    rErr,
			}
		}
		if pkt.Kind == pktline.KindFlush {
			break
		}
		if pkt.Kind != pktline.KindData || bytes.IndexByte(pkt.Payload, 0) >= 0 {
			return results, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: slices.Clone(commands),
				Reason:   "unexpected control packet or NUL in proc-receive reply",
			}
		}
		line := strings.TrimSuffix(string(pkt.Payload), "\n")
		head, rest, hasSP := strings.Cut(line, " ")
		if !hasSP {
			protoErrReason = fmt.Sprintf("proc-receive reported incomplete status line %q", line)
			currentOK = false
			continue
		}

		if head == "option" {
			if currentIdx < 0 || !currentOK {
				if protoErrReason == "" {
					protoErrReason = "proc-receive reported option without preceding ok directive"
				}
				continue
			}
			key, val, hasVal := strings.Cut(rest, " ")
			if key == "fall-through" {
				if hasVal {
					if protoErrReason == "" {
						protoErrReason = "proc-receive option fall-through takes no value"
					}
					continue
				}
				if okCount[currentIdx] > 1 {
					if protoErrReason == "" {
						protoErrReason = fmt.Sprintf("proc-receive reported fall-through after multiple ok directives on %q", results[currentIdx].Ref)
					}
					continue
				}
				results[currentIdx].Outcome = TakeoverOutcomeFallThrough
				continue
			}

			if len(results[currentIdx].Destinations) == 0 {
				results[currentIdx].Destinations = append(results[currentIdx].Destinations, TakeoverDestinationReport{})
			}
			dest := &results[currentIdx].Destinations[len(results[currentIdx].Destinations)-1]

			switch key {
			case "refname":
				if !hasVal {
					if protoErrReason == "" {
						protoErrReason = "proc-receive option refname missing value"
					}
					continue
				}
				rn, nErr := ValidateWireRefName(val, "option.refname", pktline.DirectionRead, ServiceReceivePack, ProtocolV0, true, "proc-receive", 0)
				if nErr != nil {
					if protoErrReason == "" {
						protoErrReason = nErr.Error()
					}
					continue
				}
				dest.Ref = rn
				dest.HasRef = true
			case "old-oid":
				if !hasVal {
					if protoErrReason == "" {
						protoErrReason = "proc-receive option old-oid missing value"
					}
					continue
				}
				id, idErr := ParseWireID(format, val, "option.old-oid", pktline.DirectionRead, ServiceReceivePack, ProtocolV0, true, "proc-receive", 0)
				if idErr != nil {
					if protoErrReason == "" {
						protoErrReason = idErr.Error()
					}
					continue
				}
				dest.OldOID = id
				dest.HasOldOID = true
			case "new-oid":
				if !hasVal {
					if protoErrReason == "" {
						protoErrReason = "proc-receive option new-oid missing value"
					}
					continue
				}
				id, idErr := ParseWireID(format, val, "option.new-oid", pktline.DirectionRead, ServiceReceivePack, ProtocolV0, true, "proc-receive", 0)
				if idErr != nil {
					if protoErrReason == "" {
						protoErrReason = idErr.Error()
					}
					continue
				}
				dest.NewOID = id
				dest.HasNewOID = true
			case "forced-update":
				if hasVal {
					if protoErrReason == "" {
						protoErrReason = "proc-receive option forced-update takes no value"
					}
					continue
				}
				dest.ForcedUpdate = true
			default:
				// ignore unknown option keys without rejecting the hook exchange.
			}
			continue
		}

		rawRef, reasonPart, hasReason := strings.Cut(rest, " ")
		if head != "ok" && head != "ng" {
			if protoErrReason == "" {
				protoErrReason = fmt.Sprintf("proc-receive reported invalid status %q on %q", head, rawRef)
			}
			currentOK = false
			continue
		}
		cmdIdx, ok := indexByRef[rawRef]
		if !ok {
			if protoErrReason == "" {
				protoErrReason = fmt.Sprintf("proc-receive reported status on unselected reference %q", rawRef)
			}
			currentOK = false
			continue
		}

		if head == "ng" {
			if reported[cmdIdx] {
				if protoErrReason == "" {
					protoErrReason = fmt.Sprintf("proc-receive reported conflicting status on %q", rawRef)
				}
				currentOK = false
				continue
			}
			reported[cmdIdx] = true
			currentIdx = cmdIdx
			currentOK = false
			ngReason := "failed"
			if hasReason && reasonPart != "" {
				ngReason = reasonPart
			}
			results[cmdIdx].Outcome = TakeoverOutcomeRejected
			results[cmdIdx].Reason = ngReason
			continue
		}

		if reported[cmdIdx] {
			switch results[cmdIdx].Outcome {
			case TakeoverOutcomeRejected:
				if protoErrReason == "" {
					protoErrReason = fmt.Sprintf("proc-receive reported ok after ng on %q", rawRef)
				}
				currentOK = false
				continue
			case TakeoverOutcomeFallThrough:
				if protoErrReason == "" {
					protoErrReason = fmt.Sprintf("proc-receive reported ok after fall-through on %q", rawRef)
				}
				currentOK = false
				continue
			}
		}
		okCount[cmdIdx]++
		if okCount[cmdIdx] > 1 {
			if len(results[cmdIdx].Destinations) == 0 {
				results[cmdIdx].Destinations = append(results[cmdIdx].Destinations, TakeoverDestinationReport{})
			}
			results[cmdIdx].Destinations = append(results[cmdIdx].Destinations, TakeoverDestinationReport{})
		}
		reported[cmdIdx] = true
		currentIdx = cmdIdx
		currentOK = true
		results[cmdIdx].Outcome = TakeoverOutcomeAccepted
	}

	if protoErrReason != "" {
		return results, &PushHookRefusedError{
			Hook:     "proc-receive",
			Commands: slices.Clone(commands),
			Reason:   protoErrReason,
		}
	}

	for i := range results {
		if !reported[i] {
			return results, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: slices.Clone(commands),
				Reason:   fmt.Sprintf("proc-receive failed to report status for %q", commands[i].Ref),
			}
		}
	}
	return results, nil
}

// FormatPushCertHookEnv formats the `GIT_PUSH_CERT*` environment variables for
// receive hooks when certEv.Present is true, omitting all variables when
// certEv.Present is false and setting `GIT_PUSH_CERT_NONCE*` only when a
// challenge was issued.
func FormatPushCertHookEnv(certEv CertificateEvidence) []string {
	if !certEv.Present || !certEv.BlobID.IsSet() || certEv.BlobID.IsNull() {
		return nil
	}
	statusChar := certEv.StatusCode
	if statusChar == 0 {
		statusChar = 'N'
	}
	keyVal := cmp.Or(certEv.SignatureVerdict.KeyID, certEv.SignatureVerdict.Fingerprint)
	env := []string{
		"GIT_PUSH_CERT=" + certEv.BlobID.String(),
		"GIT_PUSH_CERT_SIGNER=" + certEv.SignatureVerdict.Signer,
		"GIT_PUSH_CERT_KEY=" + keyVal,
		fmt.Sprintf("GIT_PUSH_CERT_STATUS=%c", statusChar),
	}
	if certEv.Nonce.ChallengeAdvertised && certEv.Nonce.IssuedNonce != "" {
		env = append(env,
			"GIT_PUSH_CERT_NONCE="+certEv.Nonce.HookChallengeNonce,
			"GIT_PUSH_CERT_NONCE_STATUS="+certEv.Nonce.Status.String(),
		)
		if certEv.Nonce.Status == NonceSlop {
			env = append(env, fmt.Sprintf("GIT_PUSH_CERT_NONCE_SLOP=%d", certEv.Nonce.SignedAgeSeconds))
		}
	}
	return env
}

// FormatPushOptionsHookEnv formats `GIT_PUSH_OPTION_COUNT` and numbered
// `GIT_PUSH_OPTION_<n>` environment variables when pushOptionsNegotiated is
// true (including `GIT_PUSH_OPTION_COUNT=0`), returning nil when not
// negotiated.
func FormatPushOptionsHookEnv(pushOptionsNegotiated bool, pushOptions []string) []string {
	if !pushOptionsNegotiated {
		return nil
	}
	env := make([]string, 0, 1+len(pushOptions))
	env = append(env, fmt.Sprintf("GIT_PUSH_OPTION_COUNT=%d", len(pushOptions)))
	for i, opt := range pushOptions {
		env = append(env, fmt.Sprintf("GIT_PUSH_OPTION_%d=%s", i, opt))
	}
	return env
}

// FormatReceiveHookStdin formats `<old-oid> <new-oid> <resolved-ref>\n` lines
// for `pre-receive` and `post-receive` hook standard input.
func FormatReceiveHookStdin(commands []PushCommand) []byte {
	var b bytes.Buffer
	for _, cmd := range commands {
		b.WriteString(cmd.Old.String())
		b.WriteByte(' ')
		b.WriteString(cmd.New.String())
		b.WriteByte(' ')
		b.WriteString(cmd.Ref.String())
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// FormatGitQuarantineEnv formats `GIT_OBJECT_DIRECTORY`, `GIT_QUARANTINE_PATH`,
// and `GIT_ALTERNATE_OBJECT_DIRECTORIES` for a pre-publication Git quarantine
// directory over mainObjectDir and alternates.
func FormatGitQuarantineEnv(quarantineObjectDir, mainObjectDir string, alternates []string, pathListSeparator rune) []string {
	sep := string(cmp.Or(pathListSeparator, ':'))
	alts := make([]string, 0, 1+len(alternates))
	if mainObjectDir != "" {
		alts = append(alts, mainObjectDir)
	}
	for _, a := range alternates {
		if a != "" {
			alts = append(alts, a)
		}
	}
	return []string{
		"GIT_OBJECT_DIRECTORY=" + quarantineObjectDir,
		"GIT_QUARANTINE_PATH=" + quarantineObjectDir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + strings.Join(alts, sep),
	}
}

// Band2WriterFunc emits client-visible informational messages on sideband
// channel 2 when negotiated by the push conversation.
type Band2WriterFunc func(msg []byte)

// WriteBand2 invokes f(msg) when f is non-nil and msg is non-empty.
func (f Band2WriterFunc) WriteBand2(msg []byte) {
	if f == nil || len(msg) == 0 {
		return
	}
	f(msg)
}

// HookAuxiliaryCloseFunc releases a materialized hook object-directory view.
type HookAuxiliaryCloseFunc func() error

// Close invokes f(), returning nil when f is nil.
func (f HookAuxiliaryCloseFunc) Close() error {
	if f == nil {
		return nil
	}
	return f()
}

// HookObjectView describes an object-directory environment materialized for an
// external receive hook (`pre-receive`, `update`, `proc-receive`,
// `post-receive`, or `post-update`).
type HookObjectView struct {
	Env   []string
	Dir   string
	Close HookAuxiliaryCloseFunc
}

// QuarantineDirectoryMaterializer materializes a private Git-readable object
// directory environment for external pre-publication or post-publication
// receive hooks without coupling Tier 1 `transport` to filesystem layout
// bricks.
type QuarantineDirectoryMaterializer interface {
	MaterializeHookView(ctx context.Context, prePublish bool, staged object.Reader, certBlob []byte) (HookObjectView, error)
}

// QuarantineDirectoryMaterializerFunc adapts a plain function to
// [QuarantineDirectoryMaterializer].
type QuarantineDirectoryMaterializerFunc func(ctx context.Context, prePublish bool, staged object.Reader, certBlob []byte) (HookObjectView, error)

// MaterializeHookView invokes f, failing with [*PushHookRefusedError] when f is nil.
func (f QuarantineDirectoryMaterializerFunc) MaterializeHookView(ctx context.Context, prePublish bool, staged object.Reader, certBlob []byte) (HookObjectView, error) {
	if ctx == nil {
		panic("transport: nil context.Context in QuarantineDirectoryMaterializerFunc.MaterializeHookView is misuse")
	}
	if f == nil {
		return HookObjectView{}, &PushHookRefusedError{
			Hook:   "quarantine",
			Reason: "no Git-readable quarantine directory representation supplied",
		}
	}
	if err := ctx.Err(); err != nil {
		return HookObjectView{}, err
	}
	return f(ctx, prePublish, staged, certBlob)
}

// ProcReceiveOptions configures external `proc-receive` hook execution via
// [NewProcReceiveTakeover].
type ProcReceiveOptions struct {
	Program          string
	Args             []string
	BaseEnv          []string
	WorkingDir       string
	MaxStderrBytes   int
	ForwardToBand2   bool
	WireLimits       WireLimits
	Authorizer       ProgramAuthorizer
	Streamer         ProcessStreamer
	HookMaterializer QuarantineDirectoryMaterializer
}

// DefaultProcReceiveOptions returns default [ProcReceiveOptions] with standard
// [DefaultWireLimits] and a 64 KiB stderr capture cap.
func DefaultProcReceiveOptions() ProcReceiveOptions {
	return ProcReceiveOptions{
		MaxStderrBytes: 64 * 1024,
		WireLimits:     DefaultWireLimits(),
	}
}

func emitHookStderr(raw []byte, maxBytes int, hookName string, events EventSink, band2 Band2WriterFunc) string {
	if len(raw) == 0 {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = 64 * 1024
	}
	capped := raw
	if len(capped) > maxBytes {
		capped = capped[:maxBytes]
	}
	pos := 0
	for pos < len(raw) {
		nl := bytes.IndexByte(raw[pos:], '\n')
		var chunk []byte
		if nl >= 0 {
			chunk = bytes.Clone(raw[pos : pos+nl+1])
			pos += nl + 1
		} else {
			chunk = bytes.Clone(raw[pos:])
			pos = len(raw)
		}
		emitEvent(events, Event{
			Kind:    EventProgramMessage,
			Service: ServiceReceivePack,
			Carrier: "hook",
			Phase:   hookName,
			Message: chunk,
		})
		band2.WriteBand2(chunk)
	}
	return strings.TrimSuffix(string(capped), "\n")
}

func startReceiveHookProcess(
	ctx context.Context,
	hookName string,
	cmds []PushCommand,
	req ProcessRequest,
	auth ProgramAuthorizer,
	streamer ProcessStreamer,
) (RunningProcess, error) {
	proc, startFailed, err := authorizeAndStartProcess(ctx, req, auth, streamer)
	if err != nil {
		if startFailed {
			return nil, &PushHookRefusedError{
				Hook:       hookName,
				Commands:   slices.Clone(cmds),
				NotStarted: true,
				Reason:     fmt.Sprintf("failed starting %s hook: %v", hookName, err),
				Cause:      err,
			}
		}
		return nil, err
	}
	return proc, nil
}

// NewProcReceiveTakeover constructs a [PushTakeover] that executes an external
// `proc-receive` hook program under [ProgramAuthorizer] and [ProcessStreamer]
// using the version-1 pkt-line protocol.
func NewProcReceiveTakeover(opts ProcReceiveOptions) PushTakeover {
	return PushTakeoverFunc(func(ctx context.Context, req PushTakeoverRequest) ([]TakeoverCommandResult, error) {
		cmds := make([]PushCommand, len(req.Groups))
		for i, g := range req.Groups {
			cmds[i] = PushCommand{
				Old: g.Old,
				New: g.New,
				Ref: g.ResolvedName,
			}
		}
		if opts.Program == "" {
			return nil, &PushHookRefusedError{
				Hook:       "proc-receive",
				Commands:   cmds,
				NotStarted: true,
				Reason:     "cannot find hook 'proc-receive'",
			}
		}

		env := slices.Clone(opts.BaseEnv)
		workDir := opts.WorkingDir
		var closeAux HookAuxiliaryCloseFunc
		if opts.HookMaterializer != nil {
			var certBytes []byte
			if req.Certificate.Present {
				certBytes = req.Certificate.Certificate.WireBytes()
			}
			view, mErr := opts.HookMaterializer.MaterializeHookView(ctx, false, req.Objects, certBytes)
			if mErr != nil {
				var phr *PushHookRefusedError
				if errors.As(mErr, &phr) && phr != nil {
					cp := *phr
					cp.NotStarted = true
					return nil, &cp
				}
				return nil, &PushHookRefusedError{
					Hook:       "proc-receive",
					Commands:   cmds,
					NotStarted: true,
					Reason:     "failed materializing object view for proc-receive hook",
					Cause:      mErr,
				}
			}
			closeAux = view.Close
			env = append(env, view.Env...)
			if workDir == "" && view.Dir != "" {
				workDir = view.Dir
			}
		}
		defer func() {
			_ = closeAux.Close()
		}()

		env = append(env, FormatPushCertHookEnv(req.Certificate)...)
		env = append(env, FormatPushOptionsHookEnv(req.PushOptionsNegotiated, req.PushOptions)...)

		proc, err := startReceiveHookProcess(ctx, "proc-receive", cmds, ProcessRequest{
			Program:    opts.Program,
			Args:       slices.Clone(opts.Args),
			Env:        env,
			WorkingDir: workDir,
			Role:       "proc-receive",
		}, opts.Authorizer, opts.Streamer)
		if err != nil {
			return nil, err
		}
		defer func() { _ = proc.Close() }()

		lim := opts.WireLimits
		if lim == (WireLimits{}) {
			lim = DefaultWireLimits()
		}
		results, exchErr := RunProcReceiveExchange(
			ctx,
			proc.Stdout(),
			proc.Stdin(),
			func() error {
				if in := proc.Stdin(); in != nil {
					return in.Close()
				}
				return nil
			},
			req.Format,
			req.Atomic,
			req.PushOptionsNegotiated,
			req.PushOptions,
			cmds,
			lim,
		)
		if in := proc.Stdin(); in != nil {
			_ = in.Close()
		}
		if out := proc.Stdout(); out != nil {
			_ = out.Close()
		}
		exitCode, waitErr, timedOut := waitProcessBounded(ctx, proc, lim.IdleTimeout)
		var b2 Band2WriterFunc
		if opts.ForwardToBand2 {
			b2 = req.SendBand2
		}
		stderrOut := emitHookStderr(proc.Stderr(), opts.MaxStderrBytes, "proc-receive", req.Events, b2)

		if timedOut {
			return results, &PushHookRefusedError{
				Hook:     "proc-receive",
				Commands: cmds,
				Output:   stderrOut,
				Reason:   "proc-receive hook timed out",
			}
		}
		if exchErr != nil {
			if ctx.Err() != nil && (errors.Is(exchErr, context.Canceled) || errors.Is(exchErr, context.DeadlineExceeded)) {
				return results, ctx.Err()
			}
			var phr *PushHookRefusedError
			if errors.As(exchErr, &phr) && phr != nil {
				cp := *phr
				cp.Output = stderrOut
				if waitErr == nil || exitCode != 0 {
					cp.ExitCode = exitCode
					cp.HasExitCode = true
				}
				return results, &cp
			}
			return results, &PushHookRefusedError{
				Hook:        "proc-receive",
				Commands:    cmds,
				ExitCode:    exitCode,
				HasExitCode: true,
				Output:      stderrOut,
				Reason:      exchErr.Error(),
				Cause:       exchErr,
			}
		}
		if waitErr != nil || exitCode != 0 {
			if ctx.Err() != nil && waitErr != nil && (errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded)) {
				return results, ctx.Err()
			}
			return results, &PushHookRefusedError{
				Hook:        "proc-receive",
				Commands:    cmds,
				ExitCode:    exitCode,
				HasExitCode: true,
				Output:      stderrOut,
				Reason:      cmp.Or(stderrOut, fmt.Sprintf("proc-receive hook exited with code %d", exitCode)),
				Cause:       waitErr,
			}
		}
		return results, nil
	})
}
