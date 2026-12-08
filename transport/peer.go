package transport

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ClientTransferMode identifies which transport execution path produced a
// client listing, fetch, or push result.
type ClientTransferMode uint8

const (
	// TransferModeProtocol indicates transfer over a smart wire protocol conversation.
	TransferModeProtocol ClientTransferMode = 0
	// TransferModeLocal indicates direct in-process local repository transfer.
	TransferModeLocal ClientTransferMode = 1
	// TransferModeStatic indicates transfer over a static HTTP repository view.
	TransferModeStatic ClientTransferMode = 2
	// TransferModeHelper indicates transfer via an external remote helper command stream.
	TransferModeHelper ClientTransferMode = 3
)

// Valid reports whether m is a defined [ClientTransferMode] constant.
func (m ClientTransferMode) Valid() bool {
	return m <= TransferModeHelper
}

// String returns "protocol", "local", "static", or "helper".
func (m ClientTransferMode) String() string {
	switch m {
	case TransferModeProtocol:
		return "protocol"
	case TransferModeLocal:
		return "local"
	case TransferModeStatic:
		return "static"
	case TransferModeHelper:
		return "helper"
	default:
		return fmt.Sprintf("ClientTransferMode(%d)", m)
	}
}

// RepositoryRecognition classifies whether a remote operation established the
// presence or absence of a repository at the destination.
type RepositoryRecognition uint8

const (
	// RecognitionUnknown indicates that repository presence at the destination was not established.
	RecognitionUnknown RepositoryRecognition = 0
	// RecognitionPresent indicates that a valid Git repository was recognized at the destination.
	RecognitionPresent RepositoryRecognition = 1
	// RecognitionAbsent indicates that no Git repository was found at the destination.
	RecognitionAbsent RepositoryRecognition = 2
)

// Valid reports whether r is a defined [RepositoryRecognition] constant.
func (r RepositoryRecognition) Valid() bool {
	return r <= RecognitionAbsent
}

// String returns "unknown", "present", or "absent".
func (r RepositoryRecognition) String() string {
	switch r {
	case RecognitionUnknown:
		return "unknown"
	case RecognitionPresent:
		return "present"
	case RecognitionAbsent:
		return "absent"
	default:
		return fmt.Sprintf("RepositoryRecognition(%d)", r)
	}
}

// Fetcher executes a repository-free client fetch operation.
type Fetcher interface {
	Fetch(ctx context.Context, opts FetchOptions) (FetchResult, error)
}

// FetcherFunc adapts a plain function to [Fetcher].
type FetcherFunc func(ctx context.Context, opts FetchOptions) (FetchResult, error)

// Fetch invokes f(ctx, opts), failing with [*InvalidClientRequestError] when f is nil.
func (f FetcherFunc) Fetch(ctx context.Context, opts FetchOptions) (FetchResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in FetcherFunc.Fetch is misuse")
	}
	if f == nil {
		return FetchResult{}, &InvalidClientRequestError{
			Op:     "Fetch",
			Field:  "Fetcher",
			Reason: "nil FetcherFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, err
	}
	return f(ctx, opts)
}

// Pusher executes a repository-free compare-and-swap client push operation.
type Pusher interface {
	Push(ctx context.Context, opts PushOptions) (PushResult, error)
}

// PusherFunc adapts a plain function to [Pusher].
type PusherFunc func(ctx context.Context, opts PushOptions) (PushResult, error)

// Push invokes f(ctx, opts), failing with [*InvalidClientRequestError] when f is nil.
func (f PusherFunc) Push(ctx context.Context, opts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in PusherFunc.Push is misuse")
	}
	if f == nil {
		return PushResult{}, &InvalidClientRequestError{
			Op:     "Push",
			Field:  "Pusher",
			Reason: "nil PusherFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return PushResult{}, err
	}
	return f(ctx, opts)
}

// Peer composes remote or local repository-free listing, batch `object-info`,
// fetch, and compare-and-swap push capabilities alongside [object.Formatter],
// [reference.Reader], [reference.Scanner], and [io.Closer].
type Peer interface {
	object.Formatter
	reference.Reader
	reference.Scanner
	Fetcher
	Pusher
	ListRefs(ctx context.Context, opts ListRefsOptions) (ListResult, error)
	ObjectInfo(ctx context.Context, opts ObjectInfoOptions) (ObjectInfoResult, error)
	io.Closer
}

// DialOptions configures [Dial], [ListRefs], [ObjectInfo], [Fetch], and [Push]
// using plain scalar fields and narrow capability values paired with
// [DefaultDialOptions].
type DialOptions struct {
	Carriers           CarrierSet
	Origin             urlpolicy.Origin
	UserInitiated      bool
	OfferedVersion     ProtocolVersion
	ExtraParameters    []string
	UploadPackProgram  string
	ReceivePackProgram string
	Bounds             CarrierBounds
	Wire               WireLimits
	AddressFamily      AddressFamily
	URLPolicy          urlpolicy.Policy
	SchemePolicy       SchemePolicy
	Credentials        []credential.Source
	Format             object.Format
	PathSyntax         PathSyntax
	Events             EventSink
}

// DefaultDialOptions returns standard [DialOptions] offering Protocol v2 with
// [DefaultCarrierBounds], [DefaultWireLimits], [DefaultGitSchemePolicy], and
// [HostPathSyntax].
func DefaultDialOptions() DialOptions {
	return DialOptions{
		OfferedVersion: ProtocolV2,
		Bounds:         DefaultCarrierBounds(),
		Wire:           DefaultWireLimits(),
		SchemePolicy:   DefaultGitSchemePolicy(),
		PathSyntax:     HostPathSyntax(),
	}
}

// InMemoryDialerOptions configures [NewInMemoryCarrier] and [InMemoryDialer]
// using plain scalar fields paired with [DefaultInMemoryDialerOptions].
type InMemoryDialerOptions struct {
	Mode            ConversationKind
	OfferedVersion  ProtocolVersion
	ExtraParameters []string
	Format          object.Format
	UploadPack      UploadPackOptions
	ReceivePack     ReceivePackOptions
	UploadArchive   ServiceHandler
	Bounds          CarrierBounds
	Wire            WireLimits
	Events          EventSink
}

// DefaultInMemoryDialerOptions returns standard [InMemoryDialerOptions] using
// [ConversationStream], [ProtocolV2], [DefaultCarrierBounds], and [DefaultWireLimits].
func DefaultInMemoryDialerOptions() InMemoryDialerOptions {
	return InMemoryDialerOptions{
		Mode:           ConversationStream,
		OfferedVersion: ProtocolV2,
		Bounds:         DefaultCarrierBounds(),
		Wire:           DefaultWireLimits(),
	}
}

func isUploadPackConfigured(o UploadPackOptions) bool {
	return o.Objects != nil || o.References != nil || o.NativeAuthority != nil ||
		o.Format != object.FormatUnset || o.PackProvider != nil ||
		o.MembershipBounds.MaxVisitedObjects != 0 || o.Limits.MaxWantRecords != 0
}

func isReceivePackConfigured(o ReceivePackOptions) bool {
	return o.Objects != nil || o.References != nil || o.AllReferences != nil ||
		o.Updater != nil || o.Persister != nil || o.Publisher != nil ||
		o.QuarantineOpener != nil || o.Takeover != nil || o.Format != object.FormatUnset ||
		o.MembershipBounds.MaxVisitedObjects != 0 || o.Limits.MaxCommands != 0
}

// NewInMemoryCarrier constructs a duplex [Carrier] connecting client operations
// directly to in-process [ServeUploadPack], [ServeReceivePack], and
// `git-upload-archive` ([InMemoryDialerOptions.UploadArchive]) endpoints in
// continuous bidirectional ([ConversationStream]) or stateless round-based
// ([ConversationStateless]) mode without OS sockets, temporary files, or
// subprocesses.
func NewInMemoryCarrier(opts InMemoryDialerOptions) Carrier {
	mode := opts.Mode
	return CarrierFunc(func(ctx context.Context, req ServiceRequest) (Conversation, error) {
		if !mode.Valid() || mode == ConversationUnknown {
			return nil, &InvalidClientRequestError{
				Op:     "NewInMemoryCarrier",
				Field:  "Mode",
				Value:  mode.String(),
				Reason: "Mode must be ConversationStream or ConversationStateless",
			}
		}
		effVer, err := EffectiveClientVersion(req.OfferedVersion, req.Service)
		if err != nil {
			return nil, err
		}
		var extras []string
		if effVer == ProtocolV1 {
			extras = append(extras, "version=1")
		} else if effVer == ProtocolV2 {
			extras = append(extras, "version=2")
		}
		extras = append(extras, req.ExtraParameters...)

		switch req.Service {
		case ServiceUploadPack:
			if !isUploadPackConfigured(opts.UploadPack) {
				return nil, NewCarrierFailureError("memory", mode, "open", req.Address.Raw(), "git-upload-pack is not configured on InMemoryCarrier", nil)
			}
			upOpts := opts.UploadPack
			if !hasClientEventSink(upOpts.Events) && hasClientEventSink(req.Events) {
				upOpts.Events = req.Events
			}
			if mode == ConversationStateless {
				return NewInMemoryStateless(ctx, ServiceUploadPack, NewUploadPackStatelessHandler(upOpts, extras...))
			}
			srvCtx, cancelSrv := context.WithCancel(context.WithoutCancel(ctx))
			clientConv, srvStream := NewInMemoryStream(ServiceUploadPack)
			doneCh := make(chan struct{})
			handler := NewUploadPackHandler(upOpts)
			go func() {
				defer close(doneCh)
				defer cancelSrv()
				defer func() { _ = srvStream.Close() }()
				_ = handler.ServeGitService(srvCtx, ServiceServerRequest{
					Service:         ServiceUploadPack,
					Kind:            ConversationStream,
					ExtraParameters: extras,
					RepositoryPath:  req.Address.Path(),
				}, &ServiceStreams{
					Reader: srvStream.Reader(),
					Writer: srvStream.Writer(),
					Events: upOpts.Events,
				})
			}()
			return &joinedConversation{
				Conversation: clientConv,
				cancelSrv:    cancelSrv,
				doneCh:       doneCh,
			}, nil

		case ServiceReceivePack:
			if !isReceivePackConfigured(opts.ReceivePack) {
				return nil, NewCarrierFailureError("memory", mode, "open", req.Address.Raw(), "git-receive-pack is not configured on InMemoryCarrier", nil)
			}
			rpOpts := opts.ReceivePack
			if !hasClientEventSink(rpOpts.Events) && hasClientEventSink(req.Events) {
				rpOpts.Events = req.Events
			}
			if mode == ConversationStateless {
				return NewInMemoryStateless(ctx, ServiceReceivePack, NewReceivePackStatelessHandler(rpOpts, extras...))
			}
			srvCtx, cancelSrv := context.WithCancel(context.WithoutCancel(ctx))
			clientConv, srvStream := NewInMemoryStream(ServiceReceivePack)
			doneCh := make(chan struct{})
			handler := NewReceivePackHandler(rpOpts)
			go func() {
				defer close(doneCh)
				defer cancelSrv()
				defer func() { _ = srvStream.Close() }()
				_ = handler.ServeGitService(srvCtx, ServiceServerRequest{
					Service:         ServiceReceivePack,
					Kind:            ConversationStream,
					Version:         SelectServerVersion(ServiceReceivePack, extras),
					ExtraParameters: extras,
					RepositoryPath:  req.Address.Path(),
				}, &ServiceStreams{
					Reader: srvStream.Reader(),
					Writer: srvStream.Writer(),
					Events: rpOpts.Events,
				})
			}()
			return &joinedConversation{
				Conversation: clientConv,
				cancelSrv:    cancelSrv,
				doneCh:       doneCh,
			}, nil

		case ServiceUploadArchive:
			hasUA := opts.UploadArchive != nil
			if fn, ok := opts.UploadArchive.(ServiceHandlerFunc); ok && fn == nil {
				hasUA = false
			}
			if !hasUA {
				return nil, NewCarrierFailureError("memory", mode, "open", req.Address.Raw(), "git-upload-archive is not configured on InMemoryCarrier", nil)
			}
			var uaEvents EventSink
			if hasClientEventSink(opts.Events) {
				uaEvents = opts.Events
			} else if hasClientEventSink(req.Events) {
				uaEvents = req.Events
			}
			if mode == ConversationStateless {
				clonedExtras := slices.Clone(extras)
				repoPath := req.Address.Path()
				return NewInMemoryStateless(ctx, ServiceUploadArchive, StatelessRoundHandlerFunc(func(rCtx context.Context, advertise bool, r io.Reader, w io.Writer) error {
					return opts.UploadArchive.ServeGitService(rCtx, ServiceServerRequest{
						Service:         ServiceUploadArchive,
						Kind:            ConversationStateless,
						AdvertiseOnly:   advertise,
						Version:         effVer,
						ExtraParameters: slices.Clone(clonedExtras),
						RepositoryPath:  repoPath,
					}, &ServiceStreams{
						Reader: r,
						Writer: w,
						Events: uaEvents,
					})
				}))
			}
			srvCtx, cancelSrv := context.WithCancel(context.WithoutCancel(ctx))
			clientConv, srvStream := NewInMemoryStream(ServiceUploadArchive)
			doneCh := make(chan struct{})
			go func() {
				defer close(doneCh)
				defer cancelSrv()
				defer func() { _ = srvStream.Close() }()
				_ = opts.UploadArchive.ServeGitService(srvCtx, ServiceServerRequest{
					Service:         ServiceUploadArchive,
					Kind:            ConversationStream,
					Version:         effVer,
					ExtraParameters: extras,
					RepositoryPath:  req.Address.Path(),
				}, &ServiceStreams{
					Reader: srvStream.Reader(),
					Writer: srvStream.Writer(),
					Events: uaEvents,
				})
			}()
			return &joinedConversation{
				Conversation: clientConv,
				cancelSrv:    cancelSrv,
				doneCh:       doneCh,
			}, nil

		default:
			return nil, NewCarrierFailureError("memory", mode, "open", req.Address.Raw(), fmt.Sprintf("unsupported service %q", req.Service), nil)
		}
	})
}

func hasClientEventSink(ev EventSink) bool {
	if ev == nil {
		return false
	}
	if fn, ok := ev.(EventSinkFunc); ok && fn == nil {
		return false
	}
	return true
}

type joinedConversation struct {
	Conversation
	closeOnce sync.Once
	closeErr  error
	cancelSrv context.CancelFunc
	doneCh    <-chan struct{}
}

func (c *joinedConversation) CloseWrite() error {
	if hc, ok := c.Conversation.(HalfCloser); ok {
		return hc.CloseWrite()
	}
	return nil
}

func (c *joinedConversation) Close() error {
	c.closeOnce.Do(func() {
		if c.cancelSrv != nil {
			c.cancelSrv()
		}
		c.closeErr = c.Conversation.Close()
		if c.doneCh != nil {
			<-c.doneCh
		}
	})
	return c.closeErr
}

// InMemoryDialer opens a [Peer] connected directly to in-process
// [ServeUploadPack] and/or [ServeReceivePack] handlers over pure byte streams.
func InMemoryDialer(ctx context.Context, opts InMemoryDialerOptions) (Peer, error) {
	if ctx == nil {
		panic("transport: nil context.Context in InMemoryDialer is misuse")
	}
	if !opts.Mode.Valid() || opts.Mode == ConversationUnknown {
		return nil, &InvalidClientRequestError{
			Op:     "InMemoryDialer",
			Field:  "Mode",
			Value:  opts.Mode.String(),
			Reason: "Mode must be ConversationStream or ConversationStateless",
		}
	}
	carrier := NewInMemoryCarrier(opts)
	dOpts := DialOptions{
		Carriers:        NewCarrierSet(CarrierEntry{Name: "memory", Carrier: carrier}),
		UserInitiated:   true,
		OfferedVersion:  opts.OfferedVersion,
		ExtraParameters: slices.Clone(opts.ExtraParameters),
		Bounds:          opts.Bounds,
		Wire:            opts.Wire,
		SchemePolicy:    AllowSchemes("memory"),
		Format:          opts.Format,
		Events:          opts.Events,
	}
	return Dial(ctx, "memory://in-process/repo.git", dOpts)
}

// ListRefsOptions configures [Peer.ListRefs], [ListRefs], and
// [ListRefsConversation] using plain scalar fields paired with
// [DefaultListRefsOptions].
type ListRefsOptions struct {
	Service        Service
	OfferedVersion opt.Val[ProtocolVersion]
	RefPrefixes    []string
	Symrefs        bool
	Peel           bool
	Unborn         bool
	ServerOptions  []string
	Wire           WireLimits
	Events         EventSink
}

// DefaultListRefsOptions returns standard [ListRefsOptions] requesting
// `git-upload-pack` with symbolic targets, peeled tag targets, unborn
// references, and [DefaultWireLimits] enabled.
func DefaultListRefsOptions() ListRefsOptions {
	return ListRefsOptions{
		Service: ServiceUploadPack,
		Symrefs: true,
		Peel:    true,
		Unborn:  true,
		Wire:    DefaultWireLimits(),
	}
}

// ListResult holds the advertised references, capabilities, shallow boundary,
// and repository recognition returned by [ListRefs] and [Peer.ListRefs].
type ListResult struct {
	Recognition     RepositoryRecognition
	Mode            ClientTransferMode
	HelperMode      HelperCommandMode
	Service         Service
	Version         ProtocolVersion
	HasVersion      bool
	Format          object.Format
	Refs            []ServedRef
	ExtraHaves      []object.ID
	Shallow         []object.ID
	Capabilities    CapabilityList
	Agent           string
	SessionID       string
	PromisorRemotes []PromisorRemoteInfo
}

// ObjectInfoOptions configures [Peer.ObjectInfo], [ObjectInfo], and
// [ObjectInfoConversation] using plain scalar fields paired with
// [DefaultObjectInfoOptions].
type ObjectInfoOptions struct {
	Format        object.Format
	IDs           []object.ID
	WantSize      bool
	WantType      bool
	ServerOptions []string
	Wire          WireLimits
	Events        EventSink
}

// DefaultObjectInfoOptions returns standard [ObjectInfoOptions] requesting
// object byte sizes (`WantSize: true`) with [DefaultWireLimits].
func DefaultObjectInfoOptions() ObjectInfoOptions {
	return ObjectInfoOptions{
		WantSize: true,
		Wire:     DefaultWireLimits(),
	}
}

// ObjectInfoItem describes the availability and metadata returned for one
// requested object ID in [ObjectInfoResult].
type ObjectInfoItem struct {
	ID        object.ID
	Available bool
	Size      uint64
	HasSize   bool
	Kind      object.Kind
	HasKind   bool
}

// ObjectInfoResult holds the selected format and per-ID items in exact request
// order returned by [ObjectInfo] and [Peer.ObjectInfo].
type ObjectInfoResult struct {
	Format object.Format
	Items  []ObjectInfoItem
}

func validateDialOptions(op, rawAddress string, opts DialOptions) (Address, error) {
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return Address{}, &InvalidClientRequestError{
			Op:     op,
			Field:  "Format",
			Value:  fmt.Sprintf("%v", opts.Format),
			Reason: "invalid object format",
		}
	}
	if !opts.OfferedVersion.Valid() {
		return Address{}, &InvalidClientRequestError{
			Op:     op,
			Field:  "OfferedVersion",
			Value:  opts.OfferedVersion.String(),
			Reason: "unsupported offered protocol version",
		}
	}
	if !opts.AddressFamily.Valid() {
		return Address{}, &InvalidClientRequestError{
			Op:     op,
			Field:  "AddressFamily",
			Value:  opts.AddressFamily.String(),
			Reason: "invalid address family",
		}
	}
	if err := ValidateCarrierBounds(opts.Bounds, "client", "preflight", rawAddress); err != nil {
		return Address{}, &InvalidClientRequestError{
			Op:     op,
			Field:  "Bounds",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	if err := ValidateWireLimits(opts.Wire, pktline.DirectionRead, ServiceUploadPack, opt.Unset[ProtocolVersion](), "preflight"); err != nil {
		return Address{}, &InvalidClientRequestError{
			Op:     op,
			Field:  "Wire",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	for i, ep := range opts.ExtraParameters {
		if strings.ContainsAny(ep, "\x00\r\n") || ep == "" {
			return Address{}, &InvalidClientRequestError{
				Op:     op,
				Field:  fmt.Sprintf("ExtraParameters[%d]", i),
				Value:  ep,
				Reason: "extra protocol parameter must be non-empty without NUL, CR, or LF",
			}
		}
	}
	if len(rawAddress) > opts.Bounds.MaxAddressBytes {
		cerr := NewCarrierFailureError("client", ConversationUnknown, "address", rawAddress, "address length exceeds MaxAddressBytes", nil)
		cerr.Bound = CarrierLimitAddressBytes
		cerr.Limit = int64(opts.Bounds.MaxAddressBytes)
		cerr.Observed = int64(len(rawAddress))
		return Address{}, cerr
	}
	if !opts.PathSyntax.Valid() {
		return Address{}, &InvalidClientRequestError{
			Op:     op,
			Field:  "PathSyntax",
			Value:  opts.PathSyntax.String(),
			Reason: "invalid path syntax",
		}
	}
	addr, err := ParseAddressWithSyntax(rawAddress, opts.PathSyntax)
	if err != nil {
		return Address{}, err
	}
	return addr, nil
}

func validateServerOptionsList(op string, serverOpts []string) error {
	for i, so := range serverOpts {
		if strings.ContainsAny(so, "\x00\n") {
			return &InvalidClientRequestError{
				Op:     op,
				Field:  fmt.Sprintf("ServerOptions[%d]", i),
				Value:  so,
				Reason: "server option must not contain NUL or LF",
			}
		}
	}
	return nil
}

func validateRefPrefixesList(op string, prefixes []string) error {
	for i, p := range prefixes {
		if strings.ContainsAny(p, "\x00\n") {
			return &InvalidClientRequestError{
				Op:     op,
				Field:  fmt.Sprintf("RefPrefixes[%d]", i),
				Value:  p,
				Reason: "ref-prefix must not contain NUL or LF",
			}
		}
	}
	return nil
}

// Dial validates `rawAddress` and `opts` without requiring a local repository
// or object store, returning a [Peer] bound to that destination.
func Dial(ctx context.Context, rawAddress string, opts DialOptions) (Peer, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Dial is misuse")
	}
	addr, err := validateDialOptions("Dial", rawAddress, opts)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &remotePeer{
		addr:     addr,
		dialOpts: opts,
		format:   opts.Format,
	}, nil
}

type openV2Session struct {
	conv   Conversation
	pr     *pktline.Reader
	pw     *pktline.Writer
	adv    V2Advertisement
	format object.Format
}

type remotePeer struct {
	mu        sync.Mutex
	addr      Address
	dialOpts  DialOptions
	format    object.Format
	v2Up      *openV2Session
	helper    HelperFallbackHandler
	helperSvc Service
	closed    bool
}

func (p *remotePeer) Format() object.Format {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.format.Valid() {
		return p.format
	}
	return object.SHA1
}

func (p *remotePeer) Close() error {
	p.mu.Lock()
	sess := p.v2Up
	p.v2Up = nil
	hlp := p.helper
	p.helper = nil
	p.helperSvc = ""
	p.closed = true
	p.mu.Unlock()

	var firstErr error
	if sess != nil && sess.conv != nil {
		if sess.pw != nil {
			_ = sess.pw.WriteFlush(context.Background())
		}
		firstErr = sess.conv.Close()
	}
	if hlp != nil {
		if hErr := hlp.Close(); hErr != nil && firstErr == nil {
			firstErr = hErr
		}
	}
	return firstErr
}

func (p *remotePeer) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Peer.Lookup is misuse")
	}
	if name.IsZero() {
		return reference.Value{}, &reference.InvalidNameError{Reason: "empty reference name"}
	}
	listOpts := DefaultListRefsOptions()
	listOpts.Wire = p.dialOpts.Wire
	listOpts.Events = p.dialOpts.Events
	listOpts.RefPrefixes = []string{name.String()}
	res, err := p.ListRefs(ctx, listOpts)
	if err != nil {
		return reference.Value{}, err
	}
	for _, r := range res.Refs {
		if r.Name != name {
			continue
		}
		if r.HasSymref && !r.SymrefTarget.IsZero() {
			return reference.NewSymbolic(r.SymrefTarget)
		}
		if r.HasPeeled && r.PeeledID.IsSet() && !r.PeeledID.IsNull() {
			return reference.NewDirectPeeled(r.ID, r.PeeledID)
		}
		if r.ID.IsSet() && !r.ID.IsNull() {
			return reference.NewDirect(r.ID)
		}
	}
	return reference.Value{}, &reference.NotExistError{Name: name}
}

func (p *remotePeer) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("transport: nil context.Context in Peer.Each is misuse")
	}
	if fn == nil {
		panic("transport: nil callback in Peer.Each is misuse")
	}
	lOpts := DefaultListRefsOptions()
	lOpts.Wire = p.dialOpts.Wire
	lOpts.Events = p.dialOpts.Events
	if prefix != "" {
		lOpts.RefPrefixes = []string{prefix}
	}
	res, err := p.ListRefs(ctx, lOpts)
	if err != nil {
		return err
	}
	for _, r := range res.Refs {
		if prefix != "" && !strings.HasPrefix(r.Name.String(), prefix) {
			continue
		}
		var val reference.Value
		var vErr error
		switch {
		case r.HasSymref && !r.SymrefTarget.IsZero():
			val, vErr = reference.NewSymbolic(r.SymrefTarget)
		case r.HasPeeled && r.PeeledID.IsSet() && !r.PeeledID.IsNull():
			val, vErr = reference.NewDirectPeeled(r.ID, r.PeeledID)
		case r.ID.IsSet() && !r.ID.IsNull():
			val, vErr = reference.NewDirect(r.ID)
		default:
			continue
		}
		if vErr != nil {
			continue
		}
		if err := fn(reference.Ref{
			Name:          r.Name.String(),
			ValidName:     r.Name,
			Value:         val,
			PeelCertified: r.PeeledCertified,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (p *remotePeer) openConversationLocked(
	ctx context.Context,
	service Service,
	offeredVer ProtocolVersion,
	events EventSink,
) (Conversation, error) {
	if p.closed {
		return nil, NewCarrierFailureError("client", ConversationUnknown, "open", p.addr.Raw(), "peer is closed", nil)
	}
	prog := p.dialOpts.UploadPackProgram
	if service == ServiceReceivePack {
		prog = p.dialOpts.ReceivePackProgram
	}
	ev := events
	if ev == nil {
		ev = p.dialOpts.Events
	}
	sreq := ServiceRequest{
		Address:         p.addr,
		Origin:          p.dialOpts.Origin,
		UserInitiated:   p.dialOpts.UserInitiated,
		Service:         service,
		RemoteProgram:   prog,
		OfferedVersion:  offeredVer,
		ExtraParameters: slices.Clone(p.dialOpts.ExtraParameters),
		Bounds:          p.dialOpts.Bounds,
		AddressFamily:   p.dialOpts.AddressFamily,
		URLPolicy:       p.dialOpts.URLPolicy,
		SchemePolicy:    p.dialOpts.SchemePolicy,
		Credentials:     p.dialOpts.Credentials,
		Events:          ev,
	}
	return p.dialOpts.Carriers.Open(ctx, sreq)
}

func isEstablishedRepoAbsence(err error) bool {
	var cerr *CarrierFailureError
	return errors.As(err, &cerr) && cerr != nil && cerr.RepositoryAbsent
}

func preflightListRefsOptions(op string, defaultSvc Service, listOpts ListRefsOptions) (Service, error) {
	svc := listOpts.Service
	if svc == "" {
		svc = defaultSvc
	}
	if svc == "" {
		svc = ServiceUploadPack
	}
	if !svc.Valid() {
		return svc, &InvalidClientRequestError{
			Op:     op,
			Field:  "Service",
			Value:  string(svc),
			Reason: "Service must be git-upload-pack or git-receive-pack",
		}
	}
	if ov, ok := listOpts.OfferedVersion.Get(); ok && !ov.Valid() {
		return svc, &InvalidClientRequestError{
			Op:     op,
			Field:  "OfferedVersion",
			Value:  ov.String(),
			Reason: "invalid offered protocol version",
		}
	}
	if err := validateServerOptionsList(op, listOpts.ServerOptions); err != nil {
		return svc, err
	}
	if err := validateRefPrefixesList(op, listOpts.RefPrefixes); err != nil {
		return svc, err
	}
	if err := ValidateWireLimits(listOpts.Wire, pktline.DirectionRead, svc, opt.Unset[ProtocolVersion](), "preflight"); err != nil {
		return svc, &InvalidClientRequestError{
			Op:     op,
			Field:  "Wire",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	return svc, nil
}

// ListRefs opens a one-shot conversation to `rawAddress` and returns its
// advertised references, symbolic targets, peeled tag targets, shallow IDs, and
// capabilities without creating a repository or local storage.
func ListRefs(ctx context.Context, rawAddress string, dialOpts DialOptions, listOpts ListRefsOptions) (ListResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ListRefs is misuse")
	}
	svc, err := preflightListRefsOptions("ListRefs", ServiceUploadPack, listOpts)
	if err != nil {
		return ListResult{Service: svc}, err
	}
	peer, err := Dial(ctx, rawAddress, dialOpts)
	if err != nil {
		if isEstablishedRepoAbsence(err) {
			return ListResult{Recognition: RecognitionAbsent, Service: svc}, nil
		}
		return ListResult{Recognition: RecognitionUnknown, Service: svc}, err
	}
	defer func() { _ = peer.Close() }()
	return peer.ListRefs(ctx, listOpts)
}

func (p *remotePeer) ListRefs(ctx context.Context, listOpts ListRefsOptions) (ListResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Peer.ListRefs is misuse")
	}
	svc, err := preflightListRefsOptions("ListRefs", ServiceUploadPack, listOpts)
	if err != nil {
		return ListResult{Service: svc}, err
	}
	wireLim := listOpts.Wire
	if err := ctx.Err(); err != nil {
		return ListResult{Service: svc}, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	evSink := listOpts.Events
	if evSink == nil {
		evSink = p.dialOpts.Events
	}

	offered, hasListVer := listOpts.OfferedVersion.Get()
	if !hasListVer {
		offered = p.dialOpts.OfferedVersion
	}

	// Reuse open continuous Protocol v2 upload-pack session if compatible!
	if svc == ServiceUploadPack && p.v2Up != nil && (!hasListVer || offered == ProtocolV2) {
		res, err := executeV2ListRefsOnSession(ctx, p.v2Up, listOpts, wireLim)
		if err != nil {
			emitRemoteErrorIfPresent(evSink, svc, "ls-refs", err)
			_ = p.v2Up.conv.Close()
			p.v2Up = nil
		}
		return res, err
	}

	// Reuse open helper fallback session when listing the same service!
	if p.helper != nil && p.helperSvc == svc {
		res, hErr := p.helper.ListRefsHelper(ctx, svc, p.format, listOpts)
		if hErr != nil {
			emitRemoteErrorIfPresent(evSink, svc, "list-refs", hErr)
			_ = p.helper.Close()
			p.helper = nil
			p.helperSvc = ""
		} else if res.Format.Valid() && !p.format.Valid() {
			p.format = res.Format
		}
		return res, hErr
	}

	conv, err := p.openConversationLocked(ctx, svc, offered, listOpts.Events)
	if err != nil {
		if res, handled, hErr := p.tryListRefsHelperLocked(ctx, err, svc, listOpts); handled {
			if hErr != nil {
				emitRemoteErrorIfPresent(evSink, svc, "list-refs", hErr)
			} else if res.Format.Valid() && !p.format.Valid() {
				p.format = res.Format
			}
			return res, hErr
		}
		if res, handled, sErr := p.tryListRefsStaticLocked(ctx, err, svc, listOpts); handled {
			if sErr != nil {
				emitRemoteErrorIfPresent(evSink, svc, "list-refs", sErr)
			} else if res.Format.Valid() && !p.format.Valid() {
				p.format = res.Format
			}
			return res, sErr
		}
		emitRemoteErrorIfPresent(evSink, svc, "open", err)
		if isEstablishedRepoAbsence(err) {
			return ListResult{Recognition: RecognitionAbsent, Service: svc}, nil
		}
		return ListResult{Recognition: RecognitionUnknown, Service: svc}, err
	}

	res, keepSession, err := listRefsOverNewConversation(ctx, conv, p.format, svc, listOpts, wireLim)
	if err != nil {
		emitRemoteErrorIfPresent(evSink, svc, "list-refs", err)
		_ = conv.Close()
		if isEstablishedRepoAbsence(err) {
			return ListResult{Recognition: RecognitionAbsent, Service: svc}, nil
		}
		return res, err
	}
	if res.Format.Valid() && !p.format.Valid() {
		p.format = res.Format
	}
	if keepSession != nil && p.v2Up == nil {
		p.v2Up = keepSession
	} else {
		_ = conv.Close()
	}
	return res, nil
}

// ListRefsConversation executes [ListRefsOptions] over an already-open
// [Conversation] without closing `conv`.
func ListRefsConversation(
	ctx context.Context,
	conv Conversation,
	expectedFormat object.Format,
	listOpts ListRefsOptions,
) (ListResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ListRefsConversation is misuse")
	}
	var convSvc Service
	if conv != nil {
		convSvc = conv.Metadata().Service
	}
	if expectedFormat != object.FormatUnset && !expectedFormat.Valid() {
		svc := listOpts.Service
		if svc == "" {
			svc = convSvc
		}
		if svc == "" {
			svc = ServiceUploadPack
		}
		return ListResult{Service: svc}, &InvalidClientRequestError{
			Op:     "ListRefsConversation",
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v", expectedFormat),
		}
	}
	svc, err := preflightListRefsOptions("ListRefsConversation", convSvc, listOpts)
	if err != nil {
		return ListResult{Service: svc}, err
	}
	if conv == nil {
		return ListResult{Service: svc}, &InvalidClientRequestError{
			Op:     "ListRefsConversation",
			Field:  "Conversation",
			Reason: "nil Conversation",
		}
	}
	if err := ctx.Err(); err != nil {
		return ListResult{Service: svc}, err
	}

	res, keepSess, err := listRefsOverNewConversation(ctx, conv, expectedFormat, svc, listOpts, listOpts.Wire)
	if err != nil {
		emitRemoteErrorIfPresent(listOpts.Events, svc, "list-refs", err)
	}
	if keepSess != nil && keepSess.pw != nil {
		// Standalone ListRefsConversation leaves v2 stream clean at command boundary without closing conv.
	}
	return res, err
}

func listRefsOverNewConversation(
	ctx context.Context,
	conv Conversation,
	expectedFormat object.Format,
	svc Service,
	listOpts ListRefsOptions,
	wireLim WireLimits,
) (ListResult, *openV2Session, error) {
	if conv.Kind() == ConversationStateless {
		advR := conv.Advertisement()
		if advR == nil {
			return ListResult{Recognition: RecognitionUnknown, Service: svc}, nil, NewCarrierFailureError("stateless", ConversationStateless, "advertisement", conv.Metadata().Destination, "nil stateless advertisement reader", nil)
		}
		pr, err := NewProtocolReader(advR, svc, opt.Unset[ProtocolVersion](), "advertisement", wireLim)
		if err != nil {
			return ListResult{Recognition: RecognitionUnknown, Service: svc}, nil, err
		}
		ver, err := DiscoverVersion(ctx, pr, svc, wireLim)
		if err != nil {
			return ListResult{Recognition: RecognitionUnknown, Service: svc}, nil, err
		}
		if ver == ProtocolV2 {
			v2Adv, err := ReadV2Advertisement(ctx, pr, svc, expectedFormat, wireLim)
			if err != nil {
				return ListResult{Recognition: RecognitionUnknown, Service: svc, Version: ver, HasVersion: true}, nil, err
			}
			selFmt, err := selectClientWireFormat(expectedFormat, v2Adv.Capabilities, svc, ProtocolV2, "advertisement")
			if err != nil {
				return ListResult{Recognition: RecognitionPresent, Service: svc, Version: ver, HasVersion: true, Capabilities: v2Adv.Capabilities}, nil, err
			}
			sess := &openV2Session{
				conv:   conv,
				adv:    v2Adv,
				format: selFmt,
			}
			res, err := executeV2ListRefsOnSession(ctx, sess, listOpts, wireLim)
			return res, nil, err
		}
		v0Adv, err := ReadV0Advertisement(ctx, pr, svc, ver, expectedFormat, wireLim)
		if err != nil {
			return ListResult{Recognition: RecognitionUnknown, Service: svc, Version: ver, HasVersion: true}, nil, err
		}
		res, err := buildV0ListResult(v0Adv, listOpts)
		return res, nil, err
	}

	// ConversationStream:
	streamR := conv.Reader()
	streamW := conv.Writer()
	if streamR == nil || streamW == nil {
		return ListResult{Recognition: RecognitionUnknown, Service: svc}, nil, NewCarrierFailureError("stream", ConversationStream, "advertisement", conv.Metadata().Destination, "nil stream reader or writer", nil)
	}
	pr, err := NewProtocolReader(streamR, svc, opt.Unset[ProtocolVersion](), "advertisement", wireLim)
	if err != nil {
		return ListResult{Recognition: RecognitionUnknown, Service: svc}, nil, err
	}
	pw, err := NewProtocolWriter(streamW, svc, opt.Unset[ProtocolVersion](), "command", wireLim)
	if err != nil {
		return ListResult{Recognition: RecognitionUnknown, Service: svc}, nil, err
	}
	ver, err := DiscoverVersion(ctx, pr, svc, wireLim)
	if err != nil {
		return ListResult{Recognition: RecognitionUnknown, Service: svc}, nil, err
	}
	if ver == ProtocolV2 {
		v2Adv, err := ReadV2Advertisement(ctx, pr, svc, expectedFormat, wireLim)
		if err != nil {
			return ListResult{Recognition: RecognitionUnknown, Service: svc, Version: ver, HasVersion: true}, nil, err
		}
		selFmt, err := selectClientWireFormat(expectedFormat, v2Adv.Capabilities, svc, ProtocolV2, "advertisement")
		if err != nil {
			return ListResult{Recognition: RecognitionPresent, Service: svc, Version: ver, HasVersion: true, Capabilities: v2Adv.Capabilities}, nil, err
		}
		sess := &openV2Session{
			conv:   conv,
			pr:     pr,
			pw:     pw,
			adv:    v2Adv,
			format: selFmt,
		}
		res, err := executeV2ListRefsOnSession(ctx, sess, listOpts, wireLim)
		if err != nil {
			return res, nil, err
		}
		return res, sess, nil
	}

	v0Adv, err := ReadV0Advertisement(ctx, pr, svc, ver, expectedFormat, wireLim)
	if err != nil {
		return ListResult{Recognition: RecognitionUnknown, Service: svc, Version: ver, HasVersion: true}, nil, err
	}
	// Terminate the v0/v1 listing cleanly with a flush packet!
	_ = pw.WriteFlush(ctx)
	res, err := buildV0ListResult(v0Adv, listOpts)
	return res, nil, err
}

func selectClientWireFormat(
	expected object.Format,
	caps CapabilityList,
	svc Service,
	ver ProtocolVersion,
	phase string,
) (object.Format, error) {
	_, defaultFmt, err := AdvertisedFormats(caps, pktline.DirectionRead, svc, ver, true, phase)
	if err != nil {
		return object.FormatUnset, err
	}
	if expected.Valid() && expected != defaultFmt {
		return object.FormatUnset, &object.FormatMismatchError{
			Expected: expected,
			Actual:   defaultFmt,
		}
	}
	return defaultFmt, nil
}

func buildV0ListResult(adv V0Advertisement, listOpts ListRefsOptions) (ListResult, error) {
	if len(listOpts.ServerOptions) > 0 {
		return ListResult{
			Recognition:  RecognitionPresent,
			Mode:         TransferModeProtocol,
			Service:      adv.Service,
			Version:      adv.Version,
			HasVersion:   true,
			Format:       adv.Format,
			Capabilities: adv.Capabilities,
		}, &CapabilityMissingError{
			Service:    adv.Service,
			Version:    adv.Version,
			HasVersion: true,
			Phase:      "list-refs",
			Feature:    "server-option",
			Advertised: adv.Capabilities,
			Reason:     "protocol v0/v1 does not support server-option",
		}
	}

	var refs []ServedRef
	for _, r := range adv.Refs {
		if !matchesAnyRefPrefix(r.Name.String(), listOpts.RefPrefixes) {
			continue
		}
		sr := ServedRef{
			Name: r.Name,
			ID:   r.ID,
		}
		if listOpts.Symrefs {
			if tgt, ok := adv.SymrefTarget(r.Name); ok {
				sr.SymrefTarget = tgt
				sr.HasSymref = true
			}
		}
		if listOpts.Peel && r.HasPeeled {
			sr.PeeledID = r.PeeledID
			sr.HasPeeled = true
			sr.PeeledCertified = true
		}
		refs = append(refs, sr)
	}
	// Check unborn HEAD symref in v0/v1 capabilities when `Unborn` is requested!
	if listOpts.Unborn && len(adv.Refs) == 0 {
		if headTgt, ok := adv.SymrefTarget(reference.MustNewName("HEAD")); ok && matchesAnyRefPrefix("HEAD", listOpts.RefPrefixes) {
			sr := ServedRef{
				Name:   reference.MustNewName("HEAD"),
				Unborn: true,
			}
			if listOpts.Symrefs {
				sr.SymrefTarget = headTgt
				sr.HasSymref = true
			}
			refs = append(refs, sr)
		}
	}

	agent, _ := adv.Capabilities.Value("agent")
	sid, _ := adv.Capabilities.Value("session-id")
	return ListResult{
		Recognition:  RecognitionPresent,
		Mode:         TransferModeProtocol,
		Service:      adv.Service,
		Version:      adv.Version,
		HasVersion:   true,
		Format:       adv.Format,
		Refs:         refs,
		ExtraHaves:   slices.Clone(adv.ExtraHaves),
		Shallow:      slices.Clone(adv.Shallow),
		Capabilities: adv.Capabilities,
		Agent:        agent,
		SessionID:    sid,
	}, nil
}

func executeV2ListRefsOnSession(
	ctx context.Context,
	sess *openV2Session,
	listOpts ListRefsOptions,
	wireLim WireLimits,
) (ListResult, error) {
	caps := sess.adv.Capabilities
	agent, _ := caps.Value("agent")
	sid, _ := caps.Value("session-id")
	var promRemotes []PromisorRemoteInfo
	if rawProm, ok := caps.Value("promisor-remote"); ok {
		if parsed, pErr := ParsePromisorRemoteCapability(rawProm); pErr == nil {
			promRemotes = parsed
		}
	}

	baseRes := ListResult{
		Recognition:     RecognitionPresent,
		Mode:            TransferModeProtocol,
		Service:         ServiceUploadPack,
		Version:         ProtocolV2,
		HasVersion:      true,
		Format:          sess.format,
		Capabilities:    caps,
		Agent:           agent,
		SessionID:       sid,
		PromisorRemotes: promRemotes,
	}

	if !caps.Has("ls-refs") {
		return baseRes, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "ls-refs",
			Feature:    "ls-refs",
			Advertised: caps,
			Reason:     "server did not advertise ls-refs command",
		}
	}
	if len(listOpts.ServerOptions) > 0 && !caps.Has("server-option") {
		return baseRes, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "ls-refs",
			Feature:    "server-option",
			Advertised: caps,
			Reason:     "server did not advertise server-option capability",
		}
	}

	lsFeats := V2FeatureSet(caps, "ls-refs")
	// In Git Protocol v2, `symrefs`, `peel`, and `ref-prefix` are core `ls-refs`
	// arguments, while `unborn` requires the advertised `ls-refs=unborn` feature!
	lsArgs := V2LsRefsArgs{
		Symrefs: listOpts.Symrefs,
		Peel:    listOpts.Peel,
		Unborn:  listOpts.Unborn && lsFeats["unborn"],
	}
	if len(listOpts.RefPrefixes) > 0 {
		lsArgs.RefPrefixes = slices.Clone(listOpts.RefPrefixes)
	}
	rawArgs, err := EncodeV2LsRefsArgs(lsArgs, caps)
	if err != nil {
		return baseRes, err
	}
	cmdReq := V2CommandRequest{
		Command:       "ls-refs",
		Format:        sess.format,
		ServerOptions: slices.Clone(listOpts.ServerOptions),
		Args:          rawArgs,
	}

	records, err := roundTripV2LsRefs(ctx, sess, cmdReq, lsArgs.Unborn, wireLim)
	if err != nil {
		return baseRes, err
	}

	var outRefs []ServedRef
	for _, rec := range records {
		if !matchesAnyRefPrefix(rec.Name.String(), listOpts.RefPrefixes) {
			continue
		}
		if rec.Unborn && !listOpts.Unborn {
			continue
		}
		sr := ServedRef{
			Name:   rec.Name,
			ID:     rec.ID,
			Unborn: rec.Unborn,
		}
		if listOpts.Symrefs && rec.HasSymref {
			sr.SymrefTarget = rec.SymrefTarget
			sr.HasSymref = true
		}
		if listOpts.Peel && rec.HasPeeled {
			sr.PeeledID = rec.PeeledID
			sr.HasPeeled = true
			sr.PeeledCertified = true
		}
		outRefs = append(outRefs, sr)
	}
	baseRes.Refs = outRefs
	return baseRes, nil
}

func roundTripV2LsRefs(
	ctx context.Context,
	sess *openV2Session,
	cmdReq V2CommandRequest,
	allowUnborn bool,
	wireLim WireLimits,
) ([]V2LsRefRecord, error) {
	if sess.conv.Kind() == ConversationStateless {
		var reqBuf bytes.Buffer
		pw, err := NewProtocolWriter(&reqBuf, ServiceUploadPack, opt.Of(ProtocolV2), "ls-refs", wireLim)
		if err != nil {
			return nil, err
		}
		if err := WriteV2CommandRequest(ctx, pw, cmdReq, sess.adv.Capabilities, wireLim); err != nil {
			return nil, err
		}
		respRC, err := sess.conv.Round(ctx, NewBytesRoundRequest("ls-refs", reqBuf.Bytes(), false))
		if err != nil {
			return nil, err
		}
		defer func() { _ = respRC.Close() }()
		pr, err := NewProtocolReader(respRC, ServiceUploadPack, opt.Of(ProtocolV2), "ls-refs", wireLim)
		if err != nil {
			return nil, err
		}
		return ReadV2LsRefsReply(ctx, pr, sess.format, allowUnborn, wireLim)
	}

	if err := WriteV2CommandRequest(ctx, sess.pw, cmdReq, sess.adv.Capabilities, wireLim); err != nil {
		return nil, err
	}
	return ReadV2LsRefsReply(ctx, sess.pr, sess.format, allowUnborn, wireLim)
}

func matchesAnyRefPrefix(name string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// ObjectInfo queries batch object metadata (`size` and optional `type`) over
// Protocol v2 `object-info` without hydrating object payloads or requiring a
// local repository.
func ObjectInfo(ctx context.Context, rawAddress string, dialOpts DialOptions, infoOpts ObjectInfoOptions) (ObjectInfoResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ObjectInfo is misuse")
	}
	if err := preflightObjectInfoOptions("ObjectInfo", dialOpts.Format, infoOpts); err != nil {
		return ObjectInfoResult{}, err
	}
	peer, err := Dial(ctx, rawAddress, dialOpts)
	if err != nil {
		return ObjectInfoResult{}, err
	}
	defer func() { _ = peer.Close() }()
	return peer.ObjectInfo(ctx, infoOpts)
}

// ObjectInfoConversation executes [ObjectInfoOptions] over an already-open
// Protocol v2 `upload-pack` [Conversation] without closing `conv`.
func ObjectInfoConversation(
	ctx context.Context,
	conv Conversation,
	infoOpts ObjectInfoOptions,
) (ObjectInfoResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ObjectInfoConversation is misuse")
	}
	if err := preflightObjectInfoOptions("ObjectInfoConversation", object.FormatUnset, infoOpts); err != nil {
		return ObjectInfoResult{}, err
	}
	if conv == nil {
		return ObjectInfoResult{}, &InvalidClientRequestError{
			Op:     "ObjectInfoConversation",
			Field:  "Conversation",
			Reason: "nil Conversation",
		}
	}
	if err := ctx.Err(); err != nil {
		return ObjectInfoResult{}, err
	}
	sess, err := openV2UploadSessionFromConv(ctx, conv, infoOpts.Format, infoOpts.Wire)
	if err != nil {
		emitRemoteErrorIfPresent(infoOpts.Events, ServiceUploadPack, "object-info", err)
		return ObjectInfoResult{}, err
	}
	res, err := executeV2ObjectInfoOnSession(ctx, sess, infoOpts, infoOpts.Wire)
	if err != nil {
		emitRemoteErrorIfPresent(infoOpts.Events, ServiceUploadPack, "object-info", err)
	}
	return res, err
}

func preflightObjectInfoOptions(op string, peerFmt object.Format, opts ObjectInfoOptions) error {
	expectedFmt := peerFmt
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return &InvalidClientRequestError{
				Op:     op,
				Field:  "Format",
				Value:  fmt.Sprintf("%v", opts.Format),
				Reason: "invalid object format",
			}
		}
		if expectedFmt.Valid() && opts.Format != expectedFmt {
			return &object.FormatMismatchError{
				Expected: expectedFmt,
				Actual:   opts.Format,
			}
		}
		expectedFmt = opts.Format
	}
	for i, id := range opts.IDs {
		if !id.IsSet() || id.IsNull() || !id.Format().Valid() {
			return &InvalidClientRequestError{
				Op:     op,
				Field:  fmt.Sprintf("IDs[%d]", i),
				Value:  id.String(),
				Reason: "object-info ID must be a valid non-null object ID",
			}
		}
		if expectedFmt.Valid() && id.Format() != expectedFmt {
			return &object.FormatMismatchError{
				Expected: expectedFmt,
				Actual:   id.Format(),
				ID:       id,
			}
		}
		expectedFmt = id.Format()
	}
	if !opts.WantSize && !opts.WantType {
		return &InvalidClientRequestError{
			Op:     op,
			Field:  "WantSize",
			Reason: "at least one of WantSize or WantType must be enabled",
		}
	}
	if err := validateServerOptionsList(op, opts.ServerOptions); err != nil {
		return err
	}
	if err := ValidateWireLimits(opts.Wire, pktline.DirectionRead, ServiceUploadPack, opt.Of(ProtocolV2), "preflight"); err != nil {
		return &InvalidClientRequestError{
			Op:     op,
			Field:  "Wire",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	return nil
}

func (p *remotePeer) ObjectInfo(ctx context.Context, infoOpts ObjectInfoOptions) (ObjectInfoResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in Peer.ObjectInfo is misuse")
	}
	p.mu.Lock()
	peerFmt := p.format
	p.mu.Unlock()

	if err := preflightObjectInfoOptions("ObjectInfo", peerFmt, infoOpts); err != nil {
		return ObjectInfoResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ObjectInfoResult{}, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	evSink := infoOpts.Events
	if evSink == nil {
		evSink = p.dialOpts.Events
	}
	wireLim := infoOpts.Wire

	reqFmt := p.format
	if infoOpts.Format.Valid() {
		reqFmt = infoOpts.Format
	} else if !reqFmt.Valid() && len(infoOpts.IDs) > 0 {
		reqFmt = infoOpts.IDs[0].Format()
	}

	if p.v2Up != nil {
		if reqFmt.Valid() && p.v2Up.format != reqFmt {
			return ObjectInfoResult{}, &object.FormatMismatchError{
				Expected: reqFmt,
				Actual:   p.v2Up.format,
			}
		}
		res, err := executeV2ObjectInfoOnSession(ctx, p.v2Up, infoOpts, wireLim)
		if err != nil {
			emitRemoteErrorIfPresent(evSink, ServiceUploadPack, "object-info", err)
			_ = p.v2Up.conv.Close()
			p.v2Up = nil
		}
		return res, err
	}

	if p.dialOpts.OfferedVersion != ProtocolV2 {
		return ObjectInfoResult{}, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    p.dialOpts.OfferedVersion,
			HasVersion: true,
			Phase:      "object-info",
			Feature:    "object-info",
			Reason:     "object-info requires protocol version 2",
		}
	}

	conv, err := p.openConversationLocked(ctx, ServiceUploadPack, ProtocolV2, infoOpts.Events)
	if err != nil {
		if hErr, handled := rejectHelperObjectInfo(err); handled {
			return ObjectInfoResult{}, hErr
		}
		if sfb, ok := extractStaticFallback(err); ok {
			_ = sfb.Close()
		}
		emitRemoteErrorIfPresent(evSink, ServiceUploadPack, "open", err)
		return ObjectInfoResult{}, err
	}
	sess, err := openV2UploadSessionFromConv(ctx, conv, reqFmt, wireLim)
	if err != nil {
		emitRemoteErrorIfPresent(evSink, ServiceUploadPack, "object-info", err)
		_ = conv.Close()
		return ObjectInfoResult{}, err
	}
	if !p.format.Valid() {
		p.format = sess.format
	}
	res, err := executeV2ObjectInfoOnSession(ctx, sess, infoOpts, wireLim)
	if err != nil {
		emitRemoteErrorIfPresent(evSink, ServiceUploadPack, "object-info", err)
		_ = conv.Close()
		return ObjectInfoResult{}, err
	}
	if conv.Kind() == ConversationStream {
		p.v2Up = sess
	} else {
		_ = conv.Close()
	}
	return res, nil
}

func openV2UploadSessionFromConv(
	ctx context.Context,
	conv Conversation,
	expectedFmt object.Format,
	wireLim WireLimits,
) (*openV2Session, error) {
	if conv.Kind() == ConversationStateless {
		advR := conv.Advertisement()
		if advR == nil {
			return nil, NewCarrierFailureError("stateless", ConversationStateless, "advertisement", conv.Metadata().Destination, "nil stateless advertisement reader", nil)
		}
		pr, err := NewProtocolReader(advR, ServiceUploadPack, opt.Unset[ProtocolVersion](), "advertisement", wireLim)
		if err != nil {
			return nil, err
		}
		ver, err := DiscoverVersion(ctx, pr, ServiceUploadPack, wireLim)
		if err != nil {
			return nil, err
		}
		if ver != ProtocolV2 {
			v0Adv, v0Err := ReadV0Advertisement(ctx, pr, ServiceUploadPack, ver, expectedFmt, wireLim)
			var caps CapabilityList
			if v0Err == nil {
				caps = v0Adv.Capabilities
			}
			return nil, &CapabilityMissingError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "object-info",
				Feature:    "object-info",
				Advertised: caps,
				Reason:     "peer negotiated protocol v0/v1; object-info requires protocol v2",
			}
		}
		v2Adv, err := ReadV2Advertisement(ctx, pr, ServiceUploadPack, expectedFmt, wireLim)
		if err != nil {
			return nil, err
		}
		selFmt, err := selectClientWireFormat(expectedFmt, v2Adv.Capabilities, ServiceUploadPack, ProtocolV2, "advertisement")
		if err != nil {
			return nil, err
		}
		return &openV2Session{
			conv:   conv,
			adv:    v2Adv,
			format: selFmt,
		}, nil
	}

	streamR := conv.Reader()
	streamW := conv.Writer()
	if streamR == nil || streamW == nil {
		return nil, NewCarrierFailureError("stream", ConversationStream, "advertisement", conv.Metadata().Destination, "nil stream reader or writer", nil)
	}
	pr, err := NewProtocolReader(streamR, ServiceUploadPack, opt.Unset[ProtocolVersion](), "advertisement", wireLim)
	if err != nil {
		return nil, err
	}
	pw, err := NewProtocolWriter(streamW, ServiceUploadPack, opt.Unset[ProtocolVersion](), "command", wireLim)
	if err != nil {
		return nil, err
	}
	ver, err := DiscoverVersion(ctx, pr, ServiceUploadPack, wireLim)
	if err != nil {
		return nil, err
	}
	if ver != ProtocolV2 {
		v0Adv, v0Err := ReadV0Advertisement(ctx, pr, ServiceUploadPack, ver, expectedFmt, wireLim)
		var caps CapabilityList
		if v0Err == nil {
			caps = v0Adv.Capabilities
		}
		_ = pw.WriteFlush(ctx)
		return nil, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ver,
			HasVersion: true,
			Phase:      "object-info",
			Feature:    "object-info",
			Advertised: caps,
			Reason:     "peer negotiated protocol v0/v1; object-info requires protocol v2",
		}
	}
	v2Adv, err := ReadV2Advertisement(ctx, pr, ServiceUploadPack, expectedFmt, wireLim)
	if err != nil {
		return nil, err
	}
	selFmt, err := selectClientWireFormat(expectedFmt, v2Adv.Capabilities, ServiceUploadPack, ProtocolV2, "advertisement")
	if err != nil {
		return nil, err
	}
	return &openV2Session{
		conv:   conv,
		pr:     pr,
		pw:     pw,
		adv:    v2Adv,
		format: selFmt,
	}, nil
}

func executeV2ObjectInfoOnSession(
	ctx context.Context,
	sess *openV2Session,
	infoOpts ObjectInfoOptions,
	wireLim WireLimits,
) (ObjectInfoResult, error) {
	caps := sess.adv.Capabilities
	offersCmd, offersSize, offersType := AdvertisedObjectInfoAttributes(caps)
	if !offersCmd {
		return ObjectInfoResult{}, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "object-info",
			Feature:    "object-info",
			Advertised: caps,
			Reason:     "server did not advertise object-info capability",
		}
	}
	if infoOpts.WantSize && !offersSize {
		return ObjectInfoResult{}, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "object-info",
			Feature:    "object-info=size",
			Advertised: caps,
			Reason:     "server did not advertise object-info size attribute",
		}
	}
	if infoOpts.WantType && !offersType {
		return ObjectInfoResult{}, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "object-info",
			Feature:    "object-info=type",
			Advertised: caps,
			Reason:     "server did not advertise object-info type attribute",
		}
	}
	if len(infoOpts.ServerOptions) > 0 && !caps.Has("server-option") {
		return ObjectInfoResult{}, &CapabilityMissingError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "object-info",
			Feature:    "server-option",
			Advertised: caps,
			Reason:     "server did not advertise server-option capability",
		}
	}

	// return empty result without sending an `object-info` command when no IDs are
	// requested!
	if len(infoOpts.IDs) == 0 {
		return ObjectInfoResult{Format: sess.format}, nil
	}

	oiArgs := V2ObjectInfoArgs{
		WantSize: infoOpts.WantSize,
		WantType: infoOpts.WantType,
		IDs:      slices.Clone(infoOpts.IDs),
	}
	rawArgs, err := EncodeV2ObjectInfoArgs(sess.format, oiArgs, caps)
	if err != nil {
		return ObjectInfoResult{}, err
	}
	cmdReq := V2CommandRequest{
		Command:       "object-info",
		Format:        sess.format,
		ServerOptions: slices.Clone(infoOpts.ServerOptions),
		Args:          rawArgs,
	}

	var entries []ObjectInfoEntry
	if sess.conv.Kind() == ConversationStateless {
		var reqBuf bytes.Buffer
		pw, wErr := NewProtocolWriter(&reqBuf, ServiceUploadPack, opt.Of(ProtocolV2), "object-info", wireLim)
		if wErr != nil {
			return ObjectInfoResult{}, wErr
		}
		if wErr := WriteV2CommandRequest(ctx, pw, cmdReq, caps, wireLim); wErr != nil {
			return ObjectInfoResult{}, wErr
		}
		respRC, rErr := sess.conv.Round(ctx, NewBytesRoundRequest("object-info", reqBuf.Bytes(), false))
		if rErr != nil {
			return ObjectInfoResult{}, rErr
		}
		defer func() { _ = respRC.Close() }()
		pr, pErr := NewProtocolReader(respRC, ServiceUploadPack, opt.Of(ProtocolV2), "object-info", wireLim)
		if pErr != nil {
			return ObjectInfoResult{}, pErr
		}
		entries, err = ReadV2ObjectInfoReply(ctx, pr, sess.format, oiArgs, wireLim)
		if err != nil {
			return ObjectInfoResult{}, err
		}
	} else {
		if err := WriteV2CommandRequest(ctx, sess.pw, cmdReq, caps, wireLim); err != nil {
			return ObjectInfoResult{}, err
		}
		entries, err = ReadV2ObjectInfoReply(ctx, sess.pr, sess.format, oiArgs, wireLim)
		if err != nil {
			return ObjectInfoResult{}, err
		}
	}

	byID := make(map[object.ID]ObjectInfoEntry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	items := make([]ObjectInfoItem, len(infoOpts.IDs))
	for i, reqID := range infoOpts.IDs {
		e, ok := byID[reqID]
		if !ok || !e.Available {
			items[i] = ObjectInfoItem{ID: reqID, Available: false}
			continue
		}
		item := ObjectInfoItem{
			ID:        reqID,
			Available: true,
			Size:      e.Size,
			HasSize:   infoOpts.WantSize,
		}
		if infoOpts.WantType && e.Kind.Valid() {
			item.Kind = e.Kind
			item.HasKind = true
		}
		items[i] = item
	}
	return ObjectInfoResult{
		Format: sess.format,
		Items:  items,
	}, nil
}

// NewPeerSizeFetcher adapts `peer`'s Protocol v2 `object-info` capability into
// a [promisor.SizeFetcher] without hydrating object payloads.
func NewPeerSizeFetcher(peer Peer, serverOptions ...string) promisor.SizeFetcher {
	clonedServerOpts := slices.Clone(serverOptions)
	return promisor.SizeFetcherFunc(func(ctx context.Context, ids ...object.ID) (map[object.ID]uint64, error) {
		if ctx == nil {
			panic("transport: nil context.Context in NewPeerSizeFetcher is misuse")
		}
		if peer == nil {
			return nil, &InvalidClientRequestError{
				Op:     "NewPeerSizeFetcher",
				Field:  "Peer",
				Reason: "nil Peer",
			}
		}
		if len(ids) == 0 {
			return nil, ctx.Err()
		}
		oiOpts := DefaultObjectInfoOptions()
		oiOpts.IDs = ids
		oiOpts.WantSize = true
		oiOpts.ServerOptions = slices.Clone(clonedServerOpts)
		res, err := peer.ObjectInfo(ctx, oiOpts)
		if err != nil {
			return nil, err
		}
		out := make(map[object.ID]uint64, len(res.Items))
		for _, it := range res.Items {
			if it.Available && it.HasSize {
				out[it.ID] = it.Size
			}
		}
		return out, nil
	})
}

// LocalPeerOptions configures [Local] over narrow local object, reference,
// pack-publication, shallow, promisor, and graph capabilities paired with
// [DefaultLocalPeerOptions].
type LocalPeerOptions struct {
	Format                  object.Format
	Objects                 object.Reader
	Persister               object.Persister
	Publisher               pack.IndexedPackPublisher
	References              ReferenceSource
	AllReferences           ReferenceSource
	Updater                 reference.Updater
	Shallow                 shallow.Store
	Promisor                promisor.Source
	Worktrees               reference.CheckedOutWorktreeSource
	GraphAccelerator        revision.GraphAccelerator
	ReachabilityAccelerator revision.ObjectReachabilityAccelerator
	SparsePatternParser     pattern.PathPatternParser
	Events                  EventSink
}

// DefaultLocalPeerOptions returns empty default [LocalPeerOptions].
func DefaultLocalPeerOptions() LocalPeerOptions {
	return LocalPeerOptions{}
}

// Local constructs an in-process [Peer] over narrow local object and reference
// capabilities that executes `ListRefs`, `ObjectInfo`, `Fetch`, and `Push`
// directly via object-graph walks without pkt-line wire serialization.
func Local(opts LocalPeerOptions) (Peer, error) {
	var resolvedFmt object.Format
	if opts.Objects != nil {
		storageFmt, compatFmt, isTrans := detectStorageAndCompatFormat(opts.Objects)
		if storageFmt.Valid() {
			resolvedFmt = storageFmt
		}
		if opts.Format.Valid() && isTrans && opts.Format == compatFmt {
			return nil, &object.FormatMismatchError{Expected: storageFmt, Actual: opts.Format}
		}
	}
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return nil, &InvalidClientRequestError{
				Op:     "Local",
				Field:  "Format",
				Reason: fmt.Sprintf("invalid object format %v", opts.Format),
			}
		}
		if resolvedFmt.Valid() && opts.Format != resolvedFmt {
			return nil, &object.FormatMismatchError{Expected: resolvedFmt, Actual: opts.Format}
		}
		resolvedFmt = opts.Format
	}
	for _, refCand := range []reference.Reader{opts.References, opts.AllReferences} {
		if refCand != nil {
			if rf, ok := reference.UnwrapAs[object.Formatter](refCand); ok && rf.Format().Valid() {
				if resolvedFmt.Valid() && rf.Format() != resolvedFmt {
					return nil, &object.FormatMismatchError{Expected: resolvedFmt, Actual: rf.Format()}
				}
				resolvedFmt = rf.Format()
			}
		}
	}
	if !resolvedFmt.Valid() {
		return nil, &InvalidClientRequestError{
			Op:     "Local",
			Field:  "Format",
			Reason: "unable to determine object format from LocalPeerOptions",
		}
	}
	if opts.References == nil && opts.AllReferences == nil && opts.Objects == nil {
		return nil, &InvalidClientRequestError{
			Op:     "Local",
			Field:  "References",
			Reason: "at least one of Objects, References, or AllReferences is required",
		}
	}
	if fn, ok := opts.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
		return nil, &InvalidClientRequestError{
			Op:     "Local",
			Field:  "SparsePatternParser",
			Reason: "typed-nil PathPatternParserFunc",
		}
	}
	opts.Format = resolvedFmt
	return &localPeer{opts: opts}, nil
}

type localPeer struct {
	opts LocalPeerOptions
}

func (p *localPeer) Format() object.Format { return p.opts.Format }

func (p *localPeer) Close() error { return nil }

func (p *localPeer) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("transport: nil context.Context in localPeer.Lookup is misuse")
	}
	refSrc := p.opts.References
	if refSrc == nil {
		refSrc = p.opts.AllReferences
	}
	if refSrc == nil {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return refSrc.Lookup(ctx, name)
}

func (p *localPeer) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("transport: nil context.Context in localPeer.Each is misuse")
	}
	if fn == nil {
		panic("transport: nil callback in localPeer.Each is misuse")
	}
	refSrc := p.opts.References
	if refSrc == nil {
		refSrc = p.opts.AllReferences
	}
	if refSrc == nil {
		return ctx.Err()
	}
	return refSrc.Each(ctx, prefix, fn)
}

func (p *localPeer) ListRefs(ctx context.Context, listOpts ListRefsOptions) (ListResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in localPeer.ListRefs is misuse")
	}
	svc, err := preflightListRefsOptions("ListRefs", ServiceUploadPack, listOpts)
	if err != nil {
		return ListResult{Service: svc}, err
	}
	if err := ctx.Err(); err != nil {
		return ListResult{Service: svc}, err
	}
	refSrc := p.opts.References
	if refSrc == nil {
		refSrc = p.opts.AllReferences
	}
	if refSrc == nil {
		return ListResult{
			Recognition: RecognitionPresent,
			Mode:        TransferModeLocal,
			Service:     svc,
			Format:      p.opts.Format,
		}, nil
	}
	view, err := SnapshotServedView(ctx, p.opts.Format, refSrc, p.opts.Objects, listOpts.Peel, nil)
	if err != nil {
		return ListResult{Recognition: RecognitionUnknown, Mode: TransferModeLocal, Service: svc}, err
	}
	var refs []ServedRef
	for _, r := range view.entries {
		sr := r
		if sr.Unborn && sr.HasSymref && !sr.SymrefTarget.IsZero() && p.opts.AllReferences != nil {
			if res, rErr := reference.ResolveWithOptions(promisor.WithoutFetch(ctx), p.opts.AllReferences, sr.SymrefTarget, reference.ResolveOptions{MaxSymrefDepth: 16}); rErr == nil && !res.Unborn && res.ID.IsSet() {
				sr.ID = res.ID
				sr.Unborn = false
			}
		}
		if !matchesAnyRefPrefix(sr.Name.String(), listOpts.RefPrefixes) {
			continue
		}
		if sr.Unborn && !listOpts.Unborn {
			continue
		}
		if !listOpts.Symrefs {
			sr.SymrefTarget = reference.Name{}
			sr.HasSymref = false
		}
		if !listOpts.Peel {
			sr.PeeledID = object.ID{}
			sr.HasPeeled = false
		}
		refs = append(refs, sr)
	}
	var shIDs []object.ID
	if p.opts.Shallow != nil {
		if sh, sErr := p.opts.Shallow.ShallowBoundary(ctx); sErr == nil {
			shIDs = slices.Clone(sh)
		}
	}
	return ListResult{
		Recognition: RecognitionPresent,
		Mode:        TransferModeLocal,
		Service:     svc,
		Format:      p.opts.Format,
		Refs:        refs,
		Shallow:     shIDs,
	}, nil
}

func (p *localPeer) ObjectInfo(ctx context.Context, infoOpts ObjectInfoOptions) (ObjectInfoResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in localPeer.ObjectInfo is misuse")
	}
	if err := preflightObjectInfoOptions("ObjectInfo", p.opts.Format, infoOpts); err != nil {
		return ObjectInfoResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return ObjectInfoResult{}, err
	}
	if len(infoOpts.IDs) == 0 {
		return ObjectInfoResult{Format: p.opts.Format}, nil
	}
	if p.opts.Objects == nil {
		items := make([]ObjectInfoItem, len(infoOpts.IDs))
		for i, id := range infoOpts.IDs {
			items[i] = ObjectInfoItem{ID: id, Available: false}
		}
		return ObjectInfoResult{Format: p.opts.Format, Items: items}, nil
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	objs := p.opts.Objects
	if p.opts.Promisor != nil {
		objs = wrapReaderWithAccelerators(objs, nil, nil, p.opts.Promisor)
	}
	items := make([]ObjectInfoItem, len(infoOpts.IDs))
	for i, id := range infoOpts.IDs {
		obj, err := objs.Object(noFetchCtx, id)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
				items[i] = ObjectInfoItem{ID: id, Available: false}
				continue
			}
			return ObjectInfoResult{}, err
		}
		it := ObjectInfoItem{
			ID:        id,
			Available: true,
		}
		if infoOpts.WantType {
			it.Kind = obj.Kind()
			it.HasKind = true
		}
		if infoOpts.WantSize {
			sz, sErr := obj.Size(noFetchCtx)
			if sErr != nil {
				if errors.Is(sErr, object.ErrNotFound) || errors.Is(sErr, promisor.ErrPromised) {
					items[i] = ObjectInfoItem{ID: id, Available: false}
					continue
				}
				return ObjectInfoResult{}, sErr
			}
			it.Size = uint64(sz)
			it.HasSize = true
		}
		items[i] = it
	}
	return ObjectInfoResult{Format: p.opts.Format, Items: items}, nil
}

// PromisorAcceptPolicy selects which server-advertised promisor remotes a
// Protocol v2 client accepts (`promisor.acceptFromServer`).
type PromisorAcceptPolicy uint8

const (
	// PromisorAcceptNone rejects all server-advertised promisor remotes.
	PromisorAcceptNone PromisorAcceptPolicy = 0
	// PromisorAcceptAll accepts all server-advertised promisor remotes passing URL validation.
	PromisorAcceptAll PromisorAcceptPolicy = 1
	// PromisorAcceptKnownName accepts server-advertised promisor remotes matching a configured local remote name.
	PromisorAcceptKnownName PromisorAcceptPolicy = 2
	// PromisorAcceptKnownURL accepts server-advertised promisor remotes matching a configured URL or allow-URL rule.
	PromisorAcceptKnownURL PromisorAcceptPolicy = 3
)

// Valid reports whether p is a defined [PromisorAcceptPolicy] constant.
func (p PromisorAcceptPolicy) Valid() bool {
	return p <= PromisorAcceptKnownURL
}

// String returns "none", "all", "knownName", or "knownUrl".
func (p PromisorAcceptPolicy) String() string {
	switch p {
	case PromisorAcceptNone:
		return "none"
	case PromisorAcceptAll:
		return "all"
	case PromisorAcceptKnownName:
		return "knownName"
	case PromisorAcceptKnownURL:
		return "knownUrl"
	default:
		return fmt.Sprintf("PromisorAcceptPolicy(%d)", p)
	}
}

// PromisorField identifies an optional promisor-remote capability field
// (`partialCloneFilter` or `token`) for check/store rules.
type PromisorField uint8

const (
	// PromisorFieldPartialCloneFilter identifies the partialCloneFilter capability attribute.
	PromisorFieldPartialCloneFilter PromisorField = 1
	// PromisorFieldToken identifies the token capability attribute.
	PromisorFieldToken PromisorField = 2
)

// Valid reports whether f is `PromisorFieldPartialCloneFilter` or `PromisorFieldToken`.
func (f PromisorField) Valid() bool {
	return f == PromisorFieldPartialCloneFilter || f == PromisorFieldToken
}

// String returns "partialCloneFilter" or "token".
func (f PromisorField) String() string {
	switch f {
	case PromisorFieldPartialCloneFilter:
		return "partialCloneFilter"
	case PromisorFieldToken:
		return "token"
	default:
		return fmt.Sprintf("PromisorField(%d)", f)
	}
}

// ConfiguredPromisorRemote describes one locally configured remote supplied as
// pure value input to [EvaluatePromisorAcceptance].
type ConfiguredPromisorRemote struct {
	Name               string
	URL                string
	Promisor           bool
	PartialCloneFilter string
	Token              string
}

// PromisorAllowURLRule represents one validated `[<LocalName>=]<URLPattern>`
// entry for `promisor.acceptFromServerUrl`.
type PromisorAllowURLRule struct {
	LocalName  string
	URLPattern string
}

// PromisorConfigField identifies which per-remote configuration setting a
// [ProposedPromisorEdit] targets without encoding `.gitconfig` dotted key
// syntax in Tier 1.
type PromisorConfigField uint8

const (
	// PromisorConfigURL identifies the remote URL configuration field.
	PromisorConfigURL PromisorConfigField = 1
	// PromisorConfigPromisor identifies the remote promisor boolean configuration field.
	PromisorConfigPromisor PromisorConfigField = 2
	// PromisorConfigAdvertisedAs identifies the remote advertised-name configuration field.
	PromisorConfigAdvertisedAs PromisorConfigField = 3
	// PromisorConfigPartialCloneFilter identifies the remote partial-clone filter configuration field.
	PromisorConfigPartialCloneFilter PromisorConfigField = 4
	// PromisorConfigToken identifies the remote promisor token configuration field.
	PromisorConfigToken PromisorConfigField = 5
)

// Valid reports whether f is a defined non-zero [PromisorConfigField].
func (f PromisorConfigField) Valid() bool {
	return f >= PromisorConfigURL && f <= PromisorConfigToken
}

// String returns the canonical per-remote setting name ("url", "promisor",
// "advertisedAs", "partialCloneFilter", or "token").
func (f PromisorConfigField) String() string {
	switch f {
	case PromisorConfigURL:
		return "url"
	case PromisorConfigPromisor:
		return "promisor"
	case PromisorConfigAdvertisedAs:
		return "advertisedAs"
	case PromisorConfigPartialCloneFilter:
		return "partialCloneFilter"
	case PromisorConfigToken:
		return "token"
	default:
		return fmt.Sprintf("PromisorConfigField(%d)", f)
	}
}

// ProposedPromisorEdit describes one typed per-remote configuration mutation
// proposed by [EvaluatePromisorAcceptance] without mutating configuration
// directly.
type ProposedPromisorEdit struct {
	RemoteName string
	Field      PromisorConfigField
	Value      string
}

// PromisorNameGenerator derives a candidate local remote base name from a
// server-advertised promisor remote URL when an allowlist rule does not
// specify an explicit local name.
type PromisorNameGenerator interface {
	GeneratePromisorName(advertisedURL string) (string, bool)
}

// PromisorNameGeneratorFunc adapts a plain function to [PromisorNameGenerator].
type PromisorNameGeneratorFunc func(advertisedURL string) (string, bool)

// GeneratePromisorName invokes f(advertisedURL), returning ("", false) when f is nil.
func (f PromisorNameGeneratorFunc) GeneratePromisorName(advertisedURL string) (string, bool) {
	if f == nil {
		return "", false
	}
	return f(advertisedURL)
}

// DefaultPromisorNameGenerator returns the built-in [PromisorNameGenerator]
// that derives a sanitized `"promisor-<slug>"` base name from the normalized
// host, optional port, and path of an advertised promisor URL.
func DefaultPromisorNameGenerator() PromisorNameGenerator {
	return PromisorNameGeneratorFunc(defaultPromisorBaseName)
}

// PromisorAcceptOptions configures [EvaluatePromisorAcceptance] using plain
// scalar and slice fields paired with [DefaultPromisorAcceptOptions].
type PromisorAcceptOptions struct {
	Format        object.Format
	Policy        PromisorAcceptPolicy
	AllowURLs     []PromisorAllowURLRule
	CheckFields   []PromisorField
	StoreFields   []PromisorField
	GlobCompiler  pattern.GlobCompiler
	NameGenerator PromisorNameGenerator
	Events        EventSink
}

// DefaultPromisorAcceptOptions returns default [PromisorAcceptOptions]
// (`PromisorAcceptNone`, rejecting all server-advertised promisors unless
// explicitly allowed; `Format` unset so `Fetch` uses the negotiated repository
// format and standalone calls default to `object.SHA1`).
func DefaultPromisorAcceptOptions() PromisorAcceptOptions {
	return PromisorAcceptOptions{
		Policy: PromisorAcceptNone,
	}
}

// AcceptedPromisorRemote describes one advertised promisor remote accepted by
// [EvaluatePromisorAcceptance] along with its resolved local remote name.
type AcceptedPromisorRemote struct {
	AdvertisedName string
	LocalName      string
	URL            string
	Filter         string
	Token          string
	AutoCreated    bool
}

// PromisorAcceptResult holds the accepted promisor remotes, wire reply names,
// and proposed configuration edits returned by [EvaluatePromisorAcceptance].
type PromisorAcceptResult struct {
	Accepted      []AcceptedPromisorRemote
	ReplyNames    []string
	ProposedEdits []ProposedPromisorEdit
}

func hasASCIIControl(s string) bool {
	for i := range len(s) {
		if s[i] < 32 || s[i] == 127 {
			return true
		}
	}
	return false
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[\\")
}

func isValidLocalRemoteName(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.ContainsAny(name, " ~^:?*[\\") || hasASCIIControl(name) {
		return false
	}
	for comp := range strings.SplitSeq(name, "/") {
		if comp == "" || strings.HasPrefix(comp, ".") || strings.HasSuffix(comp, ".lock") {
			return false
		}
	}
	return true
}

func compilePromisorComponentMatcher(expr string, compiler pattern.GlobCompiler) (pattern.Matcher, bool, error) {
	if compiler != nil {
		m, err := compiler.CompileGlob(expr, pattern.GlobOptions{})
		if err != nil {
			return nil, false, err
		}
		return m, m != nil, nil
	}
	if hasGlobMeta(expr) {
		return nil, false, nil
	}
	return pattern.Func(func(in string) bool { return in == expr }), true, nil
}

const maxPromisorNameAttempts = 32

func defaultPromisorBaseName(advURL string) (string, bool) {
	if advURL == "" || hasASCIIControl(advURL) {
		return "", false
	}
	u, err := urlpolicy.NormalizeURL(advURL)
	if err != nil {
		return "", false
	}
	var parts []string
	if h := u.Host(); h != "" {
		parts = append(parts, h)
	}
	if p := u.Port(); p != "" {
		parts = append(parts, p)
	}
	if pathPart := u.Path(); pathPart != "" {
		p := strings.TrimRight(pathPart, "/")
		p = strings.TrimSuffix(p, ".git")
		if p != "" {
			parts = append(parts, p)
		}
	}
	raw := strings.Join(parts, "-")
	var san strings.Builder
	prevDash := true
	for i := range len(raw) {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			san.WriteByte(c)
			prevDash = false
			continue
		}
		if !prevDash {
			san.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.TrimSuffix(san.String(), "-")
	if slug == "" {
		return "", false
	}
	name := "promisor-" + slug
	if !isValidLocalRemoteName(name) {
		return "", false
	}
	return name, true
}

// EvaluatePromisorAcceptance decides which server-advertised promisor remotes
// to accept and returns the wire reply names and proposed configuration edits
// without mutating any repository or configuration.
func EvaluatePromisorAcceptance(
	advertised []PromisorRemoteInfo,
	configured []ConfiguredPromisorRemote,
	opts PromisorAcceptOptions,
) PromisorAcceptResult {
	filterFmt := opts.Format
	if !filterFmt.Valid() {
		filterFmt = object.SHA1
	}
	emitNotice := func(msg string) {
		emitEvent(opts.Events, Event{
			Kind:    EventNotice,
			Service: ServiceUploadPack,
			Phase:   "promisor-accept",
			Message: []byte(msg),
		})
	}

	type compiledAllowRule struct {
		localName   string
		scheme      string
		port        string
		hostMatcher pattern.Matcher
		pathMatcher pattern.Matcher
	}
	var validRules []compiledAllowRule
	for _, r := range opts.AllowURLs {
		if r.LocalName != "" && !isValidLocalRemoteName(r.LocalName) {
			emitNotice(fmt.Sprintf("ignoring invalid remote name %q in promisor URL allowlist", r.LocalName))
			continue
		}
		if r.URLPattern == "" || hasASCIIControl(r.URLPattern) {
			emitNotice(fmt.Sprintf("ignoring invalid URL pattern %q in promisor URL allowlist", urlpolicy.RedactURL(r.URLPattern)))
			continue
		}
		pat, err := urlpolicy.NormalizeURLPattern(r.URLPattern)
		if err != nil {
			emitNotice(fmt.Sprintf("ignoring invalid URL pattern %q in promisor URL allowlist: %v", urlpolicy.RedactURL(r.URLPattern), err))
			continue
		}
		hostM, okH, errH := compilePromisorComponentMatcher(pat.Host(), opts.GlobCompiler)
		pathM, okP, errP := compilePromisorComponentMatcher(pat.Path(), opts.GlobCompiler)
		if errH != nil || errP != nil {
			compErr := cmp.Or(errH, errP)
			emitNotice(fmt.Sprintf("ignoring invalid glob URL pattern %q in promisor URL allowlist: %v", urlpolicy.RedactURL(r.URLPattern), compErr))
			continue
		}
		if !okH || !okP {
			emitNotice(fmt.Sprintf("ignoring glob URL pattern %q in promisor URL allowlist: GlobCompiler is required for wildcards", urlpolicy.RedactURL(r.URLPattern)))
			continue
		}
		validRules = append(validRules, compiledAllowRule{
			localName:   r.LocalName,
			scheme:      pat.Scheme(),
			port:        pat.Port(),
			hostMatcher: hostM,
			pathMatcher: pathM,
		})
	}

	matchAllowURL := func(rawURL string) (*compiledAllowRule, bool) {
		if rawURL == "" || hasASCIIControl(rawURL) {
			return nil, false
		}
		u, err := urlpolicy.NormalizeURL(rawURL)
		if err != nil {
			return nil, false
		}
		scheme := u.Scheme()
		port := u.Port()
		host := u.Host()
		pathPart := u.Path()
		// Reject percent-encoded path separators or NULs (`%2F`, `%5C`, `%00`) in
		// server-advertised promisor URLs so proxy/gateway path decoding cannot
		// smuggle `..%2F` across prefix allowlists.
		if strings.Contains(pathPart, "%2F") || strings.Contains(pathPart, "%5C") || strings.Contains(pathPart, "%00") {
			return nil, false
		}
		for i := range validRules {
			rule := &validRules[i]
			if rule.scheme != scheme || rule.port != port {
				continue
			}
			if rule.hostMatcher.Match(host) && rule.pathMatcher.Match(pathPart) {
				return rule, true
			}
		}
		return nil, false
	}

	promisorByName := make(map[string]ConfiguredPromisorRemote, len(configured))
	var configuredPromisors []ConfiguredPromisorRemote
	urlByRemoteName := make(map[string]string, len(configured))
	for _, c := range configured {
		if c.Name != "" && c.URL != "" {
			urlByRemoteName[c.Name] = c.URL
			if !strings.HasPrefix(c.Name, "/") && (c.Promisor || c.PartialCloneFilter != "") {
				promisorByName[c.Name] = c
				configuredPromisors = append(configuredPromisors, c)
			}
		}
	}

	checkFieldMatches := func(f PromisorField, adv PromisorRemoteInfo, c ConfiguredPromisorRemote) bool {
		switch f {
		case PromisorFieldPartialCloneFilter:
			return adv.PartialCloneFilter != "" && adv.PartialCloneFilter == c.PartialCloneFilter
		case PromisorFieldToken:
			return adv.Token != "" && adv.Token == c.Token
		default:
			return false
		}
	}

	checkFieldsAgainstOne := func(adv PromisorRemoteInfo, c ConfiguredPromisorRemote) bool {
		for _, f := range opts.CheckFields {
			if !checkFieldMatches(f, adv, c) {
				return false
			}
		}
		return true
	}

	checkFieldsAgainstAny := func(adv PromisorRemoteInfo) bool {
		for _, f := range opts.CheckFields {
			matchedAny := false
			for _, c := range configuredPromisors {
				if checkFieldMatches(f, adv, c) {
					matchedAny = true
					break
				}
			}
			if !matchedAny {
				return false
			}
		}
		return true
	}

	nameGen := opts.NameGenerator
	if nameGen == nil {
		nameGen = DefaultPromisorNameGenerator()
	}

	var res PromisorAcceptResult
	for _, adv := range advertised {
		if adv.Name == "" || adv.URL == "" {
			emitNotice("ignoring advertised promisor remote with empty name or URL")
			continue
		}

		cfg, isKnown := promisorByName[adv.Name]
		localName := adv.Name
		autoCreated := false

		if !isKnown {
			if rule, ok := matchAllowURL(adv.URL); ok {
				baseName := rule.localName
				if baseName == "" {
					var genOK bool
					baseName, genOK = nameGen.GeneratePromisorName(adv.URL)
					if !genOK || !isValidLocalRemoteName(baseName) {
						emitNotice(fmt.Sprintf("unable to derive local remote name from advertised URL %q", urlpolicy.RedactURL(adv.URL)))
						continue
					}
				}
				chosen := ""
				reuseExisting := false
				for i := range maxPromisorNameAttempts {
					cand := baseName
					if i > 0 {
						cand = baseName + "-" + strconv.Itoa(i)
					}
					existingURL, exists := urlByRemoteName[cand]
					if !exists {
						chosen = cand
						break
					}
					if existingURL == adv.URL {
						chosen = cand
						reuseExisting = true
						break
					}
				}
				if chosen == "" {
					emitNotice(fmt.Sprintf("unable to allocate a unique local remote name for advertised promisor URL %q based on %q", urlpolicy.RedactURL(adv.URL), baseName))
					continue
				}
				localName = chosen
				autoCreated = !reuseExisting
				urlByRemoteName[chosen] = adv.URL
				if !reuseExisting {
					res.ProposedEdits = append(res.ProposedEdits, ProposedPromisorEdit{
						RemoteName: chosen,
						Field:      PromisorConfigURL,
						Value:      adv.URL,
					})
				}
				res.ProposedEdits = append(res.ProposedEdits,
					ProposedPromisorEdit{RemoteName: chosen, Field: PromisorConfigPromisor, Value: "true"},
					ProposedPromisorEdit{RemoteName: chosen, Field: PromisorConfigAdvertisedAs, Value: adv.Name},
				)
			} else if opts.Policy == PromisorAcceptAll {
				if !checkFieldsAgainstAny(adv) {
					continue
				}
			} else {
				continue
			}
		} else {
			_, urlAllowed := matchAllowURL(adv.URL)
			acceptedKnown := false
			switch {
			case cfg.URL == adv.URL && urlAllowed:
				acceptedKnown = checkFieldsAgainstOne(adv, cfg)
			case opts.Policy == PromisorAcceptAll:
				acceptedKnown = checkFieldsAgainstOne(adv, cfg)
			case opts.Policy == PromisorAcceptKnownName:
				acceptedKnown = checkFieldsAgainstOne(adv, cfg)
			case opts.Policy == PromisorAcceptKnownURL:
				if cfg.URL != adv.URL {
					emitNotice(fmt.Sprintf("known remote %q has URL %q instead of advertised %q; rejecting", adv.Name, urlpolicy.RedactURL(cfg.URL), urlpolicy.RedactURL(adv.URL)))
					continue
				}
				acceptedKnown = checkFieldsAgainstOne(adv, cfg)
			default:
				if cfg.URL != adv.URL && len(validRules) > 0 {
					emitNotice(fmt.Sprintf("known remote %q has URL %q instead of advertised %q; rejecting", adv.Name, urlpolicy.RedactURL(cfg.URL), urlpolicy.RedactURL(adv.URL)))
				}
				continue
			}
			if !acceptedKnown {
				continue
			}
		}

		res.Accepted = append(res.Accepted, AcceptedPromisorRemote{
			AdvertisedName: adv.Name,
			LocalName:      localName,
			URL:            adv.URL,
			Filter:         adv.PartialCloneFilter,
			Token:          adv.Token,
			AutoCreated:    autoCreated,
		})
		res.ReplyNames = append(res.ReplyNames, adv.Name)

		// propose field edits ONLY for promisor remotes already configured before this
		// exchange!
		if preCfg, existedBefore := promisorByName[localName]; existedBefore && isKnown {
			for _, sf := range opts.StoreFields {
				switch sf {
				case PromisorFieldPartialCloneFilter:
					if adv.PartialCloneFilter != "" && adv.PartialCloneFilter != preCfg.PartialCloneFilter {
						if _, fErr := revision.ParseFilterSpec(context.Background(), filterFmt, adv.PartialCloneFilter, revision.DefaultParseFilterOptions()); fErr != nil {
							emitNotice(fmt.Sprintf("invalid filter %q for remote %q will not be stored", adv.PartialCloneFilter, localName))
							continue
						}
						emitNotice(fmt.Sprintf("storing partialCloneFilter %q for remote %q", adv.PartialCloneFilter, localName))
						res.ProposedEdits = append(res.ProposedEdits, ProposedPromisorEdit{
							RemoteName: localName,
							Field:      PromisorConfigPartialCloneFilter,
							Value:      adv.PartialCloneFilter,
						})
						preCfg.PartialCloneFilter = adv.PartialCloneFilter
						promisorByName[localName] = preCfg
					}
				case PromisorFieldToken:
					if adv.Token != "" && adv.Token != preCfg.Token {
						if hasASCIIControl(adv.Token) {
							emitNotice(fmt.Sprintf("invalid token containing control character for remote %q will not be stored", localName))
							continue
						}
						emitNotice(fmt.Sprintf("storing new token for remote %q", localName))
						res.ProposedEdits = append(res.ProposedEdits, ProposedPromisorEdit{
							RemoteName: localName,
							Field:      PromisorConfigToken,
							Value:      adv.Token,
						})
						preCfg.Token = adv.Token
						promisorByName[localName] = preCfg
					}
				}
			}
		}
	}
	return res
}

// ResolveAutoFilterSpec resolves a client `auto` object filter after capability
// exchange to the `combine:` of the accepted promisor remotes' advertised
// filters that parse, skipping unparsable or `"auto"` filters with a notice,
// and returning `("", false)` when none remain.
func ResolveAutoFilterSpec(format object.Format, accepted []AcceptedPromisorRemote, events EventSink) (string, bool) {
	if !format.Valid() {
		format = object.SHA1
	}
	var parsed []revision.ObjectFilter
	var rawValid []string
	for _, a := range accepted {
		if a.Filter == "" {
			continue
		}
		if a.Filter == "auto" {
			emitEvent(events, Event{
				Kind:    EventNotice,
				Service: ServiceUploadPack,
				Phase:   "filter-auto",
				Message: []byte(fmt.Sprintf("skipping recursive 'auto' filter from promisor remote %q", a.AdvertisedName)),
			})
			continue
		}
		f, err := revision.ParseFilterSpec(context.Background(), format, a.Filter, revision.DefaultParseFilterOptions())
		if err != nil {
			emitEvent(events, Event{
				Kind:    EventNotice,
				Service: ServiceUploadPack,
				Phase:   "filter-auto",
				Message: []byte(fmt.Sprintf("skipping invalid filter %q from promisor remote %q: %v", a.Filter, a.AdvertisedName, err)),
			})
			continue
		}
		parsed = append(parsed, f)
		rawValid = append(rawValid, a.Filter)
	}
	if len(parsed) == 0 {
		return "", false
	}
	if len(parsed) == 1 {
		if canonical, err := revision.FormatFilterSpec(parsed[0]); err == nil {
			return canonical, true
		}
		return rawValid[0], true
	}
	comb, err := revision.FilterCombine(parsed...)
	if err != nil {
		emitEvent(events, Event{
			Kind:    EventNotice,
			Service: ServiceUploadPack,
			Phase:   "filter-auto",
			Message: []byte(fmt.Sprintf("unable to combine promisor filters: %v", err)),
		})
		return "", false
	}
	spec, err := revision.FormatFilterSpec(comb)
	if err != nil {
		return "", false
	}
	return spec, true
}
