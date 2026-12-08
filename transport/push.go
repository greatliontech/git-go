package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// PushExpectationKind distinguishes omitted remote expectations (filled from
// the `receive-pack` listing) from explicit expected absence and explicit
// expected remote object IDs.
type PushExpectationKind uint8

const (
	// PushExpectOmitted fills the expected old object ID from the remote advertisement.
	PushExpectOmitted PushExpectationKind = 0
	// PushExpectAbsent requires that the target reference does not currently exist on the remote.
	PushExpectAbsent PushExpectationKind = 1
	// PushExpectID requires that the target reference currently resolves to ExpectedID on the remote.
	PushExpectID PushExpectationKind = 2
)

// Valid reports whether k is a defined [PushExpectationKind] constant.
func (k PushExpectationKind) Valid() bool {
	return k <= PushExpectID
}

// String returns "omitted", "absent", or "id".
func (k PushExpectationKind) String() string {
	switch k {
	case PushExpectOmitted:
		return "omitted"
	case PushExpectAbsent:
		return "absent"
	case PushExpectID:
		return "id"
	default:
		return fmt.Sprintf("PushExpectationKind(%d)", k)
	}
}

// ClientPushCommand specifies one typed compare-and-swap reference update or
// deletion for [Pusher.Push], [Push], and [PushConversation].
type ClientPushCommand struct {
	Ref        reference.Name
	ExpectKind PushExpectationKind
	ExpectedID object.ID
	NewID      object.ID
	Delete     bool
}

// PushCertSignMode selects whether a push signs a `version 0.1` push
// certificate (`false`, `true`, or `if-asked`).
type PushCertSignMode uint8

const (
	// PushSignDisabled disables push-certificate signing.
	PushSignDisabled PushCertSignMode = 0
	// PushSignRequired requires a signed push certificate and fails if the server does not advertise push-cert.
	PushSignRequired PushCertSignMode = 1
	// PushSignIfAsked signs a push certificate when the server advertises a push-cert nonce.
	PushSignIfAsked PushCertSignMode = 2
)

// Valid reports whether m is a defined [PushCertSignMode] constant.
func (m PushCertSignMode) Valid() bool {
	return m <= PushSignIfAsked
}

// String returns "false", "true", or "if-asked".
func (m PushCertSignMode) String() string {
	switch m {
	case PushSignDisabled:
		return "false"
	case PushSignRequired:
		return "true"
	case PushSignIfAsked:
		return "if-asked"
	default:
		return fmt.Sprintf("PushCertSignMode(%d)", m)
	}
}

// PushCertSignOptions configures client push-certificate signing for
// [PushOptions] using plain scalar fields paired with
// [DefaultPushCertSignOptions].
type PushCertSignOptions struct {
	Mode             PushCertSignMode
	Signer           signature.Signer
	SignatureFormats []signature.Format
	Pusher           string
	Pushee           opt.Val[string]
	SigningTime      time.Time
}

// DefaultPushCertSignOptions returns disabled [PushCertSignOptions].
func DefaultPushCertSignOptions() PushCertSignOptions {
	return PushCertSignOptions{
		Mode: PushSignDisabled,
	}
}

// PushOptions configures [Pusher.Push], [Push], and [PushConversation] using
// plain scalar toggles and narrow object/shallow/graph/signature capabilities
// paired with [DefaultPushOptions].
type PushOptions struct {
	Format                  object.Format
	Objects                 object.Reader
	Shallow                 shallow.Source
	GraphAccelerator        revision.GraphAccelerator
	ReachabilityAccelerator revision.ObjectReachabilityAccelerator
	Commands                []ClientPushCommand
	Atomic                  bool
	DryRun                  bool
	PushOptions             []string
	Quiet                   bool
	ThinPack                bool
	OFSDelta                bool
	DisableBitmaps          bool
	WriteOptions            pack.WriteOptions
	Negotiate               bool
	Negotiator              NegotiatorFactory
	MaxUnproductiveHaves    int
	NegotiationTips         []NamedTip
	UnconditionalTips       []object.ID
	Cert                    PushCertSignOptions
	WebDAV                  StaticWebDAVPushOptions
	Helper                  HelperPushOptions
	Wire                    WireLimits
	Events                  EventSink
}

// DefaultPushOptions returns standard [PushOptions] (`ThinPack: true`,
// `OFSDelta: true`, unset `Negotiator` defaulting to [NegotiationConsecutive],
// `MaxUnproductiveHaves: 256`, `pack.DefaultWriteOptions()`, and
// `DefaultWireLimits()`).
func DefaultPushOptions() PushOptions {
	return PushOptions{
		ThinPack:             true,
		OFSDelta:             true,
		WriteOptions:         pack.DefaultWriteOptions(),
		MaxUnproductiveHaves: defaultMaxUnproductiveHaves,
		Cert:                 DefaultPushCertSignOptions(),
		WebDAV:               DefaultStaticWebDAVPushOptions(),
		Helper:               DefaultHelperPushOptions(),
		Wire:                 DefaultWireLimits(),
	}
}

// PushCommandResult records the outcome of one [ClientPushCommand] in
// [PushResult].
type PushCommandResult struct {
	Command            ClientPushCommand
	EffectiveOldID     object.ID
	Unchanged          bool
	Sent               bool
	State              CommandExecutionState
	Reason             string
	ActualDestinations []TakeoverDestinationReport
}

// PushResult holds the remote listing, sent wire commands, unpack status,
// per-command outcomes, report-status-v2 destination metadata, and optional
// common-object negotiation diagnostics of a [Push] operation.
type PushResult struct {
	Mode                ClientTransferMode
	HelperMode          HelperCommandMode
	Version             ProtocolVersion
	HasVersion          bool
	Format              object.Format
	Listing             ListResult
	SentCommands        []PushCommand
	Certified           bool
	AdvertisedNonce     string
	UnpackStatus        string
	ReportStatusV2      bool
	Commands            []PushCommandResult
	PackObjectsSent     int
	PackBytesSent       int64
	NegotiatedCommonIDs []object.ID
	NegotiationErr      error
}

func preflightPushOptions(peerFmt object.Format, opts PushOptions) (object.Format, error) {
	// 1. Format mismatch FIRST!
	var resolvedFmt object.Format
	if opts.Objects != nil {
		storageFmt, compatFmt, isTrans := detectStorageAndCompatFormat(opts.Objects)
		if storageFmt.Valid() {
			resolvedFmt = storageFmt
		}
		if opts.Format.Valid() && isTrans && opts.Format == compatFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: storageFmt, Actual: opts.Format}
		}
	}
	if peerFmt.Valid() {
		if resolvedFmt.Valid() && peerFmt != resolvedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: peerFmt}
		}
		resolvedFmt = peerFmt
	}
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  "Format",
				Value:  fmt.Sprintf("%v", opts.Format),
				Reason: "invalid object format",
			}
		}
		if resolvedFmt.Valid() && opts.Format != resolvedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: opts.Format}
		}
		resolvedFmt = opts.Format
	}

	seenRefs := make(map[reference.Name]bool, len(opts.Commands))
	hasNonDelete := false
	for i, cmd := range opts.Commands {
		if cmd.Ref.IsZero() {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  fmt.Sprintf("Commands[%d].Ref", i),
				Reason: "empty destination reference name",
			}
		}
		if _, nErr := reference.NewName(cmd.Ref.String()); nErr != nil {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  fmt.Sprintf("Commands[%d].Ref", i),
				Value:  cmd.Ref.String(),
				Reason: "invalid wire reference name",
				Cause:  nErr,
			}
		}
		if seenRefs[cmd.Ref] {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  fmt.Sprintf("Commands[%d].Ref", i),
				Value:  cmd.Ref.String(),
				Reason: "repeated push destination reference",
			}
		}
		seenRefs[cmd.Ref] = true

		if !cmd.ExpectKind.Valid() {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  fmt.Sprintf("Commands[%d].ExpectKind", i),
				Value:  cmd.ExpectKind.String(),
				Reason: "unknown PushExpectationKind",
			}
		}
		if cmd.ExpectKind == PushExpectID {
			if !cmd.ExpectedID.IsSet() || cmd.ExpectedID.IsNull() || !cmd.ExpectedID.Format().Valid() {
				return object.FormatUnset, &InvalidClientRequestError{
					Op:     "Push",
					Field:  fmt.Sprintf("Commands[%d].ExpectedID", i),
					Value:  cmd.ExpectedID.String(),
					Reason: "PushExpectID requires a valid non-null ExpectedID",
				}
			}
			if resolvedFmt.Valid() && cmd.ExpectedID.Format() != resolvedFmt {
				return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: cmd.ExpectedID.Format(), ID: cmd.ExpectedID}
			}
			resolvedFmt = cmd.ExpectedID.Format()
		} else if cmd.ExpectedID.IsSet() && !cmd.ExpectedID.IsNull() {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  fmt.Sprintf("Commands[%d].ExpectedID", i),
				Value:  cmd.ExpectedID.String(),
				Reason: "ExpectedID must be unset unless ExpectKind is PushExpectID",
			}
		}

		if cmd.Delete {
			if cmd.NewID.IsSet() && !cmd.NewID.IsNull() {
				return object.FormatUnset, &InvalidClientRequestError{
					Op:     "Push",
					Field:  fmt.Sprintf("Commands[%d].NewID", i),
					Value:  cmd.NewID.String(),
					Reason: "Delete command must not carry a non-null NewID",
				}
			}
		} else {
			hasNonDelete = true
			if !cmd.NewID.IsSet() || cmd.NewID.IsNull() || !cmd.NewID.Format().Valid() {
				return object.FormatUnset, &InvalidClientRequestError{
					Op:     "Push",
					Field:  fmt.Sprintf("Commands[%d].NewID", i),
					Value:  cmd.NewID.String(),
					Reason: "non-delete command requires a valid non-null NewID",
				}
			}
			if resolvedFmt.Valid() && cmd.NewID.Format() != resolvedFmt {
				return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: cmd.NewID.Format(), ID: cmd.NewID}
			}
			resolvedFmt = cmd.NewID.Format()
		}
	}

	for i, tip := range opts.NegotiationTips {
		if !tip.ID.IsSet() || tip.ID.IsNull() || !tip.ID.Format().Valid() {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  fmt.Sprintf("NegotiationTips[%d].ID", i),
				Value:  tip.ID.String(),
				Reason: "invalid NegotiationTips ID",
			}
		}
		if resolvedFmt.Valid() && tip.ID.Format() != resolvedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: tip.ID.Format(), ID: tip.ID}
		}
		resolvedFmt = tip.ID.Format()
	}
	for i, uid := range opts.UnconditionalTips {
		if !uid.IsSet() || uid.IsNull() || !uid.Format().Valid() {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  fmt.Sprintf("UnconditionalTips[%d]", i),
				Value:  uid.String(),
				Reason: "invalid UnconditionalTips ID",
			}
		}
		if resolvedFmt.Valid() && uid.Format() != resolvedFmt {
			return object.FormatUnset, &object.FormatMismatchError{Expected: resolvedFmt, Actual: uid.Format(), ID: uid}
		}
		resolvedFmt = uid.Format()
	}

	if hasNonDelete && opts.Objects == nil {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Push",
			Field:  "Objects",
			Reason: "non-deletion Push requires a non-nil object.Reader",
		}
	}
	if err := validateNegotiationOptions("Push", opts.Negotiator, opts.MaxUnproductiveHaves); err != nil {
		return object.FormatUnset, err
	}
	if opts.WebDAV.LockTimeout < 0 {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Push",
			Field:  "WebDAV.LockTimeout",
			Value:  opts.WebDAV.LockTimeout.String(),
			Reason: "WebDAV.LockTimeout must be non-negative",
		}
	}
	if opts.WebDAV.LockRefreshThreshold < 0 {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Push",
			Field:  "WebDAV.LockRefreshThreshold",
			Value:  opts.WebDAV.LockRefreshThreshold.String(),
			Reason: "WebDAV.LockRefreshThreshold must be non-negative",
		}
	}
	for i, po := range opts.PushOptions {
		if strings.ContainsAny(po, "\x00\n") {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  fmt.Sprintf("PushOptions[%d]", i),
				Value:  po,
				Reason: "push-option must not contain NUL or LF",
			}
		}
	}
	if !opts.Cert.Mode.Valid() {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Push",
			Field:  "Cert.Mode",
			Value:  opts.Cert.Mode.String(),
			Reason: "unknown PushCertSignMode",
		}
	}
	if opts.Cert.Mode != PushSignDisabled {
		if opts.Cert.Signer == nil {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  "Cert.Signer",
				Reason: "push-certificate signing requires a non-nil signature.Signer",
			}
		}
		if fn, ok := opts.Cert.Signer.(signature.SignerFunc); ok && fn == nil {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  "Cert.Signer",
				Reason: "typed-nil SignerFunc",
			}
		}
		if opts.Cert.Pusher == "" || strings.ContainsAny(opts.Cert.Pusher, "\x00\n") {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  "Cert.Pusher",
				Value:  opts.Cert.Pusher,
				Reason: "Cert.Pusher must be non-empty without NUL or LF",
			}
		}
		if opts.Cert.SigningTime.IsZero() {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  "Cert.SigningTime",
				Reason: "Cert.SigningTime is required when push-certificate signing is enabled",
			}
		}
		if rawPushee, ok := opts.Cert.Pushee.Get(); ok && strings.ContainsAny(rawPushee, "\x00\n") {
			return object.FormatUnset, &InvalidClientRequestError{
				Op:     "Push",
				Field:  "Cert.Pushee",
				Reason: "Cert.Pushee must not contain NUL or LF",
			}
		}
	}
	if err := ValidateWireLimits(opts.Wire, pktline.DirectionWrite, ServiceReceivePack, opt.Of(ProtocolV0), "preflight"); err != nil {
		return object.FormatUnset, &InvalidClientRequestError{
			Op:     "Push",
			Field:  "Wire",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	return resolvedFmt, nil
}

// Push opens a one-shot client [Peer] to `rawAddress` and executes
// compare-and-swap [PushOptions] without modifying any local object, reference,
// history, shallow boundary, configuration, or worktree.
func Push(ctx context.Context, rawAddress string, dialOpts DialOptions, pushOpts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Push is misuse")
	}
	if _, err := preflightPushOptions(dialOpts.Format, pushOpts); err != nil {
		return PushResult{}, err
	}
	peer, err := Dial(ctx, rawAddress, dialOpts)
	if err != nil {
		return PushResult{}, err
	}
	defer func() { _ = peer.Close() }()
	return peer.Push(ctx, pushOpts)
}

// PushConversation executes [PushOptions] over an already-open `receive-pack`
// [Conversation] without closing `conv`.
func PushConversation(ctx context.Context, conv Conversation, pushOpts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in PushConversation is misuse")
	}
	resolvedFmt, err := preflightPushOptions(object.FormatUnset, pushOpts)
	if err != nil {
		return PushResult{}, err
	}
	if conv == nil {
		return PushResult{}, &InvalidClientRequestError{
			Op:     "PushConversation",
			Field:  "Conversation",
			Reason: "nil Conversation",
		}
	}
	if err := ctx.Err(); err != nil {
		return PushResult{}, err
	}
	res, err := executeProtocolPushOverConv(ctx, conv, nil, conv.Metadata().Destination, resolvedFmt, pushOpts, pushOpts.Wire)
	if err != nil {
		emitRemoteErrorIfPresent(pushOpts.Events, ServiceReceivePack, "push", err)
	}
	return res, err
}

func (p *remotePeer) Push(ctx context.Context, pushOpts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Peer.Push is misuse")
	}
	p.mu.Lock()
	peerFmt := p.format
	rawDest := p.addr.Raw()
	p.mu.Unlock()

	resolvedFmt, err := preflightPushOptions(peerFmt, pushOpts)
	if err != nil {
		return PushResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return PushResult{}, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	wireLim := pushOpts.Wire
	if pushOpts.Events == nil && p.dialOpts.Events != nil {
		pushOpts.Events = p.dialOpts.Events
	}

	// Optional v2 `wait-for-done` common-object negotiation!
	var negCommon []object.ID
	var negErr error
	hasNonDelete := false
	for _, c := range pushOpts.Commands {
		if !c.Delete {
			hasNonDelete = true
			break
		}
	}
	if pushOpts.Negotiate && hasNonDelete {
		negCommon, negErr = p.negotiatePushCommonLocked(ctx, resolvedFmt, pushOpts, wireLim)
		if negErr != nil && ctx.Err() != nil {
			return PushResult{NegotiationErr: negErr}, ctx.Err()
		}
	}

	if p.helper != nil && p.helperSvc == ServiceReceivePack {
		hlp := p.helper
		p.helper = nil
		p.helperSvc = ""
		res, hErr := p.executePushHelperLocked(ctx, hlp, resolvedFmt, pushOpts)
		if hErr != nil {
			emitRemoteErrorIfPresent(pushOpts.Events, ServiceReceivePack, "push", hErr)
		} else if res.Format.Valid() && !p.format.Valid() {
			p.format = res.Format
		}
		res.NegotiatedCommonIDs = slices.Clone(negCommon)
		res.NegotiationErr = negErr
		return res, hErr
	}

	conv, err := p.openConversationLocked(ctx, ServiceReceivePack, p.dialOpts.OfferedVersion, pushOpts.Events)
	if err != nil {
		if res, handled, hErr := p.tryPushHelperLocked(ctx, err, resolvedFmt, pushOpts); handled {
			if hErr != nil {
				emitRemoteErrorIfPresent(pushOpts.Events, ServiceReceivePack, "push", hErr)
			} else if res.Format.Valid() && !p.format.Valid() {
				p.format = res.Format
			}
			res.NegotiatedCommonIDs = slices.Clone(negCommon)
			res.NegotiationErr = negErr
			return res, hErr
		}
		if res, handled, sErr := p.tryPushStaticLocked(ctx, err, resolvedFmt, pushOpts); handled {
			if sErr != nil {
				emitRemoteErrorIfPresent(pushOpts.Events, ServiceReceivePack, "push", sErr)
			} else if res.Format.Valid() && !p.format.Valid() {
				p.format = res.Format
			}
			return res, sErr
		}
		emitRemoteErrorIfPresent(pushOpts.Events, ServiceReceivePack, "open", err)
		return PushResult{NegotiatedCommonIDs: negCommon, NegotiationErr: negErr}, err
	}
	defer func() { _ = conv.Close() }()

	res, err := executeProtocolPushOverConv(ctx, conv, negCommon, rawDest, resolvedFmt, pushOpts, wireLim)
	if err != nil {
		emitRemoteErrorIfPresent(pushOpts.Events, ServiceReceivePack, "push", err)
	}
	res.NegotiatedCommonIDs = slices.Clone(negCommon)
	res.NegotiationErr = negErr
	if res.Format.Valid() && !p.format.Valid() {
		p.format = res.Format
	}
	return res, err
}

func (p *remotePeer) negotiatePushCommonLocked(
	ctx context.Context,
	expectedFmt object.Format,
	opts PushOptions,
	wireLim WireLimits,
) ([]object.ID, error) {
	noFetchCtx := promisor.WithoutFetch(ctx)
	conv, err := p.openConversationLocked(ctx, ServiceUploadPack, ProtocolV2, opts.Events)
	if err != nil {
		if hErr, handled := rejectHelperPushNegotiate(err); handled {
			return nil, hErr
		}
		if sfb, ok := extractStaticFallback(err); ok {
			_ = sfb.Close()
		}
		return nil, err
	}
	defer func() { _ = conv.Close() }()

	sess, err := openV2UploadSessionFromConv(ctx, conv, expectedFmt, wireLim)
	if err != nil {
		return nil, err
	}
	if sess.pw != nil && conv.Kind() == ConversationStream {
		defer func() { _ = sess.pw.WriteFlush(context.Background()) }()
	}
	fetchFeats := V2FeatureSet(sess.adv.Capabilities, "fetch")
	if !sess.adv.Capabilities.Has("fetch") || !fetchFeats["wait-for-done"] {
		return nil, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "push-negotiate",
			Feature:    "wait-for-done",
			Advertised: sess.adv.Capabilities,
			Reason:     "upload-pack does not advertise fetch=wait-for-done",
		}
	}

	walkObjs := wrapReaderWithAccelerators(opts.Objects, opts.GraphAccelerator, opts.ReachabilityAccelerator, nil)
	if opts.Shallow != nil {
		if sb, sErr := opts.Shallow.ShallowBoundary(noFetchCtx); sErr == nil && len(sb) > 0 {
			walkObjs = shallow.WithBoundaries(walkObjs, sb)
		}
	}

	tips := opts.NegotiationTips
	if len(tips) == 0 {
		for _, c := range opts.Commands {
			if !c.Delete && c.NewID.IsSet() && !c.NewID.IsNull() {
				tips = append(tips, NamedTip{Name: c.Ref, ID: c.NewID})
			}
		}
	}
	uncondIDs, uncondCommits, uErr := validateAndDedupeUnconditionalTips(noFetchCtx, walkObjs, opts.UnconditionalTips)
	if uErr != nil {
		return nil, uErr
	}
	neg, _, nErr := buildSeededClientNegotiator(noFetchCtx, "Push", opts.Negotiator, false, false, walkObjs, nil, tips, nil)
	if nErr != nil {
		return nil, nErr
	}
	for _, ucm := range uncondCommits {
		if err := neg.RecordHaveSent(noFetchCtx, ucm); err != nil {
			return nil, err
		}
	}

	var commonReplay []object.ID
	commonSet := make(map[object.ID]bool)
	roundAllowance := initialHaveBatchSize
	unproductive := 0
	seenAck := false

	for round := 0; ; round++ {
		var roundHaves []object.ID
		roundSet := make(map[object.ID]bool)
		for _, cid := range commonReplay {
			if !roundSet[cid] {
				roundSet[cid] = true
				roundHaves = append(roundHaves, cid)
			}
		}
		for _, uid := range uncondIDs {
			if !roundSet[uid] {
				roundSet[uid] = true
				roundHaves = append(roundHaves, uid)
			}
		}
		negExhausted := false
		algoAdded := 0
		for algoAdded < roundAllowance {
			if seenAck && opts.MaxUnproductiveHaves > 0 && unproductive >= opts.MaxUnproductiveHaves {
				break
			}
			hid, ok, err := neg.Next(noFetchCtx)
			if err != nil {
				return commonReplay, err
			}
			if !ok {
				negExhausted = true
				break
			}
			algoAdded++
			unproductive++
			if !roundSet[hid] {
				roundSet[hid] = true
				roundHaves = append(roundHaves, hid)
			}
		}
		if algoAdded == 0 && (round > 0 || len(uncondIDs) == 0) {
			break
		}

		v2Args := V2FetchArgs{
			Haves:       roundHaves,
			WaitForDone: true,
			Done:        false,
		}
		rawArgs, encErr := EncodeV2FetchArgs(sess.format, v2Args, sess.adv.Capabilities)
		if encErr != nil {
			return commonReplay, encErr
		}
		cmdReq := V2CommandRequest{
			Command: "fetch",
			Format:  sess.format,
			Args:    rawArgs,
		}
		resp, roundCloser, rErr := sendAndOpenV2FetchRound(ctx, sess, sess.format, cmdReq, v2Args, opts.Events, wireLim)
		if roundCloser != nil {
			_ = roundCloser.Close()
		}
		if rErr != nil {
			return commonReplay, rErr
		}
		if resp.HasAcknowledgments {
			for _, ackID := range resp.Acknowledgments.ACKs {
				wasCommon, validAck, aErr := neg.Ack(noFetchCtx, ackID)
				if aErr != nil {
					return commonReplay, aErr
				}
				if !validAck && !slices.Contains(uncondIDs, ackID) {
					return commonReplay, &ProtocolError{
						Service:    ServiceUploadPack,
						Version:    ProtocolV2,
						HasVersion: true,
						Phase:      "push-negotiate",
						Direction:  pktline.DirectionRead,
						Field:      "ACK",
						Reason:     fmt.Sprintf("unexpected ACK %s in wait-for-done", ackID),
					}
				}
				if !wasCommon && !commonSet[ackID] {
					unproductive = 0
				}
				seenAck = true
				if !commonSet[ackID] {
					commonSet[ackID] = true
					commonReplay = append(commonReplay, ackID)
				}
			}
		}
		if negExhausted || algoAdded == 0 || (seenAck && opts.MaxUnproductiveHaves > 0 && unproductive >= opts.MaxUnproductiveHaves) {
			break
		}
		roundAllowance = nextHaveBatchSize(true, roundAllowance)
	}
	return commonReplay, nil
}

func executeProtocolPushOverConv(
	ctx context.Context,
	conv Conversation,
	negotiatedCommon []object.ID,
	rawDest string,
	expectedFmt object.Format,
	opts PushOptions,
	wireLim WireLimits,
) (res PushResult, retErr error) {
	noFetchCtx := promisor.WithoutFetch(ctx)
	res.Mode = TransferModeProtocol

	isStateless := conv.Kind() == ConversationStateless
	var adv V0Advertisement
	var pr *pktline.Reader
	var pw *pktline.Writer
	var streamW io.Writer

	if isStateless {
		advR := conv.Advertisement()
		if advR == nil {
			return res, NewCarrierFailureError("stateless", ConversationStateless, "advertisement", rawDest, "nil stateless advertisement reader", nil)
		}
		advRd, err := NewProtocolReader(advR, ServiceReceivePack, opt.Unset[ProtocolVersion](), "advertisement", wireLim)
		if err != nil {
			return res, err
		}
		ver, err := DiscoverVersion(ctx, advRd, ServiceReceivePack, wireLim)
		if err != nil {
			return res, err
		}
		if ver == ProtocolV2 {
			return res, &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    ver,
				HasVersion: true,
				Phase:      "advertisement",
				Direction:  pktline.DirectionRead,
				Reason:     "receive-pack supports only protocol versions 0 and 1",
			}
		}
		adv, err = ReadV0Advertisement(ctx, advRd, ServiceReceivePack, ver, expectedFmt, wireLim)
		if err != nil {
			return res, err
		}
	} else {
		streamR := conv.Reader()
		streamW = conv.Writer()
		if streamR == nil || streamW == nil {
			return res, NewCarrierFailureError("stream", ConversationStream, "advertisement", rawDest, "nil stream reader or writer", nil)
		}
		var err error
		pr, err = NewProtocolReader(streamR, ServiceReceivePack, opt.Unset[ProtocolVersion](), "advertisement", wireLim)
		if err != nil {
			return res, err
		}
		pw, err = NewProtocolWriter(streamW, ServiceReceivePack, opt.Unset[ProtocolVersion](), "commands", wireLim)
		if err != nil {
			return res, err
		}
		ver, err := DiscoverVersion(ctx, pr, ServiceReceivePack, wireLim)
		if err != nil {
			return res, err
		}
		if ver == ProtocolV2 {
			return res, &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    ver,
				HasVersion: true,
				Phase:      "advertisement",
				Direction:  pktline.DirectionRead,
				Reason:     "receive-pack supports only protocol versions 0 and 1",
			}
		}
		adv, err = ReadV0Advertisement(ctx, pr, ServiceReceivePack, ver, expectedFmt, wireLim)
		if err != nil {
			return res, err
		}
	}

	format := adv.Format
	res.Format = format
	res.Version = adv.Version
	res.HasVersion = true
	if listRes, lErr := buildV0ListResult(adv, DefaultListRefsOptions()); lErr == nil {
		listRes.Service = ServiceReceivePack
		res.Listing = listRes
	}
	nullID, _ := format.NullID()
	caps := adv.Capabilities

	abortStreamCleanly := func() {
		if !isStateless && pw != nil {
			_ = pw.WriteFlush(ctx)
		}
	}

	// 1. Compare EVERY explicit expectation against the listing BEFORE noop
	// classification and BEFORE sending any command/option/certificate/pack!
	listedByName := make(map[reference.Name]object.ID, len(adv.Refs))
	for _, r := range adv.Refs {
		listedByName[r.Name] = r.ID
	}

	res.Commands = make([]PushCommandResult, len(opts.Commands))
	var mismatches []ExpectationConflict
	for i, cmd := range opts.Commands {
		obsID, obsPresent := listedByName[cmd.Ref]
		switch cmd.ExpectKind {
		case PushExpectAbsent:
			if obsPresent {
				mismatches = append(mismatches, ExpectationConflict{
					Ref:             cmd.Ref,
					ExpectedPresent: false,
					ObservedPresent: true,
					ObservedID:      obsID,
				})
			}
		case PushExpectID:
			if !obsPresent || obsID != cmd.ExpectedID {
				mismatches = append(mismatches, ExpectationConflict{
					Ref:             cmd.Ref,
					ExpectedPresent: true,
					ExpectedID:      cmd.ExpectedID,
					ObservedPresent: obsPresent,
					ObservedID:      obsID,
				})
			}
		}
		effOld := nullID
		switch cmd.ExpectKind {
		case PushExpectID:
			effOld = cmd.ExpectedID
		case PushExpectAbsent:
			effOld = nullID
		case PushExpectOmitted:
			if obsPresent {
				effOld = obsID
			}
		}
		res.Commands[i] = PushCommandResult{
			Command:        cmd,
			EffectiveOldID: effOld,
		}
	}
	if len(mismatches) > 0 {
		abortStreamCleanly()
		return res, &ExpectationMismatchError{
			Service:    ServiceReceivePack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "expectation",
			Mismatches: mismatches,
			Reason:     "remote reference value does not match explicit expectation",
		}
	}

	// 2. Classify unchanged commands!
	var wireCmds []PushCommand
	var wireCmdIndices []int
	hasDelete := false
	hasNonDelete := false
	for i, cmd := range opts.Commands {
		obsID, obsPresent := listedByName[cmd.Ref]
		targetID := cmd.NewID
		if cmd.Delete {
			targetID = nullID
		}
		if (cmd.Delete && !obsPresent) || (!cmd.Delete && obsPresent && obsID == targetID) {
			res.Commands[i].Unchanged = true
			res.Commands[i].State = CommandStateAppliedOrdinary
			continue
		}
		res.Commands[i].Sent = true
		wireCmds = append(wireCmds, PushCommand{
			Old: res.Commands[i].EffectiveOldID,
			New: targetID,
			Ref: cmd.Ref,
		})
		wireCmdIndices = append(wireCmdIndices, i)
		if cmd.Delete {
			hasDelete = true
		} else {
			hasNonDelete = true
		}
	}

	// Empty effective push -> end cleanly with flush!
	if len(wireCmds) == 0 {
		abortStreamCleanly()
		return res, nil
	}

	// 3. Feature gates!
	useReportV2 := caps.Has("report-status-v2")
	useReportV1 := !useReportV2 && caps.Has("report-status")
	if !useReportV2 && !useReportV1 {
		abortStreamCleanly()
		return res, &CapabilityMissingError{
			Service:    ServiceReceivePack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "capabilities",
			Feature:    "report-status",
			Advertised: caps,
			Reason:     "server advertised neither report-status-v2 nor report-status",
		}
	}
	res.ReportStatusV2 = useReportV2
	if opts.Atomic && !caps.Has("atomic") {
		abortStreamCleanly()
		return res, &CapabilityMissingError{
			Service:    ServiceReceivePack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "capabilities",
			Feature:    "atomic",
			Advertised: caps,
			Reason:     "server did not advertise atomic push capability",
		}
	}
	if len(opts.PushOptions) > 0 && !caps.Has("push-options") {
		abortStreamCleanly()
		return res, &CapabilityMissingError{
			Service:    ServiceReceivePack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "capabilities",
			Feature:    "push-options",
			Advertised: caps,
			Reason:     "server did not advertise push-options capability",
		}
	}
	if hasDelete && !caps.Has("delete-refs") {
		abortStreamCleanly()
		return res, &CapabilityMissingError{
			Service:    ServiceReceivePack,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "capabilities",
			Feature:    "delete-refs",
			Advertised: caps,
			Reason:     "server did not advertise delete-refs capability",
		}
	}

	advNonce, hasNonce := caps.Value("push-cert")
	if hasNonce {
		res.AdvertisedNonce = advNonce
	}
	signCert := false
	switch opts.Cert.Mode {
	case PushSignRequired:
		if !hasNonce {
			abortStreamCleanly()
			return res, &CapabilityMissingError{
				Service:    ServiceReceivePack,
				Version:    adv.Version,
				HasVersion: true,
				Phase:      "capabilities",
				Feature:    "push-cert",
				Advertised: caps,
				Reason:     "server did not advertise push-cert=<nonce>",
			}
		}
		if nErr := ValidatePushCertNonce(advNonce, pktline.DirectionRead, ServiceReceivePack, adv.Version, "capabilities"); nErr != nil {
			abortStreamCleanly()
			return res, nErr
		}
		signCert = true
	case PushSignIfAsked:
		if hasNonce {
			if nErr := ValidatePushCertNonce(advNonce, pktline.DirectionRead, ServiceReceivePack, adv.Version, "capabilities"); nErr != nil {
				abortStreamCleanly()
				return res, nErr
			}
			signCert = true
		}
	}

	// 4. Local shallow boundary & pack closure generation!
	var localShallow []object.ID
	if opts.Shallow != nil {
		sb, sErr := opts.Shallow.ShallowBoundary(noFetchCtx)
		if sErr != nil {
			abortStreamCleanly()
			return res, sErr
		}
		localShallow = object.NormalizeIDSet(sb)
	}

	var packStream pack.WrittenPackStream
	var packEntryCount int
	if hasNonDelete {
		ps, count, pErr := openClientPushPackStream(noFetchCtx, format, adv, negotiatedCommon, localShallow, wireCmds, caps, opts)
		if pErr != nil {
			abortStreamCleanly()
			return res, pErr
		}
		packStream = ps
		packEntryCount = count
		defer func() {
			if packStream != nil {
				_ = packStream.Close()
			}
		}()
	}

	// 5. Optional push-certificate signing!
	var cert PushCertificate
	if signCert {
		pusherHeader := formatPushCertPusher(opts.Cert.Pusher, opts.Cert.SigningTime)
		pushee := ""
		hasPushee := false
		if rawPushee, ok := opts.Cert.Pushee.Get(); ok {
			if rawPushee != "" {
				pushee = urlpolicy.RedactURL(rawPushee)
				hasPushee = pushee != ""
			}
		} else if rawDest != "" {
			pushee = urlpolicy.RedactURL(rawDest)
			hasPushee = pushee != ""
		}
		payload, fErr := FormatPushCertificatePayload(
			format, pusherHeader, pushee, hasPushee, advNonce, opts.PushOptions, wireCmds, adv.Version,
		)
		if fErr != nil {
			abortStreamCleanly()
			return res, fErr
		}
		sigBytes, sErr := opts.Cert.Signer.Sign(ctx, payload)
		if sErr != nil {
			abortStreamCleanly()
			return res, sErr
		}
		var cErr error
		cert, cErr = NewPushCertificate(
			format, pusherHeader, pushee, hasPushee, advNonce, opts.PushOptions, wireCmds, sigBytes, opts.Cert.SignatureFormats, adv.Version,
		)
		if cErr != nil {
			abortStreamCleanly()
			return res, cErr
		}
		res.Certified = true
	}

	if opts.DryRun {
		abortStreamCleanly()
		return res, nil
	}

	useSideband64k := caps.Has("side-band-64k")
	var certPtr *PushCertificate
	if signCert {
		certPtr = &cert
	}
	pushReq := PushRequest{
		Format:      format,
		Shallow:     localShallow,
		PushOptions: slices.Clone(opts.PushOptions),
		Certificate: certPtr,
		Features: PushFeatures{
			ReportStatus:   useReportV1,
			ReportStatusV2: useReportV2,
			SideBand64k:    useSideband64k,
			Quiet:          opts.Quiet && caps.Has("quiet"),
			Atomic:         opts.Atomic,
			OFSDelta:       opts.OFSDelta && caps.Has("ofs-delta"),
			PushOptions:    len(opts.PushOptions) > 0,
		},
	}
	if !signCert {
		pushReq.Commands = slices.Clone(wireCmds)
	}
	res.SentCommands = slices.Clone(wireCmds)

	markUnresolvedUncertain := func() {
		for _, cmdIdx := range wireCmdIndices {
			if res.Commands[cmdIdx].State == CommandStateNotApplied {
				res.Commands[cmdIdx].State = CommandStateOutcomeUnknown
			}
		}
	}

	// 6. Transmit push request + pack and read status report!
	var rep PushReport
	if isStateless {
		var reqBuf bytes.Buffer
		w, wErr := NewProtocolWriter(&reqBuf, ServiceReceivePack, opt.Of(adv.Version), "commands", wireLim)
		if wErr != nil {
			return res, wErr
		}
		if wErr := WritePushRequest(ctx, w, pushReq, caps, opts.Cert.SignatureFormats, adv.Version, wireLim); wErr != nil {
			return res, wErr
		}
		var packBytes []byte
		if packStream != nil {
			var pErr error
			packBytes, pErr = io.ReadAll(packStream)
			_ = packStream.Close()
			packStream = nil
			if pErr != nil {
				return res, pErr
			}
			reqBuf.Write(packBytes)
		}
		res.PackObjectsSent = packEntryCount
		res.PackBytesSent = int64(len(packBytes))

		respRC, rErr := conv.Round(ctx, NewBytesRoundRequest("push", reqBuf.Bytes(), false))
		if rErr != nil {
			markUnresolvedUncertain()
			return res, rErr
		}
		defer func() { _ = respRC.Close() }()
		repRd, pErr := NewProtocolReader(respRC, ServiceReceivePack, opt.Of(adv.Version), "report", wireLim)
		if pErr != nil {
			markUnresolvedUncertain()
			return res, pErr
		}
		var readErr error
		rep, readErr = ReadPushReport(ctx, repRd, format, useReportV2, useSideband64k, opts.Events, adv.Version, wireLim)
		if readErr != nil {
			res = applyPartialPushReportOutcomes(wireCmds, wireCmdIndices, rep, useReportV2, res)
			markUnresolvedUncertain()
			return res, readErr
		}
	} else {
		if wErr := WritePushRequest(ctx, pw, pushReq, caps, opts.Cert.SignatureFormats, adv.Version, wireLim); wErr != nil {
			markUnresolvedUncertain()
			return res, wErr
		}
		var sentPackBytes int64
		if packStream != nil {
			var sErr error
			sentPackBytes, sErr = copyPushPackToStream(streamW, packStream, rawDest)
			_ = packStream.Close()
			packStream = nil
			if sErr != nil {
				markUnresolvedUncertain()
				return res, sErr
			}
		}
		if hc, ok := conv.(HalfCloser); ok {
			_ = hc.CloseWrite()
		}
		res.PackObjectsSent = packEntryCount
		res.PackBytesSent = sentPackBytes

		var readErr error
		rep, readErr = ReadPushReport(ctx, pr, format, useReportV2, useSideband64k, opts.Events, adv.Version, wireLim)
		if readErr != nil {
			res = applyPartialPushReportOutcomes(wireCmds, wireCmdIndices, rep, useReportV2, res)
			markUnresolvedUncertain()
			return res, readErr
		}
	}

	res.UnpackStatus = rep.UnpackStatus
	return associatePushReportOutcomes(adv.Version, wireCmds, wireCmdIndices, rep, useReportV2, res)
}

func formatPushCertPusher(pusher string, signingTime time.Time) string {
	_, offsetSec := signingTime.Zone()
	sign := '+'
	if offsetSec < 0 {
		sign = '-'
		offsetSec = -offsetSec
	}
	offsetMinTotal := offsetSec / 60
	hh := offsetMinTotal / 60
	mm := offsetMinTotal % 60
	return fmt.Sprintf("%s %d %c%02d%02d", pusher, signingTime.Unix(), sign, hh, mm)
}

func copyPushPackToStream(dst io.Writer, src io.Reader, rawDest string) (int64, error) {
	var scratch [32 * 1024]byte
	var total int64
	for {
		nr, rErr := src.Read(scratch[:])
		if nr > 0 {
			nw, wErr := dst.Write(scratch[:nr])
			total += int64(nw)
			if wErr == nil && nw != nr {
				wErr = io.ErrShortWrite
			}
			if wErr != nil {
				return total, NewCarrierFailureError("stream", ConversationStream, "pack", rawDest, "failed writing push pack bytes", wErr)
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return total, nil
			}
			return total, rErr
		}
	}
}

var disabledReachabilityAccelerator revision.ObjectReachabilityAccelerator = revision.ObjectReachabilityAcceleratorFunc(
	func(context.Context, revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
		return revision.ObjectAccelerationPlan{}, false, nil
	},
)

func resolvePushReachabilityAccelerator(opts PushOptions) (readerAccel revision.ObjectReachabilityAccelerator, walkAccel revision.ObjectReachabilityAccelerator) {
	if opts.DisableBitmaps {
		return nil, disabledReachabilityAccelerator
	}
	return opts.ReachabilityAccelerator, opts.ReachabilityAccelerator
}

func openClientPushPackStream(
	noFetchCtx context.Context,
	format object.Format,
	adv V0Advertisement,
	negotiatedCommon []object.ID,
	localShallow []object.ID,
	wireCmds []PushCommand,
	caps CapabilityList,
	opts PushOptions,
) (pack.WrittenPackStream, int, error) {
	readerAccel, walkAccel := resolvePushReachabilityAccelerator(opts)
	walkObjs := wrapReaderWithAccelerators(opts.Objects, opts.GraphAccelerator, readerAccel, nil)
	if len(localShallow) > 0 {
		walkObjs = shallow.WithBoundaries(walkObjs, localShallow)
	}
	// Ensure promisor classification is active so promised cuts surface as
	// ErrPromised!
	if _, hasChecker := object.UnwrapAs[promisor.Checker](walkObjs); !hasChecker {
		if _, hasSource := object.UnwrapAs[promisor.Source](walkObjs); hasSource {
			walkObjs = promisor.NewClassifierReader(walkObjs)
		}
	}

	var starts []object.Commit
	var posRoots []revision.ExplicitRoot
	for _, cmd := range wireCmds {
		if cmd.New.IsNull() {
			continue
		}
		obj, oErr := walkObjs.Object(noFetchCtx, cmd.New)
		if oErr != nil {
			return nil, 0, oErr
		}
		if obj.Kind() == object.KindCommit {
			if cm, ok := obj.(object.Commit); ok {
				starts = append(starts, cm)
			} else if wrapped, wErr := object.NewLazyObject(cmd.New, object.KindCommit, obj, walkObjs); wErr == nil {
				starts = append(starts, wrapped.(object.Commit))
			}
		} else {
			posRoots = append(posRoots, revision.ExplicitObjectRoot(obj))
			if cm, cErr := peelObjectToCommit(noFetchCtx, obj, walkObjs); cErr == nil && cm != nil {
				starts = append(starts, cm)
			}
		}
	}

	var excludes []object.Commit
	var exRoots []revision.ExplicitRoot
	var confirmedBaseIDs []object.ID
	seenEx := make(map[object.ID]bool)
	addExclusionIfHeld := func(id object.ID) error {
		if !id.IsSet() || id.IsNull() || seenEx[id] {
			return nil
		}
		obj, oErr := walkObjs.Object(noFetchCtx, id)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				return nil
			}
			return oErr
		}
		seenEx[id] = true
		confirmedBaseIDs = append(confirmedBaseIDs, id)
		if obj.Kind() == object.KindCommit {
			if cm, ok := obj.(object.Commit); ok {
				excludes = append(excludes, cm)
			} else if wrapped, wErr := object.NewLazyObject(id, object.KindCommit, obj, walkObjs); wErr == nil {
				excludes = append(excludes, wrapped.(object.Commit))
			}
		} else {
			exRoots = append(exRoots, revision.ExplicitObjectRoot(obj).WithExcluded(true))
			if cm, cErr := peelObjectToCommit(noFetchCtx, obj, walkObjs); cErr == nil && cm != nil {
				excludes = append(excludes, cm)
			}
		}
		return nil
	}
	for _, r := range adv.Refs {
		if err := addExclusionIfHeld(r.ID); err != nil {
			return nil, 0, err
		}
		if r.HasPeeled && r.PeeledID.IsSet() {
			if err := addExclusionIfHeld(r.PeeledID); err != nil {
				return nil, 0, err
			}
		}
	}
	for _, eh := range adv.ExtraHaves {
		if err := addExclusionIfHeld(eh); err != nil {
			return nil, 0, err
		}
	}
	for _, nc := range negotiatedCommon {
		if err := addExclusionIfHeld(nc); err != nil {
			return nil, 0, err
		}
	}

	def := revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   starts,
			Excludes: excludes,
		},
		Roots: slices.Concat(posRoots, exRoots),
		Options: revision.ObjectWalkOptions{
			Exclusion:     revision.ExclusionPlain,
			MissingPolicy: revision.MissingFail,
			PathMode:      revision.ObjectPathsOptional,
			Accelerator:   walkAccel,
		},
	}
	var selectedIDs []object.ID
	walkRep, wErr := revision.WalkObjects(noFetchCtx, walkObjs, def, func(e revision.ObjectWalkEntry) error {
		selectedIDs = append(selectedIDs, e.ID)
		return nil
	})
	if wErr != nil {
		return nil, 0, wErr
	}
	if len(walkRep.PromisedCuts) > 0 {
		return nil, 0, &promisor.PromisedError{ID: walkRep.PromisedCuts[0].ID}
	}
	if len(walkRep.PromisedLeaves) > 0 {
		return nil, 0, &promisor.PromisedError{ID: walkRep.PromisedLeaves[0].ID}
	}

	wOpts := opts.WriteOptions
	if wOpts.Version == 0 {
		wOpts.Version = pack.Version2
	}
	wOpts.AllowOFSDelta = opts.OFSDelta && caps.Has("ofs-delta")
	wOpts.AllowThin = opts.ThinPack && !caps.Has("no-thin") && len(confirmedBaseIDs) > 0
	if wOpts.AllowThin {
		wOpts.ReceiverHasIDs = confirmedBaseIDs
	} else {
		wOpts.ReceiverHasIDs = nil
	}
	wOpts.MaxPackSize = 0
	packStream, pErr := pack.OpenWriter(noFetchCtx, walkObjs, selectedIDs, wOpts)
	if pErr != nil {
		return nil, 0, pErr
	}
	return packStream, len(selectedIDs), nil
}

func applyPartialPushReportOutcomes(
	wireCmds []PushCommand,
	wireCmdIndices []int,
	rep PushReport,
	reportV2 bool,
	res PushResult,
) PushResult {
	if rep.UnpackStatus != "" {
		res.UnpackStatus = rep.UnpackStatus
	}
	if len(rep.Commands) == 0 {
		return res
	}
	sentIndexByRef := make(map[reference.Name]int, len(wireCmds))
	for i, wc := range wireCmds {
		sentIndexByRef[wc.Ref] = wireCmdIndices[i]
	}
	seenOK := make(map[reference.Name]bool, len(wireCmds))
	seenNG := make(map[reference.Name]bool, len(wireCmds))
	for _, cr := range rep.Commands {
		cmdIdx, known := sentIndexByRef[cr.Ref]
		if !known {
			break
		}
		if cr.OK {
			if seenNG[cr.Ref] || (seenOK[cr.Ref] && !reportV2) {
				break
			}
			seenOK[cr.Ref] = true
			dstRef := cr.Ref
			if cr.HasOptionRef {
				dstRef = cr.OptionRef
			}
			td := TakeoverDestinationReport{
				Ref:          dstRef,
				HasRef:       true,
				OldOID:       cr.OldOID,
				HasOldOID:    cr.HasOldOID,
				NewOID:       cr.NewOID,
				HasNewOID:    cr.HasNewOID,
				ForcedUpdate: cr.ForcedUpdate,
			}
			res.Commands[cmdIdx].ActualDestinations = append(res.Commands[cmdIdx].ActualDestinations, td)
			if cr.HasOptionRef || cr.HasOldOID || cr.HasNewOID || cr.ForcedUpdate {
				res.Commands[cmdIdx].State = CommandStateAppliedTakeover
			} else if res.Commands[cmdIdx].State != CommandStateAppliedTakeover {
				res.Commands[cmdIdx].State = CommandStateAppliedOrdinary
			}
		} else {
			if seenOK[cr.Ref] || seenNG[cr.Ref] {
				break
			}
			seenNG[cr.Ref] = true
			res.Commands[cmdIdx].State = CommandStateRejectedVerdict
			res.Commands[cmdIdx].Reason = cr.Reason
		}
	}
	return res
}

func associatePushReportOutcomes(
	ver ProtocolVersion,
	wireCmds []PushCommand,
	wireCmdIndices []int,
	rep PushReport,
	reportV2 bool,
	res PushResult,
) (PushResult, error) {
	markRemainingUnknown := func() {
		for _, cmdIdx := range wireCmdIndices {
			if res.Commands[cmdIdx].State == CommandStateNotApplied {
				res.Commands[cmdIdx].State = CommandStateOutcomeUnknown
			}
		}
	}
	sentIndexByRef := make(map[reference.Name]int, len(wireCmds))
	for i, wc := range wireCmds {
		sentIndexByRef[wc.Ref] = wireCmdIndices[i]
	}

	seenOK := make(map[reference.Name]bool, len(wireCmds))
	seenNG := make(map[reference.Name]bool, len(wireCmds))

	for _, cr := range rep.Commands {
		cmdIdx, known := sentIndexByRef[cr.Ref]
		if !known {
			markRemainingUnknown()
			return res, &ProtocolError{
				Service:    ServiceReceivePack,
				Version:    ver,
				HasVersion: true,
				Phase:      "report",
				Direction:  pktline.DirectionRead,
				Field:      "Ref",
				Reason:     fmt.Sprintf("push report named %q which was not sent", cr.Ref),
			}
		}
		if cr.OK {
			if seenNG[cr.Ref] {
				markRemainingUnknown()
				return res, &ProtocolError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "report",
					Direction:  pktline.DirectionRead,
					Field:      "ok",
					Reason:     fmt.Sprintf("conflicting ok and ng status for %q", cr.Ref),
				}
			}
			if seenOK[cr.Ref] && !reportV2 {
				markRemainingUnknown()
				return res, &ProtocolError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "report",
					Direction:  pktline.DirectionRead,
					Field:      "ok",
					Reason:     fmt.Sprintf("duplicate ok status for %q without report-status-v2", cr.Ref),
				}
			}
			seenOK[cr.Ref] = true
			dstRef := cr.Ref
			if cr.HasOptionRef {
				dstRef = cr.OptionRef
			}
			td := TakeoverDestinationReport{
				Ref:          dstRef,
				HasRef:       true,
				OldOID:       cr.OldOID,
				HasOldOID:    cr.HasOldOID,
				NewOID:       cr.NewOID,
				HasNewOID:    cr.HasNewOID,
				ForcedUpdate: cr.ForcedUpdate,
			}
			res.Commands[cmdIdx].ActualDestinations = append(res.Commands[cmdIdx].ActualDestinations, td)
			if cr.HasOptionRef || cr.HasOldOID || cr.HasNewOID || cr.ForcedUpdate {
				res.Commands[cmdIdx].State = CommandStateAppliedTakeover
			} else if res.Commands[cmdIdx].State != CommandStateAppliedTakeover {
				res.Commands[cmdIdx].State = CommandStateAppliedOrdinary
			}
		} else {
			if seenOK[cr.Ref] || seenNG[cr.Ref] {
				markRemainingUnknown()
				return res, &ProtocolError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "report",
					Direction:  pktline.DirectionRead,
					Field:      "ng",
					Reason:     fmt.Sprintf("conflicting or duplicate ng status for %q", cr.Ref),
				}
			}
			seenNG[cr.Ref] = true
			res.Commands[cmdIdx].State = CommandStateRejectedVerdict
			res.Commands[cmdIdx].Reason = cr.Reason
		}
	}

	if rep.UnpackStatus == "ok" {
		for _, wc := range wireCmds {
			if !seenOK[wc.Ref] && !seenNG[wc.Ref] {
				markRemainingUnknown()
				return res, &ProtocolError{
					Service:    ServiceReceivePack,
					Version:    ver,
					HasVersion: true,
					Phase:      "report",
					Direction:  pktline.DirectionRead,
					Field:      "command-report",
					Reason:     fmt.Sprintf("missing per-command status report for %q", wc.Ref),
				}
			}
		}
	} else {
		for _, wc := range wireCmds {
			if !seenOK[wc.Ref] && !seenNG[wc.Ref] {
				idx := sentIndexByRef[wc.Ref]
				res.Commands[idx].State = CommandStateRejectedVerdict
				res.Commands[idx].Reason = "unpack failed: " + rep.UnpackStatus
			}
		}
	}

	var rejections []PushCommandRejection
	for i, wc := range wireCmds {
		idx := wireCmdIndices[i]
		if res.Commands[idx].State == CommandStateRejectedVerdict {
			rejections = append(rejections, PushCommandRejection{
				Command:      wc,
				ClientReason: res.Commands[idx].Reason,
			})
		}
	}
	if rep.UnpackStatus != "ok" || len(rejections) > 0 {
		reason := ""
		if rep.UnpackStatus != "ok" {
			reason = "unpack failed: " + rep.UnpackStatus
		}
		return res, &PushRejectedError{
			Version:    ver,
			HasVersion: true,
			Phase:      "report",
			Rejections: rejections,
			Reason:     reason,
		}
	}
	return res, nil
}

// Push on localPeer executes compare-and-swap push directly over narrow local
// object and reference capabilities without pkt-line wire serialization.
func (p *localPeer) Push(ctx context.Context, opts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in localPeer.Push is misuse")
	}
	if opts.Events == nil && p.opts.Events != nil {
		opts.Events = p.opts.Events
	}
	resolvedFmt, err := preflightPushOptions(p.opts.Format, opts)
	if err != nil {
		return PushResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return PushResult{}, err
	}
	if p.opts.Updater == nil {
		return PushResult{}, &InvalidClientRequestError{
			Op:     "Push",
			Field:  "Updater",
			Reason: "local peer has no reference.Updater configured",
		}
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	res := PushResult{
		Mode:   TransferModeLocal,
		Format: resolvedFmt,
	}
	lOpts := DefaultListRefsOptions()
	lOpts.Service = ServiceReceivePack
	listRes, err := p.ListRefs(ctx, lOpts)
	if err != nil {
		return res, err
	}
	res.Listing = listRes
	nullID, _ := resolvedFmt.NullID()

	listedByName := make(map[reference.Name]object.ID, len(listRes.Refs))
	for _, r := range listRes.Refs {
		if r.ID.IsSet() && !r.ID.IsNull() {
			listedByName[r.Name] = r.ID
		}
	}

	res.Commands = make([]PushCommandResult, len(opts.Commands))
	var mismatches []ExpectationConflict
	for i, cmd := range opts.Commands {
		obsID, obsPresent := listedByName[cmd.Ref]
		switch cmd.ExpectKind {
		case PushExpectAbsent:
			if obsPresent {
				mismatches = append(mismatches, ExpectationConflict{
					Ref:             cmd.Ref,
					ExpectedPresent: false,
					ObservedPresent: true,
					ObservedID:      obsID,
				})
			}
		case PushExpectID:
			if !obsPresent || obsID != cmd.ExpectedID {
				mismatches = append(mismatches, ExpectationConflict{
					Ref:             cmd.Ref,
					ExpectedPresent: true,
					ExpectedID:      cmd.ExpectedID,
					ObservedPresent: obsPresent,
					ObservedID:      obsID,
				})
			}
		}
		effOld := nullID
		switch cmd.ExpectKind {
		case PushExpectID:
			effOld = cmd.ExpectedID
		case PushExpectAbsent:
			effOld = nullID
		case PushExpectOmitted:
			if obsPresent {
				effOld = obsID
			}
		}
		res.Commands[i] = PushCommandResult{
			Command:        cmd,
			EffectiveOldID: effOld,
		}
	}
	if len(mismatches) > 0 {
		return res, &ExpectationMismatchError{
			Service:    ServiceReceivePack,
			Phase:      "expectation",
			Mismatches: mismatches,
			Reason:     "remote reference value does not match explicit expectation",
		}
	}

	var wireCmds []PushCommand
	var wireCmdIndices []int
	hasNonDelete := false
	for i, cmd := range opts.Commands {
		obsID, obsPresent := listedByName[cmd.Ref]
		targetID := cmd.NewID
		if cmd.Delete {
			targetID = nullID
		}
		if (cmd.Delete && !obsPresent) || (!cmd.Delete && obsPresent && obsID == targetID) {
			res.Commands[i].Unchanged = true
			res.Commands[i].State = CommandStateAppliedOrdinary
			continue
		}
		res.Commands[i].Sent = true
		wireCmds = append(wireCmds, PushCommand{
			Old: res.Commands[i].EffectiveOldID,
			New: targetID,
			Ref: cmd.Ref,
		})
		wireCmdIndices = append(wireCmdIndices, i)
		if !cmd.Delete {
			hasNonDelete = true
		}
	}
	if len(wireCmds) == 0 {
		return res, nil
	}
	if len(opts.PushOptions) > 0 {
		return res, &CapabilityMissingError{
			Service: ServiceReceivePack,
			Phase:   "capabilities",
			Feature: "push-options",
			Reason:  "local peer does not support push-options",
		}
	}
	if opts.Cert.Mode == PushSignRequired {
		return res, &CapabilityMissingError{
			Service: ServiceReceivePack,
			Phase:   "capabilities",
			Feature: "push-cert",
			Reason:  "local peer does not advertise push-cert=<nonce>",
		}
	}
	res.SentCommands = slices.Clone(wireCmds)

	// Enforce checked-out branch refusal when `p.opts.Worktrees` is configured!
	checkedOutRefused := make(map[int]string)
	if p.opts.Worktrees != nil {
		refSrc := p.opts.AllReferences
		if refSrc == nil {
			refSrc = p.opts.References
		}
		checkedSlots, checkedNames, cErr := collectCheckedOutTargets(noFetchCtx, p.opts.Worktrees)
		if cErr != nil {
			return res, cErr
		}
		for i, wc := range wireCmds {
			isCheckedOut := checkedNames[wc.Ref.String()]
			if !isCheckedOut && refSrc != nil {
				slot := reference.ResolveSlotIdentity(refSrc, wc.Ref.String())
				if slot.Store.IsSet() {
					isCheckedOut = checkedSlots[slot]
				} else if slot.FullName != "" {
					isCheckedOut = checkedNames[slot.FullName]
				}
			}
			if isCheckedOut {
				if wc.New.IsNull() {
					checkedOutRefused[i] = "deletion of the current branch prohibited"
				} else {
					checkedOutRefused[i] = "branch is currently checked out"
				}
			}
		}
		if opts.Atomic && len(checkedOutRefused) > 0 {
			var rejections []PushCommandRejection
			for i, wc := range wireCmds {
				idx := wireCmdIndices[i]
				if rsn, bad := checkedOutRefused[i]; bad {
					res.Commands[idx].State = CommandStateRejectedVerdict
					res.Commands[idx].Reason = rsn
					rejections = append(rejections, PushCommandRejection{Command: wc, ClientReason: rsn})
				} else {
					res.Commands[idx].State = CommandStateRejectedBatch
					res.Commands[idx].Reason = "atomic push failed"
					rejections = append(rejections, PushCommandRejection{Command: wc, ClientReason: "atomic push failed"})
				}
			}
			res.UnpackStatus = "ok"
			return res, &PushRejectedError{Phase: "checked-out-branch", Rejections: rejections}
		}
	}

	if hasNonDelete && len(checkedOutRefused) < len(wireCmds) {
		packPub := resolvePackPublisher(p.opts.Publisher, p.opts.Persister)
		if !opts.DryRun && p.opts.Persister == nil && packPub == nil {
			return res, &InvalidClientRequestError{
				Op:     "Push",
				Field:  "Persister",
				Reason: "local peer has neither object.Persister nor IndexedPackPublisher configured",
			}
		}
		readerAccel, walkAccel := resolvePushReachabilityAccelerator(opts)
		walkSrc := wrapReaderWithAccelerators(opts.Objects, opts.GraphAccelerator, readerAccel, nil)
		if _, hasChecker := object.UnwrapAs[promisor.Checker](walkSrc); !hasChecker {
			if _, hasSource := object.UnwrapAs[promisor.Source](walkSrc); hasSource {
				walkSrc = promisor.NewClassifierReader(walkSrc)
			}
		}
		var starts []object.Commit
		var roots []revision.ExplicitRoot
		for i, wc := range wireCmds {
			if wc.New.IsNull() || checkedOutRefused[i] != "" {
				continue
			}
			o, oErr := walkSrc.Object(noFetchCtx, wc.New)
			if oErr != nil {
				return res, oErr
			}
			if o.Kind() == object.KindCommit {
				if cm, ok := o.(object.Commit); ok {
					starts = append(starts, cm)
				} else if wrapped, wErr := object.NewLazyObject(wc.New, object.KindCommit, o, walkSrc); wErr == nil {
					starts = append(starts, wrapped.(object.Commit))
				}
			} else {
				roots = append(roots, revision.ExplicitObjectRoot(o))
				if cm, cErr := peelObjectToCommit(noFetchCtx, o, walkSrc); cErr == nil && cm != nil {
					starts = append(starts, cm)
				}
			}
		}
		var excludes []object.Commit
		if p.opts.Objects != nil && len(listRes.Shallow) == 0 && p.opts.Promisor == nil {
			destShallow := false
			if p.opts.Shallow != nil {
				if sb, sErr := p.opts.Shallow.ShallowBoundary(noFetchCtx); sErr != nil || len(sb) > 0 {
					destShallow = true
				}
			}
			if !destShallow {
				if ss, ok := object.UnwrapAs[shallow.Source](p.opts.Objects); ok {
					if sb, sErr := ss.ShallowBoundary(noFetchCtx); sErr != nil || len(sb) > 0 {
						destShallow = true
					}
				}
			}
			destProm, pErr := promisor.HasActivePromisor(noFetchCtx, p.opts.Objects)
			if !destShallow && pErr == nil && !destProm {
				seenEx := make(map[object.ID]bool, len(listRes.Refs)+len(listRes.ExtraHaves))
				addExclusionIfHeld := func(id object.ID) error {
					if !id.IsSet() || id.IsNull() || seenEx[id] {
						return nil
					}
					if held, hErr := hasInUnion(noFetchCtx, p.opts.Objects, id); hErr != nil || !held {
						return nil
					}
					obj, oErr := walkSrc.Object(noFetchCtx, id)
					if oErr != nil {
						if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
							return nil
						}
						return oErr
					}
					seenEx[id] = true
					if obj.Kind() == object.KindCommit {
						if cm, ok := obj.(object.Commit); ok {
							excludes = append(excludes, cm)
						} else if wrapped, wErr := object.NewLazyObject(id, object.KindCommit, obj, walkSrc); wErr == nil {
							excludes = append(excludes, wrapped.(object.Commit))
						}
					} else {
						roots = append(roots, revision.ExplicitObjectRoot(obj).WithExcluded(true))
						if cm, cErr := peelObjectToCommit(noFetchCtx, obj, walkSrc); cErr == nil && cm != nil {
							excludes = append(excludes, cm)
						}
					}
					return nil
				}
				for _, r := range listRes.Refs {
					if err := addExclusionIfHeld(r.ID); err != nil {
						return res, err
					}
					if r.HasPeeled && r.PeeledID.IsSet() {
						if err := addExclusionIfHeld(r.PeeledID); err != nil {
							return res, err
						}
					}
				}
				for _, eh := range listRes.ExtraHaves {
					if err := addExclusionIfHeld(eh); err != nil {
						return res, err
					}
				}
			}
		}
		def := revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts:   starts,
				Excludes: excludes,
			},
			Roots: roots,
			Options: revision.ObjectWalkOptions{
				Exclusion:     revision.ExclusionPlain,
				MissingPolicy: revision.MissingFail,
				PathMode:      revision.ObjectPathsNone,
				Accelerator:   walkAccel,
			},
		}
		var objsToCopy []object.Object
		var idsToCopy []object.ID
		walkRep, wErr := revision.WalkObjects(noFetchCtx, walkSrc, def, func(e revision.ObjectWalkEntry) error {
			if p.opts.Objects != nil {
				if held, _ := hasInUnion(noFetchCtx, p.opts.Objects, e.ID); held {
					return nil
				}
			}
			sobj, oErr := walkSrc.Object(noFetchCtx, e.ID)
			if oErr != nil {
				return oErr
			}
			objsToCopy = append(objsToCopy, sobj)
			idsToCopy = append(idsToCopy, e.ID)
			return nil
		})
		if wErr != nil {
			return res, wErr
		}
		if len(walkRep.PromisedCuts) > 0 {
			return res, &promisor.PromisedError{ID: walkRep.PromisedCuts[0].ID}
		}
		if len(walkRep.PromisedLeaves) > 0 {
			return res, &promisor.PromisedError{ID: walkRep.PromisedLeaves[0].ID}
		}
		if len(objsToCopy) > 0 {
			if !opts.DryRun {
				if packPub != nil && p.opts.Persister == nil {
					wOpts := pack.DefaultWriteOptions()
					wOpts.AllowThin = false
					wRes, pwErr := pack.Write(noFetchCtx, walkSrc, idsToCopy, wOpts)
					if pwErr != nil {
						return res, pwErr
					}
					idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
					for i, e := range wRes.Entries {
						idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
					}
					if _, pubErr := packPub.PublishPack(noFetchCtx, wRes.PackBytes, idxEntries, wRes.PackChecksum, pack.DefaultPublishOptions()); pubErr != nil {
						return res, pubErr
					}
					res.PackBytesSent = int64(len(wRes.PackBytes))
				} else {
					if err := p.opts.Persister.Persist(noFetchCtx, objsToCopy...); err != nil {
						return res, err
					}
				}
			}
			res.PackObjectsSent = len(objsToCopy)
		}
	}

	if opts.DryRun {
		var dryRejections []PushCommandRejection
		for i, wc := range wireCmds {
			idx := wireCmdIndices[i]
			if rsn, bad := checkedOutRefused[i]; bad {
				res.Commands[idx].State = CommandStateRejectedVerdict
				res.Commands[idx].Reason = rsn
				dryRejections = append(dryRejections, PushCommandRejection{
					Command:      wc,
					ClientReason: rsn,
				})
				continue
			}
			res.Commands[idx].State = CommandStateAppliedOrdinary
		}
		res.UnpackStatus = "ok"
		if len(dryRejections) > 0 {
			return res, &PushRejectedError{Phase: "checked-out-branch", Rejections: dryRejections}
		}
		return res, nil
	}

	makeUpd := func(wc PushCommand) reference.Update {
		exp := reference.ExpectID(wc.Old)
		if wc.Old.IsNull() {
			exp = reference.ExpectNoRef()
		}
		st := reference.SetDirect(wc.New)
		if wc.New.IsNull() {
			st = reference.Delete()
		}
		return reference.Update{
			Name:    wc.Ref,
			Old:     exp,
			New:     st,
			NoDeref: true,
		}
	}

	var rejections []PushCommandRejection
	if opts.Atomic {
		updates := make([]reference.Update, len(wireCmds))
		for i, wc := range wireCmds {
			updates[i] = makeUpd(wc)
		}
		_, uErr := p.opts.Updater.Update(noFetchCtx, reference.Batch{Updates: updates, Partial: false})
		if uErr != nil {
			for i, wc := range wireCmds {
				idx := wireCmdIndices[i]
				res.Commands[idx].State = CommandStateRejectedBatch
				res.Commands[idx].Reason = uErr.Error()
				rejections = append(rejections, PushCommandRejection{
					Command:      wc,
					ClientReason: uErr.Error(),
					Cause:        uErr,
				})
			}
			res.UnpackStatus = "ok"
			return res, &PushRejectedError{Phase: "update", Rejections: rejections}
		}
		for _, idx := range wireCmdIndices {
			res.Commands[idx].State = CommandStateAppliedOrdinary
		}
	} else {
		for i, wc := range wireCmds {
			idx := wireCmdIndices[i]
			if rsn, bad := checkedOutRefused[i]; bad {
				res.Commands[idx].State = CommandStateRejectedVerdict
				res.Commands[idx].Reason = rsn
				rejections = append(rejections, PushCommandRejection{
					Command:      wc,
					ClientReason: rsn,
				})
				continue
			}
			_, uErr := p.opts.Updater.Update(noFetchCtx, reference.Batch{Updates: []reference.Update{makeUpd(wc)}})
			if uErr != nil {
				res.Commands[idx].State = CommandStateRejectedBatch
				res.Commands[idx].Reason = uErr.Error()
				rejections = append(rejections, PushCommandRejection{
					Command:      wc,
					ClientReason: uErr.Error(),
					Cause:        uErr,
				})
			} else {
				res.Commands[idx].State = CommandStateAppliedOrdinary
			}
		}
		if len(rejections) > 0 {
			res.UnpackStatus = "ok"
			return res, &PushRejectedError{Phase: "update", Rejections: rejections}
		}
	}
	res.UnpackStatus = "ok"
	return res, nil
}
