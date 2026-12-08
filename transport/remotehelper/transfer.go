package remotehelper

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/iobound"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/fastimport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

const gitInfiniteDepth = 2147483647

// ConfigChangeOp classifies a configuration edit written by a remote helper
// into its private repository view's local configuration file.
type ConfigChangeOp uint8

const (
	// ConfigChangeSet replaces a configuration key with a single value.
	ConfigChangeSet ConfigChangeOp = 0
	// ConfigChangeAdd appends an entry to a multi-valued configuration key.
	ConfigChangeAdd ConfigChangeOp = 1
	// ConfigChangeUnset removes a single matching configuration entry.
	ConfigChangeUnset ConfigChangeOp = 2
	// ConfigChangeUnsetAll removes all entries for a configuration key.
	ConfigChangeUnsetAll ConfigChangeOp = 3
)

// Valid reports whether op is a defined [ConfigChangeOp] constant.
func (op ConfigChangeOp) Valid() bool {
	return op <= ConfigChangeUnsetAll
}

// String returns "set", "add", "unset", or "unset-all".
func (op ConfigChangeOp) String() string {
	switch op {
	case ConfigChangeSet:
		return "set"
	case ConfigChangeAdd:
		return "add"
	case ConfigChangeUnset:
		return "unset"
	case ConfigChangeUnsetAll:
		return "unset-all"
	default:
		return fmt.Sprintf("ConfigChangeOp(%d)", op)
	}
}

// HelperConfigChange describes one configuration change made by a helper inside
// its private repository view.
type HelperConfigChange struct {
	Op    ConfigChangeOp
	Key   string
	Value string
}

// QuarantinePackItem holds a random-access reader, byte size, and optional
// sidecars of one packfile written by a helper into its quarantine `pack/`
// directory.
//
// Nil IdxBytes, RevBytes, or MtimesBytes slices indicate absent index or
// sidecar files; non-nil slices (including empty slices) indicate present
// files.
type QuarantinePackItem struct {
	Stem        string
	PackPath    string
	IdxPath     string
	Pack        io.ReaderAt
	PackSize    int64
	IdxBytes    []byte
	RevBytes    []byte
	MtimesBytes []byte
	Promisor    bool
}

// QuarantineLooseItem holds the claimed ID, relative path, and random-access
// zlib-compressed reader of one loose object file written by a helper into its
// quarantine object directory.
type QuarantineLooseItem struct {
	ID   object.ID
	Path string
	Data io.ReaderAt
	Size int64
}

// DirectoryQuarantineReceipt summarizes all quarantine packs, loose objects,
// modified private shallow file bytes (nil when unchanged, non-nil empty slice
// when emptied or removed), and configuration diffs observed in a helper's
// private repository view after exit.
type DirectoryQuarantineReceipt struct {
	Packs         []QuarantinePackItem
	Loose         []QuarantineLooseItem
	ShallowBytes  []byte
	ConfigChanges []HelperConfigChange
}

// VerificationBounds configures finite byte and delta bounds for physical
// verification of quarantine packs, loose objects, and private shallow files,
// paired with [DefaultVerificationBounds].
type VerificationBounds struct {
	MaxPackBytes        uint64
	MaxObjectBytes      uint64
	MaxDeltaResultBytes uint64
	MaxDeltaChainDepth  uint64
	MaxWorkspaceBytes   uint64
	MaxShallowBytes     int
}

// DefaultVerificationBounds returns standard finite [VerificationBounds].
func DefaultVerificationBounds() VerificationBounds {
	return VerificationBounds{
		MaxPackBytes:        2 << 30,
		MaxObjectBytes:      512 << 20,
		MaxDeltaResultBytes: 512 << 20,
		MaxDeltaChainDepth:  500,
		MaxWorkspaceBytes:   512 << 20,
		MaxShallowBytes:     16 << 20,
	}
}

// DirectoryQuarantineRequest describes the repository view and quarantine
// environment needed for one `fetch` or `push` helper invocation.
//
// A nil ObservedShallow slice indicates that no in-memory shallow source was
// observed; a non-nil slice (including an empty slice) records the observed
// shallow boundary.
type DirectoryQuarantineRequest struct {
	Format          object.Format
	RemoteName      string
	ForPush         bool
	ObservedShallow []object.ID
	LocalReferences transport.ReferenceSource
	MarksHostPaths  map[string]string
	ProtocolVersion transport.ProtocolVersion
}

// DirectoryQuarantineSession manages the lifetime of one transfer-owned
// quarantine object directory and private Git-readable repository view.
type DirectoryQuarantineSession interface {
	WorkingDir() string
	PrivateGitDir() string
	Environment(baseEnv []string) []string
	InspectReceipt(ctx context.Context, bounds VerificationBounds) (DirectoryQuarantineReceipt, error)
	ApplyConfigChanges(ctx context.Context) ([]HelperConfigChange, error)
	Discard() error
}

// DirectoryQuarantineProvider opens private directory-backed quarantine views
// for `fetch` and `push` helper commands.
type DirectoryQuarantineProvider interface {
	OpenDirectoryQuarantine(ctx context.Context, req DirectoryQuarantineRequest) (DirectoryQuarantineSession, error)
}

// DirectoryQuarantineProviderFunc adapts a plain function to
// [DirectoryQuarantineProvider].
type DirectoryQuarantineProviderFunc func(ctx context.Context, req DirectoryQuarantineRequest) (DirectoryQuarantineSession, error)

// OpenDirectoryQuarantine invokes f(ctx, req), returning a directory
// [*transport.CapabilityMissingError] when f is nil.
func (f DirectoryQuarantineProviderFunc) OpenDirectoryQuarantine(ctx context.Context, req DirectoryQuarantineRequest) (DirectoryQuarantineSession, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in DirectoryQuarantineProviderFunc.OpenDirectoryQuarantine is misuse")
	}
	if f == nil {
		svc := transport.ServiceUploadPack
		if req.ForPush {
			svc = transport.ServiceReceivePack
		}
		return nil, &transport.CapabilityMissingError{
			Service: svc,
			Phase:   "quarantine",
			Feature: "directory",
			Reason:  "nil DirectoryQuarantineProviderFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, req)
}

// MarksAuthority authorizes helper-advertised `import-marks` and `export-marks`
// paths and loads/saves persistent marks without letting an advertisement grant
// file access on its own.
type MarksAuthority interface {
	ResolveMarksPath(ctx context.Context, advertisedPath string, forExport bool) (resolvedKey string, hostVisiblePath string, err error)
	LoadMarks(ctx context.Context, resolvedKey string, format object.Format) (marks map[uint64]object.ID, exists bool, err error)
	SaveMarks(ctx context.Context, resolvedKey string, format object.Format, marks map[uint64]object.ID) error
}

type fastImportMarksAdapter struct {
	auth      MarksAuthority
	format    object.Format
	deferSave bool
	saved     map[string]map[uint64]object.ID
}

func (a *fastImportMarksAdapter) ReadMarks(ctx context.Context, rawPath string, _ bool, ignoreMissing bool) ([]byte, bool, error) {
	key, _, err := a.auth.ResolveMarksPath(ctx, rawPath, false)
	if err != nil {
		return nil, false, err
	}
	m, exists, err := a.auth.LoadMarks(ctx, key, a.format)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		if ignoreMissing {
			return nil, false, nil
		}
		return nil, true, nil
	}
	return fastimport.FormatMarks(m), true, nil
}

func (a *fastImportMarksAdapter) WriteMarks(ctx context.Context, rawPath string, _ bool, data []byte) error {
	key, _, err := a.auth.ResolveMarksPath(ctx, rawPath, true)
	if err != nil {
		return err
	}
	parsed, err := fastimport.ParseMarks(a.format, data)
	if err != nil {
		return err
	}
	if !a.deferSave {
		if err := a.auth.SaveMarks(ctx, key, a.format, parsed); err != nil {
			return err
		}
	}
	if a.saved == nil {
		a.saved = make(map[string]map[uint64]object.ID)
	}
	a.saved[key] = maps.Clone(parsed)
	return nil
}

// DownloadApproval describes an approved caller-owned download path and
// optional non-empty `<path>.temp` partial-download continuation path for
// `get`.
type DownloadApproval struct {
	HostPath string
	TempPath string
}

// DownloadAuthority approves caller-owned destination paths for helper `get`
// operations.
type DownloadAuthority interface {
	ApproveDownload(ctx context.Context, callerPath string) (DownloadApproval, error)
}

// DownloadAuthorityFunc adapts a plain function to [DownloadAuthority].
type DownloadAuthorityFunc func(ctx context.Context, callerPath string) (DownloadApproval, error)

// ApproveDownload invokes f(ctx, callerPath), failing when f is nil.
func (f DownloadAuthorityFunc) ApproveDownload(ctx context.Context, callerPath string) (DownloadApproval, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in DownloadAuthorityFunc.ApproveDownload is misuse")
	}
	if f == nil {
		return DownloadApproval{}, &HelperFailureError{
			Phase:  "get",
			Reason: "no DownloadAuthority configured for helper get",
		}
	}
	if err := ctx.Err(); err != nil {
		return DownloadApproval{}, err
	}
	return f(ctx, callerPath)
}

// HelperSessionOptions configures remote-helper subprocess execution,
// quarantine/marks/download authorities, local reference coordination, and
// control/stream/verification bounds without duplicating client `FetchOptions`
// or `PushOptions` fields, paired with [DefaultHelperSessionOptions].
type HelperSessionOptions struct {
	RemoteName          string
	WorkingDir          string
	GitDir              string
	BaseEnv             []string
	Authorizer          transport.ProgramAuthorizer
	Streamer            transport.ProcessStreamer
	DirectoryQuarantine DirectoryQuarantineProvider
	Marks               MarksAuthority
	Downloads           DownloadAuthority
	LocalReferences     transport.ReferenceSource
	Updater             reference.Updater
	Validator           reference.Validator
	Worktrees           reference.CheckedOutWorktreeSource
	Clock               object.Clock
	Committer           opt.Val[object.Identity]
	SignatureFormats    []signature.Format
	ControlBounds       ControlBounds
	StreamBounds        fastimport.StreamBounds
	Verification        VerificationBounds
	Verbosity           int
	Progress            bool
	QuoteNonASCII       bool
	CheckConnectivity   bool
}

// DefaultHelperSessionOptions returns standard [HelperSessionOptions]
// (`Verbosity: 1`, `CheckConnectivity: true`, [DefaultControlBounds],
// [fastimport.DefaultStreamBounds], and [DefaultVerificationBounds]).
func DefaultHelperSessionOptions() HelperSessionOptions {
	return HelperSessionOptions{
		ControlBounds:     DefaultControlBounds(),
		StreamBounds:      fastimport.DefaultStreamBounds(),
		Verification:      DefaultVerificationBounds(),
		Verbosity:         1,
		CheckConnectivity: true,
	}
}

func helperSessionToCarrierOptions(h HelperSessionOptions) CarrierOptions {
	return CarrierOptions{
		RemoteName:          h.RemoteName,
		WorkingDir:          h.WorkingDir,
		GitDir:              h.GitDir,
		BaseEnv:             slices.Clone(h.BaseEnv),
		Authorizer:          h.Authorizer,
		Streamer:            h.Streamer,
		DirectoryQuarantine: h.DirectoryQuarantine,
		Marks:               h.Marks,
		Downloads:           h.Downloads,
		LocalReferences:     h.LocalReferences,
		Updater:             h.Updater,
		Validator:           h.Validator,
		Worktrees:           h.Worktrees,
		Clock:               h.Clock,
		Committer:           h.Committer,
		SignatureFormats:    slices.Clone(h.SignatureFormats),
		ControlBounds:       h.ControlBounds,
		StreamBounds:        h.StreamBounds,
		Verification:        h.Verification,
		Verbosity:           h.Verbosity,
		Progress:            h.Progress,
		QuoteNonASCII:       h.QuoteNonASCII,
		CheckConnectivity:   h.CheckConnectivity,
	}
}

// CarrierOptions configures [NewCarrier] over narrow process, quarantine,
// marks, download, object, and reference capabilities paired with
// [DefaultCarrierOptions].
type CarrierOptions struct {
	RemoteName             string
	WorkingDir             string
	GitDir                 string
	BaseEnv                []string
	Authorizer             transport.ProgramAuthorizer
	Streamer               transport.ProcessStreamer
	DirectoryQuarantine    DirectoryQuarantineProvider
	Marks                  MarksAuthority
	Downloads              DownloadAuthority
	Format                 object.Format
	Objects                object.Reader
	Persister              object.Persister
	Publisher              pack.IndexedPackPublisher
	LocalReferences        transport.ReferenceSource
	Updater                reference.Updater
	Validator              reference.Validator
	Worktrees              reference.CheckedOutWorktreeSource
	Shallow                shallow.Store
	Promisor               promisor.Persister
	Clock                  object.Clock
	Committer              opt.Val[object.Identity]
	SignatureFormats       []signature.Format
	ControlBounds          ControlBounds
	StreamBounds           fastimport.StreamBounds
	Verification           VerificationBounds
	Verbosity              int
	Progress               bool
	QuoteNonASCII          bool
	CheckConnectivity      bool
	DisableCommandFallback bool
}

// DefaultCarrierOptions returns standard [CarrierOptions] (`Verbosity: 1`,
// `CheckConnectivity: true`, [DefaultControlBounds],
// [fastimport.DefaultStreamBounds], and [DefaultVerificationBounds]).
func DefaultCarrierOptions() CarrierOptions {
	return CarrierOptions{
		ControlBounds:     DefaultControlBounds(),
		StreamBounds:      fastimport.DefaultStreamBounds(),
		Verification:      DefaultVerificationBounds(),
		Verbosity:         1,
		CheckConnectivity: true,
	}
}

type helperSession struct {
	mu              sync.Mutex
	helperShort     string
	program         string
	args            []string
	rawDest         string
	service         transport.Service
	req             transport.ServiceRequest
	opts            CarrierOptions
	proc            transport.RunningProcess
	stdinDL         *iobound.DeadlineWriter
	ctrl            *HelperControlReader
	caps            CapabilitySet
	inQuarantine    bool
	quarSess        DirectoryQuarantineSession
	lastList        *ListResponse
	lastListForPush bool
	handedOff       bool
	closed          bool
}

type sessionBoundedWriter struct {
	ctx   context.Context
	sess  *helperSession
	phase string
}

func (w sessionBoundedWriter) Write(p []byte) (int, error) {
	if w.sess == nil || w.sess.proc == nil || w.sess.proc.Stdin() == nil {
		return 0, transport.NewCarrierFailureError("helper", transport.ConversationUnknown, w.phase, "", "nil helper stdin", nil)
	}
	idle := w.sess.idleTimeout()
	if idle <= 0 {
		cerr := transport.NewCarrierFailureError(w.sess.helperShort, transport.ConversationUnknown, w.phase, w.sess.rawDest, "zero IdleTimeout permits no waiting", nil)
		cerr.Bound = transport.CarrierLimitIdle
		cerr.IdleBound = idle
		return 0, cerr
	}
	n, err := w.sess.stdinDL.WriteContext(w.ctx, idle, p)
	if err != nil {
		if w.ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return n, w.ctx.Err()
		}
		if errors.Is(err, iobound.ErrIdleTimeout) {
			cerr := transport.NewCarrierFailureError(w.sess.helperShort, transport.ConversationUnknown, w.phase, w.sess.rawDest, "helper stdin write timed out", err)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = idle
			return n, cerr
		}
	}
	return n, err
}

type sessionBoundedReader struct {
	ctx   context.Context
	sess  *helperSession
	phase string
}

func (r sessionBoundedReader) Read(p []byte) (int, error) {
	if r.sess == nil || r.sess.ctrl == nil || r.sess.proc == nil || r.sess.proc.Stdout() == nil {
		return 0, transport.NewCarrierFailureError("helper", transport.ConversationUnknown, r.phase, "", "nil helper stdout", nil)
	}
	idle := r.sess.idleTimeout()
	if idle <= 0 {
		cerr := transport.NewCarrierFailureError(r.sess.helperShort, transport.ConversationUnknown, r.phase, r.sess.rawDest, "zero IdleTimeout permits no waiting", nil)
		cerr.Bound = transport.CarrierLimitIdle
		cerr.IdleBound = idle
		return 0, cerr
	}
	n, err := r.sess.ctrl.ensureDeadlineReader().ReadContext(r.ctx, idle, p)
	if err != nil {
		if r.ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return n, r.ctx.Err()
		}
		if errors.Is(err, iobound.ErrIdleTimeout) {
			cerr := transport.NewCarrierFailureError(r.sess.helperShort, transport.ConversationUnknown, r.phase, r.sess.rawDest, "helper stdout read timed out", err)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = idle
			return n, cerr
		}
	}
	return n, err
}

func (s *helperSession) idleTimeout() time.Duration {
	idle := s.opts.ControlBounds.IdleTimeout
	if s.req.Bounds.IdleTimeout > 0 && (idle <= 0 || s.req.Bounds.IdleTimeout < idle) {
		idle = s.req.Bounds.IdleTimeout
	}
	return idle
}

func (s *helperSession) stdinWriter(ctx context.Context, phase string) io.Writer {
	return sessionBoundedWriter{ctx: ctx, sess: s, phase: phase}
}

func (s *helperSession) stdoutReader(ctx context.Context, phase string) io.Reader {
	return sessionBoundedReader{ctx: ctx, sess: s, phase: phase}
}

func startHelperSession(
	ctx context.Context,
	opts CarrierOptions,
	req transport.ServiceRequest,
	quarSess DirectoryQuarantineSession,
) (*helperSession, error) {
	prog, args, helperShort, err := HelperInvocationArgs(opts.RemoteName, req.Address)
	if err != nil {
		return nil, err
	}
	if err := ValidateControlBounds(opts.ControlBounds, helperShort, "open"); err != nil {
		return nil, err
	}

	var env []string
	workDir := opts.WorkingDir
	if quarSess != nil {
		env = BuildHelperEnvironment(quarSess.Environment(opts.BaseEnv), quarSess.PrivateGitDir())
		workDir = quarSess.WorkingDir()
	} else {
		env = BuildHelperEnvironment(opts.BaseEnv, opts.GitDir)
	}

	procReq := transport.ProcessRequest{
		Program:    prog,
		Args:       args,
		Env:        env,
		WorkingDir: workDir,
		Role:       "remote-helper",
	}
	proc, err := transport.StartAuthorizedHelperProcess(ctx, procReq, opts.Authorizer, opts.Streamer, helperShort, req.Address.Raw())
	if err != nil {
		return nil, err
	}

	ctrl := NewHelperControlReader(proc.Stdout(), helperShort, opts.ControlBounds)
	ctrl.attachProcess(proc, req.Service, req.Address.Raw(), req.Events)

	sess := &helperSession{
		helperShort: helperShort,
		program:     prog,
		args:        args,
		rawDest:     req.Address.Raw(),
		service:     req.Service,
		req:         req,
		opts:        opts,
		proc:        proc,
		stdinDL: iobound.NewDeadlineWriter(proc.Stdin(), iobound.WriterOptions{
			Persistent:  true,
			OwnedCloser: proc,
		}),
		ctrl:         ctrl,
		inQuarantine: quarSess != nil,
		quarSess:     quarSess,
	}

	if err := writeAllControl(ctx, sess.stdinWriter(ctx, "capabilities"), helperShort, "capabilities", req.Address.Raw(), []byte("capabilities\n")); err != nil {
		_ = sess.abortAndClose(ctx)
		return nil, err
	}
	caps, err := readCapabilitiesFromControl(ctx, ctrl)
	if err != nil {
		_ = sess.abortAndClose(ctx)
		return nil, err
	}
	sess.caps = caps

	// Send standard optional session options (`progress`, `verbosity`, `family`)
	// when `option` is advertised.
	if caps.Option {
		_, _ = sess.sendOptionLocked(ctx, "progress", strconv.FormatBool(opts.Progress), false)
		_, _ = sess.sendOptionLocked(ctx, "verbosity", strconv.Itoa(opts.Verbosity), false)
		switch req.AddressFamily {
		case transport.AddressFamilyIPv4:
			if err := sess.requireOptionLocked(ctx, "family", "ipv4"); err != nil {
				_ = sess.abortAndClose(ctx)
				return nil, err
			}
		case transport.AddressFamilyIPv6:
			if err := sess.requireOptionLocked(ctx, "family", "ipv6"); err != nil {
				_ = sess.abortAndClose(ctx)
				return nil, err
			}
		}
	} else if req.AddressFamily == transport.AddressFamilyIPv4 || req.AddressFamily == transport.AddressFamilyIPv6 {
		_ = sess.abortAndClose(ctx)
		return nil, &transport.CapabilityMissingError{
			Service: req.Service,
			Phase:   "option",
			Feature: "family",
			Reason:  fmt.Sprintf("remote helper %q does not advertise option capability for %s", helperShort, req.AddressFamily),
		}
	}

	return sess, nil
}

func (s *helperSession) emitNotice(phase, msg string) {
	ev := s.req.Events
	if ev == nil {
		return
	}
	if fn, ok := ev.(transport.EventSinkFunc); ok && fn == nil {
		return
	}
	ev.OnEvent(transport.Event{
		Kind:    transport.EventNotice,
		Service: s.service,
		Carrier: s.helperShort,
		Phase:   phase,
		Message: []byte(urlpolicy.RedactInlineURLs(msg)),
	})
}

func (s *helperSession) sendOptionLocked(ctx context.Context, name, val string, required bool) (OptionReply, error) {
	if !s.caps.Option {
		if required {
			return OptionReply{}, transport.NewCarrierFailureError(s.helperShort, transport.ConversationUnknown, "option", s.rawDest, fmt.Sprintf("helper %q does not advertise option capability for required option %q", s.helperShort, name), nil)
		}
		s.emitNotice("option", fmt.Sprintf("helper %q does not support optional %s", s.helperShort, name))
		return OptionReply{Status: OptionUnsupported}, nil
	}
	rawCmd, err := FormatOptionCommand(name, val, s.opts.QuoteNonASCII)
	if err != nil {
		return OptionReply{}, err
	}
	if err := writeAllControl(ctx, s.stdinWriter(ctx, "option"), s.helperShort, "option", s.rawDest, rawCmd); err != nil {
		return OptionReply{}, err
	}
	rep, err := readOptionReplyFromControl(ctx, s.ctrl)
	if err != nil {
		return OptionReply{}, err
	}
	if rep.Status != OptionAccepted {
		if required {
			reason := fmt.Sprintf("helper %q did not accept required option %s (%s)", s.helperShort, name, rep.Status)
			if rep.Message != "" {
				reason = fmt.Sprintf("%s: %s", reason, rep.Message)
			}
			return rep, transport.NewCarrierFailureError(s.helperShort, transport.ConversationUnknown, "option", s.rawDest, reason, nil)
		}
		s.emitNotice("option", fmt.Sprintf("helper %q reported %s for option %s", s.helperShort, rep.Status, name))
	}
	return rep, nil
}

func (s *helperSession) requireOptionLocked(ctx context.Context, name, val string) error {
	_, err := s.sendOptionLocked(ctx, name, val, true)
	return err
}

func (s *helperSession) abortAndClose(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeControlProcessLocked(ctx, true)
}

func (s *helperSession) closeControlProcessLocked(ctx context.Context, discardQuarantine bool) error {
	if s.closed {
		return nil
	}
	s.closed = true
	var exitErr error
	if s.proc != nil && !s.handedOff {
		// Send terminating blank line when still in control mode, bounded by IdleTimeout.
		if s.stdinDL != nil && ctx.Err() == nil && s.opts.ControlBounds.IdleTimeout > 0 {
			_, _ = s.stdinDL.WriteContext(ctx, s.opts.ControlBounds.IdleTimeout, []byte("\n"))
		}
		if s.proc.Stdin() != nil {
			_ = s.proc.Stdin().Close()
		}
		code, wErr, timedOut := transport.WaitHelperProcessBounded(ctx, s.proc, s.opts.ControlBounds.IdleTimeout)
		_ = s.ctrl.chargeStderr("close")
		_ = s.proc.Close()
		if s.stdinDL != nil {
			s.stdinDL.JoinInFlight()
		}
		if s.ctrl != nil {
			s.ctrl.stopWorker()
		}
		if timedOut {
			cerr := transport.NewCarrierFailureError(s.helperShort, transport.ConversationUnknown, "close", s.rawDest, "timed out waiting for helper exit", wErr)
			cerr.Bound = transport.CarrierLimitIdle
			cerr.IdleBound = s.opts.ControlBounds.IdleTimeout
			exitErr = cerr
		} else if wErr != nil || code != 0 {
			cerr := transport.NewCarrierFailureError(s.helperShort, transport.ConversationUnknown, "close", s.rawDest, "remote helper exited unsuccessfully", wErr)
			cerr.ExitCode = code
			cerr.HasExitCode = true
			exitErr = cerr
		}
	}
	if discardQuarantine && s.quarSess != nil {
		if dErr := s.quarSess.Discard(); dErr != nil && exitErr == nil {
			exitErr = dErr
		}
		s.quarSess = nil
	}
	return exitErr
}

func (s *helperSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeControlProcessLocked(context.Background(), true)
}

// NewCarrier constructs a [transport.Carrier] for explicit `<name>::<address>`
// and `<scheme>://` remote helpers, attempting `connect` or eligible
// `stateless-connect` first and returning [*transport.HelperFallbackError] for
// command-mode `fetch`, `push`, `import`, or `export` transfers when no wire
// conversation is established.
func NewCarrier(opts CarrierOptions) transport.Carrier {
	return transport.CarrierFunc(func(ctx context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		if ctx == nil {
			panic("remotehelper: nil context.Context in Carrier.Open is misuse")
		}
		if err := transport.ValidateCarrierBounds(req.Bounds, "helper", "open", req.Address.Raw()); err != nil {
			return nil, err
		}
		_, _, helperShort, aErr := HelperInvocationArgs(opts.RemoteName, req.Address)
		if aErr != nil {
			return nil, aErr
		}
		if len(req.Address.Raw()) > req.Bounds.MaxAddressBytes {
			cerr := transport.NewCarrierFailureError(helperShort, transport.ConversationUnknown, "address", req.Address.Raw(), "address length exceeds MaxAddressBytes", nil)
			cerr.Bound = transport.CarrierLimitAddressBytes
			cerr.Limit = int64(req.Bounds.MaxAddressBytes)
			cerr.Observed = int64(len(req.Address.Raw()))
			return nil, cerr
		}
		if !req.Service.Valid() {
			return nil, transport.NewCarrierFailureError(helperShort, transport.ConversationUnknown, "open", req.Address.Raw(), fmt.Sprintf("invalid service %q", req.Service), nil)
		}
		if !req.OfferedVersion.Valid() {
			return nil, transport.NewCarrierFailureError(helperShort, transport.ConversationUnknown, "open", req.Address.Raw(), fmt.Sprintf("invalid offered version %s", req.OfferedVersion), nil)
		}
		if !req.AddressFamily.Valid() {
			return nil, transport.NewCarrierFailureError(helperShort, transport.ConversationUnknown, "open", req.Address.Raw(), fmt.Sprintf("invalid address family %v", req.AddressFamily), nil)
		}
		if err := ValidateControlBounds(opts.ControlBounds, helperShort, "open"); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if req.Origin.Kind != "" {
			if err := urlpolicy.Check(ctx, req.URLPolicy, urlpolicy.URLCheckRequest{
				Target: req.Address.Raw(),
				Origin: req.Origin,
			}); err != nil {
				return nil, err
			}
		}
		if req.SchemePolicy != nil {
			schemeKey := req.Address.PolicyScheme()
			if req.Address.Kind() == transport.AddressHelper {
				schemeKey = strings.ToLower(req.Address.Helper())
			}
			if !req.SchemePolicy.AllowScheme(transport.SchemeCheckRequest{
				Scheme:        strings.ToLower(schemeKey),
				UserInitiated: req.UserInitiated,
			}) {
				return nil, transport.NewCarrierFailureError(helperShort, transport.ConversationUnknown, "scheme-policy", req.Address.Raw(), fmt.Sprintf("protocol %q is not allowed", schemeKey), nil)
			}
		}

		sess, err := startHelperSession(ctx, opts, req, nil)
		if err != nil {
			return nil, err
		}

		// Optional `servpath` before connect.
		defaultProg := string(req.Service)
		if req.RemoteProgram != "" && req.RemoteProgram != defaultProg {
			_, _ = sess.sendOptionLocked(ctx, "servpath", req.RemoteProgram, false)
		}

		// 1. Prefer `connect`, otherwise `stateless-connect` for v2 upload-pack or
		// upload-archive.
		if sess.caps.Connect {
			if wErr := WriteConnectCommand(ctx, sess.stdinWriter(ctx, "connect"), false, req.Service); wErr != nil {
				_ = sess.abortAndClose(ctx)
				return nil, wErr
			}
			rep, rErr := readConnectReplyFromControl(ctx, sess.ctrl)
			if rErr != nil {
				_ = sess.abortAndClose(ctx)
				return nil, rErr
			}
			if rep.Connected {
				sess.mu.Lock()
				sess.handedOff = true
				sess.ctrl.stopWorker()
				sess.stdinDL.Stop()
				sess.mu.Unlock()
				return transport.NewHelperStreamConversation(
					helperShort, req.Service, req.Address.Raw(), sess.proc, nil, req.Bounds, req.Events,
				), nil
			}
		} else if sess.caps.StatelessConnect &&
			req.OfferedVersion == transport.ProtocolV2 &&
			(req.Service == transport.ServiceUploadPack || req.Service == transport.ServiceUploadArchive) {
			if wErr := WriteConnectCommand(ctx, sess.stdinWriter(ctx, "connect"), true, req.Service); wErr != nil {
				_ = sess.abortAndClose(ctx)
				return nil, wErr
			}
			rep, rErr := readConnectReplyFromControl(ctx, sess.ctrl)
			if rErr != nil {
				_ = sess.abortAndClose(ctx)
				return nil, rErr
			}
			if rep.Connected {
				sess.mu.Lock()
				sess.handedOff = true
				sess.ctrl.stopWorker()
				sess.stdinDL.Stop()
				sess.mu.Unlock()
				return openStatelessHelperConversation(ctx, helperShort, req.Service, req.Address.Raw(), sess.proc, req.Bounds, req.Events)
			}
		}

		// 2. Archive never falls back to command transfers!
		if req.Service == transport.ServiceUploadArchive {
			_ = sess.abortAndClose(ctx)
			return nil, transport.NewCarrierFailureError(
				helperShort,
				transport.ConversationUnknown,
				"connect",
				req.Address.Raw(),
				fmt.Sprintf("remote helper %q does not offer a git-upload-archive connection", helperShort),
				nil,
			)
		}
		if opts.DisableCommandFallback {
			_ = sess.abortAndClose(ctx)
			return nil, transport.NewCarrierFailureError(
				helperShort,
				transport.ConversationUnknown,
				"connect",
				req.Address.Raw(),
				fmt.Sprintf("remote helper %q did not establish a protocol conversation", helperShort),
				nil,
			)
		}

		return nil, &transport.HelperFallbackError{
			Helper:      helperShort,
			Destination: req.Address.Raw(),
			Service:     req.Service,
			Handler:     sess,
		}
	})
}

func (s *helperSession) selectHelperModeLocked(svc transport.Service) (transport.HelperCommandMode, error) {
	switch svc {
	case transport.ServiceUploadPack:
		if s.caps.Fetch {
			return transport.HelperModeFetch, nil
		}
		if s.caps.Import || s.caps.BidiImport {
			return transport.HelperModeImport, nil
		}
		return transport.HelperModeNone, &transport.CapabilityMissingError{
			Service: svc,
			Phase:   "capabilities",
			Feature: "fetch",
			Reason:  fmt.Sprintf("remote helper %q advertises neither fetch nor import", s.helperShort),
		}
	case transport.ServiceReceivePack:
		if s.caps.Push {
			return transport.HelperModePush, nil
		}
		if s.caps.Export {
			return transport.HelperModeExport, nil
		}
		return transport.HelperModeNone, &transport.CapabilityMissingError{
			Service: svc,
			Phase:   "capabilities",
			Feature: "push",
			Reason:  fmt.Sprintf("remote helper %q advertises neither push nor export", s.helperShort),
		}
	default:
		return transport.HelperModeNone, &transport.CapabilityMissingError{
			Service: svc,
			Phase:   "capabilities",
			Feature: string(svc),
			Reason:  fmt.Sprintf("remote helper command transfers do not support service %q", svc),
		}
	}
}

func (s *helperSession) resolveMarksHostPathsLocked(ctx context.Context) (map[string]string, string, string, error) {
	if !s.caps.HasImportMarks && !s.caps.HasExportMarks {
		return nil, "", "", nil
	}
	if s.opts.Marks == nil {
		return nil, "", "", &HelperFailureError{
			Helper: s.helperShort,
			Phase:  "marks",
			Reason: "remote helper advertised marks capability without caller MarksAuthority",
		}
	}
	hostPaths := make(map[string]string, 2)
	var impKey, expKey string
	if s.caps.HasImportMarks {
		k, hp, err := s.opts.Marks.ResolveMarksPath(ctx, s.caps.ImportMarks, false)
		if err != nil {
			return nil, "", "", WrapHelperCodecError(err, s.helperShort, "marks")
		}
		impKey = k
		if hp != "" {
			hostPaths[s.caps.ImportMarks] = hp
		}
	}
	if s.caps.HasExportMarks {
		k, hp, err := s.opts.Marks.ResolveMarksPath(ctx, s.caps.ExportMarks, true)
		if err != nil {
			return nil, "", "", WrapHelperCodecError(err, s.helperShort, "marks")
		}
		expKey = k
		if hp != "" {
			hostPaths[s.caps.ExportMarks] = hp
		}
	}
	return hostPaths, impKey, expKey, nil
}

func (s *helperSession) ensureQuarantineSessionLocked(
	ctx context.Context,
	format object.Format,
	forPush bool,
	observedShallow []object.ID,
) error {
	if s.inQuarantine {
		return nil
	}
	svc := transport.ServiceUploadPack
	if forPush {
		svc = transport.ServiceReceivePack
	}
	if s.opts.DirectoryQuarantine == nil {
		return &transport.CapabilityMissingError{
			Service: svc,
			Phase:   "quarantine",
			Feature: "directory",
			Reason:  "helper fetch and push commands require directory-backed object storage",
		}
	}
	if fn, ok := s.opts.DirectoryQuarantine.(DirectoryQuarantineProviderFunc); ok && fn == nil {
		return &transport.CapabilityMissingError{
			Service: svc,
			Phase:   "quarantine",
			Feature: "directory",
			Reason:  "nil DirectoryQuarantineProviderFunc",
		}
	}

	marksHost, _, _, mErr := s.resolveMarksHostPathsLocked(ctx)
	if mErr != nil {
		return mErr
	}

	// Close the non-quarantined probe session cleanly before opening the
	// quarantined transfer session.
	_ = s.closeControlProcessLocked(ctx, false)

	qSess, qErr := s.opts.DirectoryQuarantine.OpenDirectoryQuarantine(ctx, DirectoryQuarantineRequest{
		Format:          format,
		RemoteName:      s.opts.RemoteName,
		ForPush:         forPush,
		ObservedShallow: slices.Clone(observedShallow),
		LocalReferences: s.opts.LocalReferences,
		MarksHostPaths:  marksHost,
		ProtocolVersion: s.req.OfferedVersion,
	})
	if qErr != nil {
		return WrapHelperCodecError(qErr, s.helperShort, "quarantine")
	}

	restarted, rErr := startHelperSession(ctx, s.opts, s.req, qSess)
	if rErr != nil {
		_ = qSess.Discard()
		return WrapHelperCodecError(rErr, s.helperShort, "quarantine")
	}

	s.proc = restarted.proc
	s.stdinDL = restarted.stdinDL
	s.ctrl = restarted.ctrl
	s.caps = restarted.caps
	s.inQuarantine = true
	s.quarSess = qSess
	s.closed = false
	s.handedOff = false
	s.lastList = nil
	s.lastListForPush = false
	return nil
}

func (s *helperSession) obtainListLocked(
	ctx context.Context,
	svc transport.Service,
	expectedFmt object.Format,
) (ListResponse, transport.HelperCommandMode, error) {
	mode, mErr := s.selectHelperModeLocked(svc)
	if mErr != nil {
		return ListResponse{}, transport.HelperModeNone, mErr
	}
	wantForPush := svc == transport.ServiceReceivePack && s.caps.Push
	if s.lastList != nil && s.lastListForPush == wantForPush {
		return *s.lastList, mode, nil
	}
	return s.executeListLocked(ctx, svc, expectedFmt)
}

func (s *helperSession) executeListLocked(
	ctx context.Context,
	svc transport.Service,
	expectedFmt object.Format,
) (ListResponse, transport.HelperCommandMode, error) {
	mode, mErr := s.selectHelperModeLocked(svc)
	if mErr != nil {
		return ListResponse{}, transport.HelperModeNone, mErr
	}

	if s.caps.ObjectFormat && s.caps.Option {
		_, _ = s.sendOptionLocked(ctx, "object-format", "true", false)
	}

	// `list for-push` when `push` is advertised for push, using `list` for
	// export-only helpers as Git does!
	forPush := svc == transport.ServiceReceivePack && s.caps.Push
	if err := WriteListCommand(ctx, s.stdinWriter(ctx, "list"), forPush); err != nil {
		return ListResponse{}, mode, WrapHelperCodecError(err, s.helperShort, "list")
	}
	listResp, err := readListResponseFromControl(ctx, s.ctrl, expectedFmt)
	if err != nil {
		return ListResponse{}, mode, WrapHelperCodecError(err, s.helperShort, "list")
	}
	s.lastList = &listResp
	s.lastListForPush = forPush
	return listResp, mode, nil
}

func (s *helperSession) ListRefsHelper(
	ctx context.Context,
	svc transport.Service,
	expectedFormat object.Format,
	opts transport.ListRefsOptions,
) (transport.ListResult, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in ListRefsHelper is misuse")
	}
	if len(opts.ServerOptions) > 0 {
		return transport.ListResult{
			Recognition: transport.RecognitionUnknown,
			Mode:        transport.TransferModeHelper,
			Service:     svc,
		}, &transport.CapabilityMissingError{
			Service: svc,
			Phase:   "list-refs",
			Feature: "server-option",
			Reason:  "remote helper line protocol does not support server-option",
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	effFmt := cmp.Or(expectedFormat, s.opts.Format)
	listResp, mode, err := s.executeListLocked(ctx, svc, effFmt)
	if err != nil {
		return transport.ListResult{
			Recognition: transport.RecognitionUnknown,
			Mode:        transport.TransferModeHelper,
			HelperMode:  mode,
			Service:     svc,
		}, err
	}

	allRefs := listResp.ToServedRefs()
	var filtered []transport.ServedRef
	for _, sr := range allRefs {
		if sr.Unborn && !opts.Unborn {
			continue
		}
		if !matchesAnyPrefix(sr.Name.String(), opts.RefPrefixes) {
			continue
		}
		if !opts.Symrefs {
			sr.SymrefTarget = reference.Name{}
			sr.HasSymref = false
		}
		if !opts.Peel {
			sr.PeeledID = object.ID{}
			sr.HasPeeled = false
			sr.PeeledCertified = false
		}
		filtered = append(filtered, sr)
	}

	return transport.ListResult{
		Recognition: transport.RecognitionPresent,
		Mode:        transport.TransferModeHelper,
		HelperMode:  mode,
		Service:     svc,
		Format:      listResp.Format,
		Refs:        filtered,
	}, nil
}

func matchesAnyPrefix(name string, prefixes []string) bool {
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

// FetchHelper executes a `helper fetch` or `helper import` (`bidi-import`)
// transfer for [transport.Peer.Fetch].
func (s *helperSession) FetchHelper(
	ctx context.Context,
	expectedFormat object.Format,
	opts transport.FetchOptions,
) (transport.FetchResult, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in FetchHelper is misuse")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	mode, mErr := s.selectHelperModeLocked(transport.ServiceUploadPack)
	if mErr != nil {
		return transport.FetchResult{Mode: transport.TransferModeHelper}, mErr
	}
	if len(opts.ServerOptions) > 0 {
		return transport.FetchResult{Mode: transport.TransferModeHelper, HelperMode: mode}, &transport.CapabilityMissingError{
			Service: transport.ServiceUploadPack,
			Phase:   "fetch",
			Feature: "server-option",
			Reason:  "remote helper line protocol does not support server-option",
		}
	}
	effFmt := cmp.Or(expectedFormat, s.opts.Format)
	res, _, _, err := s.runFetchOrImportLocked(ctx, mode, effFmt, opts, opts.DryRun)
	return res, err
}

func (s *helperSession) applyQuarantineConfigAfterExitLocked(ctx context.Context, dryRun bool) ([]HelperConfigChange, error) {
	if s.quarSess == nil {
		return nil, nil
	}
	if dryRun {
		rec, err := s.quarSess.InspectReceipt(ctx, s.opts.Verification)
		if err != nil {
			return nil, WrapHelperCodecError(err, s.helperShort, "settings")
		}
		return slices.Clone(rec.ConfigChanges), nil
	}
	changes, err := s.quarSess.ApplyConfigChanges(ctx)
	if err != nil {
		return nil, WrapHelperCodecError(err, s.helperShort, "settings")
	}
	return changes, nil
}

func (s *helperSession) sendFetchOptionsLocked(ctx context.Context, opts transport.FetchOptions) (sentCheckConn bool, resolvedFilter string, err error) {
	// Required shallow and depth options; dry-run is sent only for push, never for fetch.
	if opts.Unshallow {
		if err := s.requireOptionLocked(ctx, "depth", strconv.Itoa(gitInfiniteDepth)); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
	} else if opts.Depth.Deepen > 0 {
		if err := s.requireOptionLocked(ctx, "depth", strconv.Itoa(opts.Depth.Deepen)); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
	}
	if opts.Depth.DeepenRelative {
		if err := s.requireOptionLocked(ctx, "deepen-relative", "true"); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
	}
	if sinceTS, ok := opts.Depth.DeepenSince.Get(); ok {
		if err := s.requireOptionLocked(ctx, "deepen-since", strconv.FormatInt(sinceTS, 10)); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
	}
	for _, dn := range opts.Depth.DeepenNot {
		if err := s.requireOptionLocked(ctx, "deepen-not", dn); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
	}
	if opts.CloneMode {
		if err := s.requireOptionLocked(ctx, "cloning", "true"); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
	}
	if opts.UpdateShallow {
		if err := s.requireOptionLocked(ctx, "update-shallow", "true"); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
	}
	if opts.FromPromisor {
		if err := s.requireOptionLocked(ctx, "from-promisor", "true"); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
	}
	if opts.NoDependents {
		if err := s.requireOptionLocked(ctx, "no-dependents", "true"); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
	}
	if opts.Refetch {
		if err := s.requireOptionLocked(ctx, "refetch", "true"); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
	}
	if opts.FilterSpec != "" && opts.FilterSpec != "auto" {
		if err := s.requireOptionLocked(ctx, "filter", opts.FilterSpec); err != nil {
			return false, "", WrapHelperCodecError(err, s.helperShort, "option")
		}
		resolvedFilter = opts.FilterSpec
	}
	// Optional tag-following hint; an unsupported reply remains non-fatal.
	if opts.TagFollowing == transport.FetchTagsIncludeTag {
		_, _ = s.sendOptionLocked(ctx, "followtags", "true", false)
	}
	if s.caps.CheckConnectivity && s.opts.CheckConnectivity {
		rep, _ := s.sendOptionLocked(ctx, "check-connectivity", "true", false)
		sentCheckConn = rep.Status == OptionAccepted
	}
	return sentCheckConn, resolvedFilter, nil
}

func (s *helperSession) runFetchOrImportLocked(
	ctx context.Context,
	mode transport.HelperCommandMode,
	expectedFmt object.Format,
	opts transport.FetchOptions,
	dryRun bool,
) (res transport.FetchResult, extra fetchExtraMetadata, report object.VerifyReport, retErr error) {
	noFetchCtx := promisor.WithoutFetch(ctx)
	res = transport.FetchResult{
		Mode:               transport.TransferModeHelper,
		HelperMode:         mode,
		Format:             expectedFmt,
		RequestedWantIDs:   slices.Clone(opts.WantIDs),
		RequestedWantRefs:  slices.Clone(opts.WantRefs),
		WantedRefs:         make(map[reference.Name]object.ID),
		OriginalFilterSpec: opts.FilterSpec,
		PromisorRemote:     opts.PromisorRemoteName,
		MarkPromisor:       opts.FromPromisor || (opts.FilterSpec != "" && opts.FilterSpec != "auto"),
	}

	var observedShallow []object.ID
	shSrc := opts.Shallow
	if shSrc == nil {
		shSrc = s.opts.Shallow
	}
	if shSrc != nil {
		sb, sErr := shSrc.ShallowBoundary(noFetchCtx)
		if sErr != nil {
			return res, extra, report, sErr
		}
		observedShallow = object.NormalizeIDSet(sb)
		if observedShallow == nil {
			observedShallow = []object.ID{}
		}
	} else if opts.Quarantine != nil {
		observedShallow = opts.Quarantine.ObservedBoundary()
		if observedShallow == nil {
			observedShallow = []object.ID{}
		}
	}
	res.ObservedBoundary = slices.Clone(observedShallow)

	if mode == transport.HelperModeFetch {
		qFmt := expectedFmt
		if !qFmt.Valid() {
			qFmt = object.SHA1
		}
		if err := s.ensureQuarantineSessionLocked(ctx, qFmt, false, observedShallow); err != nil {
			return res, extra, report, err
		}
	}

	// Obtain `list` on the active helper session before `fetch` or `import`.
	listResp, _, lErr := s.obtainListLocked(ctx, transport.ServiceUploadPack, expectedFmt)
	if lErr != nil {
		_, _ = s.applyQuarantineConfigAfterExitLocked(ctx, dryRun)
		_ = s.closeControlProcessLocked(ctx, true)
		return res, extra, report, lErr
	}

	effFmt := cmp.Or(expectedFmt, listResp.Format)
	res.Format = effFmt
	res.Listing = transport.ListResult{
		Recognition: transport.RecognitionPresent,
		Mode:        transport.TransferModeHelper,
		HelperMode:  mode,
		Service:     transport.ServiceUploadPack,
		Format:      effFmt,
		Refs:        listResp.ToServedRefs(),
	}

	// Resolve requested WantRefs and WantIDs against `listResp`.
	listedByName := make(map[reference.Name]ListEntry, len(listResp.Entries))
	listedByID := make(map[object.ID]ListEntry, len(listResp.Entries))
	for _, ent := range listResp.Entries {
		listedByName[ent.Name] = ent
		if ent.ID.IsSet() && !ent.ID.IsNull() {
			if _, exists := listedByID[ent.ID]; !exists {
				listedByID[ent.ID] = ent
			}
		}
	}

	var targets []selectedFetchTarget
	seenSend := make(map[string]bool)

	for _, wRef := range opts.WantRefs {
		ent, ok := listedByName[wRef]
		if !ok {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, report, &transport.FetchIncompleteError{
				Phase:  "list",
				Reason: fmt.Sprintf("wanted reference %q was not listed by remote helper", wRef),
			}
		}
		sendRef := ent.Name
		if ent.HasSymref && !ent.SymrefTarget.IsZero() {
			// Follow symbolic chain to concrete target name.
			cur := ent.SymrefTarget
			visited := map[reference.Name]bool{ent.Name: true}
			for range 16 {
				if visited[cur] {
					break
				}
				visited[cur] = true
				tEnt, exists := listedByName[cur]
				if !exists || !tEnt.HasSymref || tEnt.SymrefTarget.IsZero() {
					sendRef = cur
					break
				}
				cur = tEnt.SymrefTarget
			}
		}
		if ent.Unchanged {
			var unchangedID object.ID
			if ent.ID.IsSet() && !ent.ID.IsNull() {
				unchangedID = ent.ID
			} else if s.opts.LocalReferences != nil {
				if len(s.caps.Refspecs) > 0 {
					if privName, okMap := MapHelperRefspecs(s.caps.Refspecs, sendRef.String(), true); okMap {
						if pRef, nErr := reference.NewName(privName); nErr == nil {
							if resolved, rErr := reference.Resolve(noFetchCtx, s.opts.LocalReferences, pRef); rErr == nil && !resolved.Unborn && resolved.ID.IsSet() && !resolved.ID.IsNull() {
								unchangedID = resolved.ID
							}
						}
					}
				}
				if !unchangedID.IsSet() {
					if resolved, rErr := reference.Resolve(noFetchCtx, s.opts.LocalReferences, sendRef); rErr == nil && !resolved.Unborn && resolved.ID.IsSet() && !resolved.ID.IsNull() {
						unchangedID = resolved.ID
					}
				}
			}
			if !unchangedID.IsSet() {
				_ = s.closeControlProcessLocked(ctx, true)
				return res, extra, report, &transport.FetchIncompleteError{
					Phase:  "list",
					Reason: fmt.Sprintf("helper reported %q as unchanged without a resolvable local or private value", wRef),
				}
			}
			res.WantedRefs[wRef] = unchangedID
			continue
		}
		targets = append(targets, selectedFetchTarget{
			requestedRef: wRef,
			hasRef:       true,
			sendName:     sendRef,
			listedID:     ent.ID,
			unknownID:    ent.Unknown || (!ent.ID.IsSet() && mode == transport.HelperModeImport),
		})
	}

	for _, wID := range opts.WantIDs {
		alreadyCovered := false
		for _, t := range targets {
			if !t.unknownID && t.listedID == wID {
				alreadyCovered = true
				break
			}
		}
		if alreadyCovered {
			continue
		}
		ent, ok := listedByID[wID]
		if !ok {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, report, &transport.CapabilityMissingError{
				Service: transport.ServiceUploadPack,
				Phase:   "fetch",
				Feature: "unadvertised-want",
				Reason:  fmt.Sprintf("wanted object %s was not advertised by remote helper", wID),
			}
		}
		if ent.Unchanged {
			continue
		}
		sendRef := ent.Name
		if ent.HasSymref && !ent.SymrefTarget.IsZero() {
			sendRef = ent.SymrefTarget
		}
		key := wID.String() + "\x00" + sendRef.String()
		if seenSend[key] {
			continue
		}
		seenSend[key] = true
		targets = append(targets, selectedFetchTarget{
			sendName: sendRef,
			listedID: wID,
		})
	}

	if len(targets) == 0 {
		cfgChanges, cfgErr := s.applyQuarantineConfigAfterExitLocked(ctx, dryRun)
		closeErr := s.closeControlProcessLocked(ctx, true)
		extra.ConfigChanges = cfgChanges
		if cfgErr != nil {
			return res, extra, report, cfgErr
		}
		if closeErr != nil {
			return res, extra, report, WrapHelperCodecError(closeErr, s.helperShort, "close")
		}
		return res, extra, report, nil
	}

	sentCheckConn, resolvedFilter, optErr := s.sendFetchOptionsLocked(ctx, opts)
	if optErr != nil {
		_ = s.closeControlProcessLocked(ctx, true)
		return res, extra, report, optErr
	}
	res.ResolvedFilterSpec = resolvedFilter
	if resolvedFilter != "" {
		res.MarkPromisor = true
	}

	if mode == transport.HelperModeFetch {
		return s.finishHelperFetchCommandLocked(ctx, noFetchCtx, effFmt, opts, dryRun, observedShallow, targets, sentCheckConn, res)
	}
	return s.finishHelperImportCommandLocked(ctx, noFetchCtx, effFmt, opts, dryRun, observedShallow, targets, res)
}

type selectedFetchTarget struct {
	requestedRef reference.Name
	hasRef       bool
	sendName     reference.Name
	listedID     object.ID
	unknownID    bool
	unchanged    bool
}

type fetchExtraMetadata struct {
	LockPaths      []string
	ConnectivityOK bool
	ConfigChanges  []HelperConfigChange
	MarksUpdated   bool
	ExportedMarks  map[uint64]object.ID
	PrivateUpdates []reference.Update
}

func (s *helperSession) finishHelperFetchCommandLocked(
	ctx context.Context,
	noFetchCtx context.Context,
	format object.Format,
	opts transport.FetchOptions,
	dryRun bool,
	observedShallow []object.ID,
	targets []selectedFetchTarget,
	sentCheckConn bool,
	res transport.FetchResult,
) (transport.FetchResult, fetchExtraMetadata, object.VerifyReport, error) {
	var extra fetchExtraMetadata
	var report object.VerifyReport

	var batch []HelperFetchItem
	seenItem := make(map[string]bool)
	var unknownTargets []reference.Name
	var resolvedWants []object.ID

	for _, t := range targets {
		key := fmt.Sprintf("%t:%s:%s", t.unknownID, t.listedID, t.sendName)
		if !seenItem[key] {
			seenItem[key] = true
			batch = append(batch, HelperFetchItem{
				ID:      t.listedID,
				Unknown: t.unknownID,
				Name:    t.sendName,
			})
		}
		if t.unknownID {
			if t.hasRef {
				unknownTargets = append(unknownTargets, t.requestedRef)
			} else {
				unknownTargets = append(unknownTargets, t.sendName)
			}
		} else if t.listedID.IsSet() && !t.listedID.IsNull() {
			if !slices.Contains(resolvedWants, t.listedID) {
				resolvedWants = append(resolvedWants, t.listedID)
			}
			if t.hasRef {
				res.WantedRefs[t.requestedRef] = t.listedID
			}
		}
	}
	res.ResolvedWants = slices.Clone(resolvedWants)

	if err := WriteFetchBatch(ctx, s.stdinWriter(ctx, "fetch"), format, batch); err != nil {
		_ = s.closeControlProcessLocked(ctx, true)
		return res, extra, report, WrapHelperCodecError(err, s.helperShort, "fetch")
	}
	fetchReply, rErr := readFetchReplyFromControl(ctx, s.ctrl, sentCheckConn)
	extra.LockPaths = slices.Clone(fetchReply.LockPaths)
	extra.ConnectivityOK = fetchReply.ConnectivityOK
	if rErr != nil {
		// Apply config changes written before helper failure when helper exits.
		_ = s.closeControlProcessLocked(ctx, false)
		cfgChanges, _ := s.applyQuarantineConfigAfterExitLocked(ctx, dryRun)
		extra.ConfigChanges = cfgChanges
		if s.quarSess != nil {
			_ = s.quarSess.Discard()
			s.quarSess = nil
		}
		return res, extra, report, WrapHelperCodecError(rErr, s.helperShort, "fetch")
	}

	// Close and join the helper BEFORE physical verification!
	qSess := s.quarSess
	s.quarSess = nil
	closeErr := s.closeControlProcessLocked(ctx, false)
	if qSess != nil {
		if !dryRun {
			if cfgChanges, cErr := qSess.ApplyConfigChanges(ctx); cErr == nil {
				extra.ConfigChanges = cfgChanges
			} else if closeErr == nil {
				_ = qSess.Discard()
				return res, extra, report, WrapHelperCodecError(cErr, s.helperShort, "settings")
			}
		}
	}
	if closeErr != nil {
		if qSess != nil {
			_ = qSess.Discard()
		}
		return res, extra, report, WrapHelperCodecError(closeErr, s.helperShort, "close")
	}

	// a selected unknown `?` fetch tip sent as null ID MUST fail as fetch
	// incomplete when completed fetch leaves it unresolved without inferring an ID
	// from newly written objects!
	if len(unknownTargets) > 0 {
		if qSess != nil {
			_ = qSess.Discard()
		}
		return res, extra, report, &transport.FetchIncompleteError{
			Phase:  "complete",
			Reason: fmt.Sprintf("helper fetch left unknown listed tip %q unresolved", unknownTargets[0]),
		}
	}

	if qSess == nil {
		return res, extra, report, &transport.CapabilityMissingError{
			Service: transport.ServiceUploadPack,
			Phase:   "verify",
			Feature: "directory",
			Reason:  "missing directory quarantine session",
		}
	}

	rawReceipt, iErr := qSess.InspectReceipt(noFetchCtx, s.opts.Verification)
	if iErr != nil {
		_ = qSess.Discard()
		return res, extra, report, WrapHelperCodecError(iErr, s.helperShort, "verify")
	}
	if dryRun {
		extra.ConfigChanges = slices.Clone(rawReceipt.ConfigChanges)
	}

	baseObjs := cmp.Or(opts.Objects, s.opts.Objects)
	pers := cmp.Or(opts.Persister, s.opts.Persister)
	pub := opts.Publisher
	if pub == nil {
		pub = s.opts.Publisher
	}

	verOut, vRep, vErr := verifyReceiptInternal(noFetchCtx, VerifyReceiptOptions{
		Format:          format,
		HelperName:      s.helperShort,
		BaseObjects:     baseObjs,
		Persister:       pers,
		Receipt:         rawReceipt,
		Bounds:          s.opts.Verification,
		ObservedShallow: observedShallow,
		Cleanup:         qSess.Discard,
		PromisorName:    opts.PromisorRemoteName,
		OrigFilter:      opts.FilterSpec,
		ResFilter:       res.ResolvedFilterSpec,
		MarkPromisor:    res.MarkPromisor,
	}, opts.Quarantine)
	report = vRep
	if vErr != nil {
		_ = qSess.Discard()
		return res, extra, report, vErr
	}

	res.MarkPromisor = res.MarkPromisor || verOut.HasPromisorPack
	res.Receipts = slices.Clone(verOut.PackReceipts)
	res.ObtainedIDs = slices.Clone(verOut.ObtainedIDs)

	fOpts := opts
	if fOpts.Objects == nil {
		fOpts.Objects = baseObjs
	}
	if fOpts.Persister == nil {
		fOpts.Persister = pers
	}
	if fOpts.Publisher == nil {
		fOpts.Publisher = pub
	}
	if fOpts.Shallow == nil {
		fOpts.Shallow = s.opts.Shallow
	}
	if fOpts.Promisor == nil {
		fOpts.Promisor = s.opts.Promisor
	}
	callerUnpromoted := opts.UnpromotedDelivery
	if dryRun {
		fOpts.UnpromotedDelivery = true
	}

	finRes, finErr := transport.FinalizeHelperFetchQuarantine(
		noFetchCtx,
		format,
		fOpts,
		verOut.Quarantine,
		verOut.ShallowUpdate,
		verOut.HasRemoteShallow,
		resolvedWants,
		&res,
	)
	if finErr != nil {
		_ = qSess.Discard()
		return finRes, extra, report, finErr
	}
	if dryRun && !callerUnpromoted && finRes.Quarantine != nil {
		_ = finRes.Quarantine.Discard()
		finRes.Quarantine = nil
	}
	return finRes, extra, report, nil
}

// VerifyReceiptOptions configures [VerifyQuarantineReceipt] paired with
// [DefaultVerifyReceiptOptions].
type VerifyReceiptOptions struct {
	Format          object.Format
	HelperName      string
	BaseObjects     object.Reader
	Persister       object.Persister
	Receipt         DirectoryQuarantineReceipt
	Bounds          VerificationBounds
	ObservedShallow []object.ID
	Cleanup         transport.QuarantineCleanupFunc
	PromisorName    string
	OrigFilter      string
	ResFilter       string
	MarkPromisor    bool
}

// DefaultVerifyReceiptOptions returns [VerifyReceiptOptions] initialized with
// [DefaultVerificationBounds].
func DefaultVerifyReceiptOptions() VerifyReceiptOptions {
	return VerifyReceiptOptions{
		Bounds: DefaultVerificationBounds(),
	}
}

// VerifiedQuarantineOutput holds the verified [*transport.FetchQuarantine],
// decoded object IDs, pack receipts, promisor-pack indicator, and parsed
// shallow boundary differential produced by [VerifyQuarantineReceipt].
type VerifiedQuarantineOutput struct {
	Quarantine       *transport.FetchQuarantine
	ObtainedIDs      []object.ID
	PackReceipts     []transport.PackReceiptRecord
	HasPromisorPack  bool
	ShallowUpdate    transport.ShallowUpdate
	HasRemoteShallow bool
}

// VerifyQuarantineReceipt independently verifies every packfile (`.pack`,
// `.idx`, optional `.rev`/`.mtimes`, available CRCs, delta chains, and equal-ID
// byte identity against `opts.BaseObjects`), every loose object file
// (`loose.VerifyLooseStream` + equal-ID byte identity), and any modified
// private `shallow` file (`shallow.ParseFile`), preventing quarantine delivery
// on any damaged or unavailable required check while retaining absent optional
// sidecars and version-1 `.idx` lack of CRCs.
func VerifyQuarantineReceipt(
	ctx context.Context,
	opts VerifyReceiptOptions,
) (VerifiedQuarantineOutput, object.VerifyReport, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in VerifyQuarantineReceipt is misuse")
	}
	return verifyReceiptInternal(ctx, opts, nil)
}

func verifyReceiptInternal(
	ctx context.Context,
	opts VerifyReceiptOptions,
	sharedQuar *transport.FetchQuarantine,
) (VerifiedQuarantineOutput, object.VerifyReport, error) {
	var out VerifiedQuarantineOutput
	var report object.VerifyReport
	hName := cmp.Or(opts.HelperName, "helper")

	effFormat := opts.Format
	effBase := opts.BaseObjects
	if sharedQuar != nil {
		effFormat = sharedQuar.Format()
		if qBase := sharedQuar.BaseObjects(); qBase != nil {
			effBase = qBase
		}
	}

	if !effFormat.Valid() {
		if opts.Cleanup != nil {
			_ = opts.Cleanup()
		}
		return out, report, &HelperFailureError{
			Helper: hName,
			Phase:  "verify",
			Reason: fmt.Sprintf("invalid object format %v", effFormat),
		}
	}

	quar := sharedQuar
	owned := false
	if quar == nil {
		var qErr error
		quar, qErr = transport.NewHelperFetchQuarantine(transport.HelperQuarantineParams{
			Format:             effFormat,
			BaseObjects:        effBase,
			Persister:          opts.Persister,
			Cleanup:            opts.Cleanup,
			ObservedBoundary:   slices.Clone(opts.ObservedShallow),
			PromisorRemote:     opts.PromisorName,
			OriginalFilterSpec: opts.OrigFilter,
			ResolvedFilterSpec: opts.ResFilter,
			MarkPromisor:       opts.MarkPromisor,
		})
		if qErr != nil {
			if opts.Cleanup != nil {
				_ = opts.Cleanup()
			}
			return out, report, qErr
		}
		owned = true
	} else if opts.Cleanup != nil {
		quar.AttachCleanup(opts.Cleanup)
	}
	discardOnErr := func() {
		if owned {
			_ = quar.Discard()
		}
	}

	checkEqualIDCollision := func(id object.ID, candObj object.Object) error {
		if effBase != nil {
			heldObj, hErr := effBase.Object(ctx, id)
			if hErr != nil {
				if !errors.Is(hErr, object.ErrNotFound) && !errors.Is(hErr, promisor.ErrPromised) {
					return hErr
				}
			} else {
				if heldObj.Kind() != candObj.Kind() {
					return &HelperFailureError{
						Helper:      hName,
						Phase:       "verify",
						FailedCheck: "equal-id-collision",
						Reason:      fmt.Sprintf("quarantine object %s kind %s collides with held kind %s", id, candObj.Kind(), heldObj.Kind()),
					}
				}
				if cErr := object.CompareObjects(ctx, effFormat, candObj, heldObj, true); cErr != nil {
					if errors.Is(cErr, object.ErrIDCollision) {
						return &HelperFailureError{
							Helper:      hName,
							Phase:       "verify",
							FailedCheck: "equal-id-collision",
							Reason:      fmt.Sprintf("quarantine object %s payload differs from held object bytes", id),
							Cause:       cErr,
						}
					}
					return cErr
				}
			}
		}
		if existingStage, eErr := quar.Staging().Object(ctx, id); eErr == nil {
			if existingStage.Kind() != candObj.Kind() {
				return &HelperFailureError{
					Helper:      hName,
					Phase:       "verify",
					FailedCheck: "equal-id-collision",
					Reason:      fmt.Sprintf("duplicate quarantine object %s has conflicting kind", id),
				}
			}
			if cErr := object.CompareObjects(ctx, effFormat, candObj, existingStage, true); cErr != nil {
				if errors.Is(cErr, object.ErrIDCollision) {
					return &HelperFailureError{
						Helper:      hName,
						Phase:       "verify",
						FailedCheck: "equal-id-collision",
						Reason:      fmt.Sprintf("duplicate quarantine object %s has conflicting bytes", id),
						Cause:       cErr,
					}
				}
				return cErr
			}
		}
		return nil
	}

	seenObtained := make(map[object.ID]bool)

	// 1. Verify every quarantine packfile (`pack.VerifyPackReaderAt` + `pack.Ingest`).
	for _, p := range opts.Receipt.Packs {
		if p.PackSize < 0 {
			discardOnErr()
			return out, report, &HelperFailureError{
				Helper:      hName,
				Phase:       "verify",
				FailedCheck: "pack-size",
				Record:      p.PackPath,
				Reason:      fmt.Sprintf("quarantine pack %q has negative size %d", p.PackPath, p.PackSize),
			}
		}
		if uint64(p.PackSize) > opts.Bounds.MaxPackBytes {
			discardOnErr()
			return out, report, &HelperFailureError{
				Helper:      hName,
				Phase:       "verify",
				Bound:       "MaxPackBytes",
				Limit:       int64(opts.Bounds.MaxPackBytes),
				Observed:    p.PackSize,
				FailedCheck: "pack-size",
				Reason:      fmt.Sprintf("quarantine pack %q exceeds MaxPackBytes", p.PackPath),
			}
		}
		if p.Promisor {
			out.HasPromisorPack = true
		}

		var packRep object.VerifyReport
		vErr := pack.VerifyPackReaderAt(ctx, opts.Format, pack.ReaderAtVerifyInput{
			Stem:        p.Stem,
			PackPath:    cmp.Or(p.PackPath, p.Stem+".pack"),
			IdxPath:     cmp.Or(p.IdxPath, p.Stem+".idx"),
			Pack:        p.Pack,
			PackSize:    p.PackSize,
			IdxBytes:    p.IdxBytes,
			RevBytes:    p.RevBytes,
			MtimesBytes: p.MtimesBytes,
		}, &packRep)
		report.Merge(packRep)
		if vErr != nil {
			discardOnErr()
			return out, report, WrapHelperCodecError(vErr, hName, "verify")
		}
		for _, f := range packRep.Findings {
			if f.Status == object.StatusChecked {
				continue
			}
			// Version-1 `.idx` lack of CRCs is retained as data, NOT treated as a damaged
			// required check!
			if f.Check == "entry-crc32" && f.Status == object.StatusUnavailable {
				continue
			}
			discardOnErr()
			return out, report, &HelperFailureError{
				Helper:      hName,
				Phase:       "verify",
				FailedCheck: f.Check,
				Record:      f.Path,
				Reason:      fmt.Sprintf("quarantine pack check %s (%s): expected %s, observed %s", f.Check, f.Status, f.Expected, f.Observed),
			}
		}

		var indexedPack *pack.IndexedPack
		if p.Pack != nil && p.IdxBytes != nil {
			if idxView, idxErr := pack.OpenIndexView(opts.Format, p.IdxBytes); idxErr == nil {
				ipOpts := pack.DefaultIndexedPackOptions()
				ipOpts.PackName = p.Stem
				if ip, ipErr := pack.OpenIndexedPack(p.Pack, p.PackSize, idxView, ipOpts); ipErr == nil {
					ip.SetExternalBaseReader(quar.UnionView())
					indexedPack = ip
				}
			}
		}

		var ingestStore object.Persister
		if indexedPack == nil {
			ingestStore = quar.Staging()
		}
		ingRes, ingErr := pack.Ingest(ctx, opts.Format, io.NewSectionReader(p.Pack, 0, p.PackSize), pack.IngestOptions{
			Store:               ingestStore,
			BaseSource:          quar.UnionView(),
			AllowThin:           true,
			RecordEntries:       true,
			MaxInputBytes:       opts.Bounds.MaxPackBytes,
			MaxWholeObjectBytes: opts.Bounds.MaxObjectBytes,
			MaxDeltaResultBytes: opts.Bounds.MaxDeltaResultBytes,
			MaxDeltaChainDepth:  opts.Bounds.MaxDeltaChainDepth,
			MaxWorkspaceBytes:   opts.Bounds.MaxWorkspaceBytes,
		})
		if ingErr != nil {
			discardOnErr()
			return out, report, &HelperFailureError{
				Helper:      hName,
				Phase:       "verify",
				FailedCheck: "pack-ingest",
				Record:      p.PackPath,
				Reason:      ingErr.Error(),
				Cause:       ingErr,
			}
		}

		var entryIDs []object.ID
		var idxEntries []pack.IndexEntry
		var stageBatch []object.Object
		for _, ent := range ingRes.Entries {
			entryIDs = append(entryIDs, ent.ID)
			idxEntries = append(idxEntries, pack.IndexEntry{
				ID:       ent.ID,
				Offset:   ent.Offset,
				CRC32:    ent.CRC32,
				HasCRC32: true,
			})
			var sobj object.Object
			var oErr error
			if indexedPack != nil {
				sobj, oErr = indexedPack.ObjectAtOffset(ctx, ent.ID, ent.Offset)
			} else {
				sobj, oErr = quar.Staging().Object(ctx, ent.ID)
			}
			if oErr != nil {
				discardOnErr()
				return out, report, oErr
			}
			if cErr := checkEqualIDCollision(ent.ID, sobj); cErr != nil {
				discardOnErr()
				return out, report, cErr
			}
			if indexedPack != nil {
				stageBatch = append(stageBatch, sobj)
			}
			if !seenObtained[ent.ID] {
				seenObtained[ent.ID] = true
				out.ObtainedIDs = append(out.ObtainedIDs, ent.ID)
			}
		}
		if len(stageBatch) > 0 {
			if sErr := quar.StageObjects(ctx, stageBatch...); sErr != nil {
				discardOnErr()
				return out, report, sErr
			}
		}

		rec := transport.PackReceiptRecord{
			Checksum:        ingRes.PackChecksum,
			EntryCount:      len(ingRes.Entries),
			EntryIDs:        entryIDs,
			ExternalBaseIDs: object.NormalizeIDSet(ingRes.ExternalBaseIDs),
			BytesConsumed:   uint64(p.PackSize),
			IndexEntries:    idxEntries,
		}
		if len(ingRes.ExternalBaseIDs) == 0 && p.Pack != nil {
			rec.PackSource = p.Pack
			rec.PackSize = p.PackSize
		}
		out.PackReceipts = append(out.PackReceipts, rec)
	}

	// 2. Verify every quarantine loose object (`loose.VerifyLooseStream` + streaming content).
	for _, l := range opts.Receipt.Loose {
		if l.Data == nil || l.Size < 0 {
			discardOnErr()
			return out, report, &HelperFailureError{
				Helper:      hName,
				Phase:       "verify",
				FailedCheck: "loose-open",
				Record:      l.Path,
				Reason:      fmt.Sprintf("quarantine loose object %s has missing reader or negative size", l.ID),
			}
		}
		if uint64(l.Size) > opts.Bounds.MaxObjectBytes {
			discardOnErr()
			return out, report, &HelperFailureError{
				Helper:      hName,
				Phase:       "verify",
				Bound:       "MaxObjectBytes",
				Limit:       int64(opts.Bounds.MaxObjectBytes),
				Observed:    l.Size,
				FailedCheck: "loose-size",
				Record:      l.Path,
				Reason:      fmt.Sprintf("quarantine loose object %s exceeds MaxObjectBytes", l.ID),
			}
		}
		var looseRep object.VerifyReport
		lErr := loose.VerifyLooseStream(ctx, opts.Format, io.NewSectionReader(l.Data, 0, l.Size), cmp.Or(l.Path, l.ID.String()), l.ID, &looseRep)
		report.Merge(looseRep)
		if lErr != nil {
			discardOnErr()
			return out, report, WrapHelperCodecError(lErr, hName, "verify")
		}
		for _, f := range looseRep.Findings {
			if f.Status == object.StatusChecked {
				continue
			}
			discardOnErr()
			return out, report, &HelperFailureError{
				Helper:      hName,
				Phase:       "verify",
				FailedCheck: f.Check,
				Record:      f.Path,
				Reason:      fmt.Sprintf("quarantine loose check %s (%s): expected %s, observed %s", f.Check, f.Status, f.Expected, f.Observed),
			}
		}

		kind, declSize, hErr := loose.ReadHeaderFrom(io.NewSectionReader(l.Data, 0, l.Size), l.ID, l.Path)
		if hErr != nil {
			discardOnErr()
			return out, report, &HelperFailureError{Helper: hName, Phase: "verify", FailedCheck: "loose-header", Reason: hErr.Error(), Cause: hErr}
		}
		if declSize > opts.Bounds.MaxObjectBytes {
			discardOnErr()
			return out, report, &HelperFailureError{
				Helper:      hName,
				Phase:       "verify",
				Bound:       "MaxObjectBytes",
				Limit:       int64(opts.Bounds.MaxObjectBytes),
				Observed:    int64(declSize),
				FailedCheck: "loose-decoded-size",
				Reason:      fmt.Sprintf("quarantine loose object %s decoded size %d exceeds MaxObjectBytes", l.ID, declSize),
			}
		}

		lContent := &looseQuarantineContent{
			data:     l.Data,
			size:     l.Size,
			id:       l.ID,
			path:     l.Path,
			kind:     kind,
			declSize: declSize,
		}
		lObj, nErr := object.NewLazyObject(l.ID, kind, lContent, quar.UnionView())
		if nErr != nil {
			discardOnErr()
			return out, report, nErr
		}
		if cErr := checkEqualIDCollision(l.ID, lObj); cErr != nil {
			discardOnErr()
			return out, report, cErr
		}
		if sErr := quar.StageObjects(ctx, lObj); sErr != nil {
			discardOnErr()
			return out, report, sErr
		}
		if !seenObtained[l.ID] {
			seenObtained[l.ID] = true
			out.ObtainedIDs = append(out.ObtainedIDs, l.ID)
		}
	}

	// 3. Parse private `shallow` file differential.
	if opts.Receipt.ShallowBytes != nil {
		if len(opts.Receipt.ShallowBytes) > opts.Bounds.MaxShallowBytes {
			discardOnErr()
			return out, report, &HelperFailureError{
				Helper:      hName,
				Phase:       "verify",
				Bound:       "MaxShallowBytes",
				Limit:       int64(opts.Bounds.MaxShallowBytes),
				Observed:    int64(len(opts.Receipt.ShallowBytes)),
				FailedCheck: "shallow-size",
				Reason:      "private shallow file exceeds MaxShallowBytes",
			}
		}
		parsedSh, shErr := shallow.ParseFile(opts.Format, opts.Receipt.ShallowBytes, "shallow")
		if shErr != nil {
			discardOnErr()
			return out, report, &HelperFailureError{
				Helper:      hName,
				Phase:       "verify",
				FailedCheck: "shallow-parse",
				Reason:      shErr.Error(),
				Cause:       shErr,
			}
		}
		postShallow := object.NormalizeIDSet(parsedSh)

		obsSet := make(map[object.ID]bool, len(opts.ObservedShallow))
		for _, id := range opts.ObservedShallow {
			obsSet[id] = true
		}
		postSet := make(map[object.ID]bool, len(postShallow))
		for _, id := range postShallow {
			postSet[id] = true
		}
		for _, id := range postShallow {
			if !obsSet[id] {
				out.ShallowUpdate.Shallow = append(out.ShallowUpdate.Shallow, id)
				out.HasRemoteShallow = true
			}
		}
		for _, id := range opts.ObservedShallow {
			if !postSet[id] {
				out.ShallowUpdate.Unshallow = append(out.ShallowUpdate.Unshallow, id)
			}
		}
	}

	out.Quarantine = quar
	return out, report, nil
}

type looseQuarantineContent struct {
	data     io.ReaderAt
	size     int64
	id       object.ID
	path     string
	kind     object.Kind
	declSize uint64
}

func (c *looseQuarantineContent) Size(ctx context.Context) (uint64, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in looseQuarantineContent.Size is misuse")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return c.declSize, nil
}

func (c *looseQuarantineContent) Open(ctx context.Context) (io.ReadCloser, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in looseQuarantineContent.Open is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return loose.OpenStreamFrom(ctx, io.NopCloser(io.NewSectionReader(c.data, 0, c.size)), c.id, c.path, c.kind, c.declSize)
}

func (s *helperSession) finishHelperImportCommandLocked(
	ctx context.Context,
	noFetchCtx context.Context,
	format object.Format,
	opts transport.FetchOptions,
	dryRun bool,
	observedShallow []object.ID,
	targets []selectedFetchTarget,
	res transport.FetchResult,
) (transport.FetchResult, fetchExtraMetadata, object.VerifyReport, error) {
	var extra fetchExtraMetadata
	var report object.VerifyReport

	if len(s.caps.Refspecs) == 0 {
		s.emitNotice("import", "this remote helper should implement refspec capability")
	}
	_, impKey, expKey, mErr := s.resolveMarksHostPathsLocked(ctx)
	if mErr != nil {
		_ = s.closeControlProcessLocked(ctx, true)
		return res, extra, report, mErr
	}

	// Write the COMPLETE `import <name>\n...\n` batch BEFORE forwarding any
	// `bidi-import` responses!
	var cmdBuf bytes.Buffer
	seenImport := make(map[reference.Name]bool)
	for _, t := range targets {
		if seenImport[t.sendName] {
			continue
		}
		seenImport[t.sendName] = true
		fmt.Fprintf(&cmdBuf, "import %s\n", t.sendName)
	}
	cmdBuf.WriteByte('\n')

	if err := writeAllControl(ctx, s.stdinWriter(ctx, "import"), s.helperShort, "import", s.rawDest, cmdBuf.Bytes()); err != nil {
		_ = s.closeControlProcessLocked(ctx, true)
		return res, extra, report, WrapHelperCodecError(err, s.helperShort, "import")
	}

	baseObjs := cmp.Or(opts.Objects, s.opts.Objects)
	pers := cmp.Or(opts.Persister, s.opts.Persister)
	pub := opts.Publisher
	if pub == nil {
		pub = s.opts.Publisher
	}

	quar := opts.Quarantine
	ownedQuar := false
	if quar == nil {
		var qErr error
		quar, qErr = transport.NewHelperFetchQuarantine(transport.HelperQuarantineParams{
			Format:             format,
			BaseObjects:        baseObjs,
			Persister:          pers,
			ObservedBoundary:   slices.Clone(observedShallow),
			PromisorRemote:     opts.PromisorRemoteName,
			OriginalFilterSpec: opts.FilterSpec,
			ResolvedFilterSpec: res.ResolvedFilterSpec,
			MarkPromisor:       res.MarkPromisor,
		})
		if qErr != nil {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, report, qErr
		}
		ownedQuar = true
	}

	var marksAdapter *fastImportMarksAdapter
	var importedMarks map[uint64]object.ID
	if s.opts.Marks != nil {
		marksAdapter = &fastImportMarksAdapter{
			auth:      s.opts.Marks,
			format:    format,
			deferSave: true,
		}
		if impKey != "" {
			loaded, exists, lErr := s.opts.Marks.LoadMarks(noFetchCtx, impKey, format)
			if lErr != nil {
				if ownedQuar {
					_ = quar.Discard()
				}
				_ = s.closeControlProcessLocked(ctx, true)
				return res, extra, report, WrapHelperCodecError(lErr, s.helperShort, "marks")
			}
			if exists {
				if loaded == nil {
					loaded = make(map[uint64]object.ID)
				}
				importedMarks = loaded
			}
		}
	}

	fiOpts := fastimport.DefaultImportOptions()
	fiOpts.Format = format
	fiOpts.Objects = quar.UnionView()
	fiOpts.Persister = quar.Staging()
	fiOpts.Refs = s.opts.LocalReferences
	fiOpts.RefValidator = s.opts.Validator
	fiOpts.Worktrees = s.opts.Worktrees
	fiOpts.Clock = s.opts.Clock
	fiOpts.SignatureFormats = slices.Clone(s.opts.SignatureFormats)
	fiOpts.Input = s.stdoutReader(ctx, "import")
	fiOpts.RequireDone = true // consume through required `done`!
	fiOpts.UnpromotedDelivery = true
	fiOpts.Bounds = s.opts.StreamBounds
	if importedMarks != nil {
		fiOpts.ImportedMarks = importedMarks
	}
	if marksAdapter != nil {
		fiOpts.MarksAuthority = marksAdapter
	}
	if s.caps.BidiImport {
		// Forward `get-mark`, `cat-blob`, and `ls` query responses to helper stdin.
		fiOpts.ReplyWriter = s.stdinWriter(ctx, "import")
	}

	fiRes, fiErr := fastimport.Import(ctx, fiOpts)
	closeErr := s.closeControlProcessLocked(ctx, true)
	if fiErr != nil {
		if ownedQuar {
			_ = quar.Discard()
		}
		if errors.Is(fiErr, context.Canceled) || errors.Is(fiErr, context.DeadlineExceeded) {
			return res, extra, report, fiErr
		}
		var cerr *transport.CarrierFailureError
		if errors.As(fiErr, &cerr) {
			return res, extra, report, cerr
		}
		return res, extra, report, &HelperFailureError{
			Helper: s.helperShort,
			Phase:  "import",
			Reason: fiErr.Error(),
			Cause:  fiErr,
		}
	}
	if closeErr != nil {
		if ownedQuar {
			_ = quar.Discard()
		}
		return res, extra, report, WrapHelperCodecError(closeErr, s.helperShort, "close")
	}

	if fiRes.Unpromoted != nil {
		for _, obj := range fiRes.Unpromoted.StagedObjects() {
			if err := quar.Staging().Persist(noFetchCtx, obj); err != nil {
				_ = fiRes.Unpromoted.Close()
				if ownedQuar {
					_ = quar.Discard()
				}
				return res, extra, report, err
			}
			if !slices.Contains(res.ObtainedIDs, obj.ID()) {
				res.ObtainedIDs = append(res.ObtainedIDs, obj.ID())
			}
		}
		for _, pr := range fiRes.Unpromoted.PendingRefs() {
			extra.PrivateUpdates = append(extra.PrivateUpdates, reference.Update{
				Name: pr.Name,
				Old:  pr.Expected,
				New:  pr.NewState,
			})
		}
		_ = fiRes.Unpromoted.Close()
	}

	// Collect pending `export-marks` updates.
	effDryRun := dryRun || opts.DryRun
	pendingMarks := make(map[string]map[uint64]object.ID)
	if marksAdapter != nil {
		for k, m := range marksAdapter.saved {
			pendingMarks[k] = maps.Clone(m)
		}
	}
	if s.opts.Marks != nil && expKey != "" && len(fiRes.Marks) > 0 && pendingMarks[expKey] == nil {
		pendingMarks[expKey] = maps.Clone(fiRes.Marks)
	}
	if len(fiRes.Marks) > 0 {
		extra.ExportedMarks = maps.Clone(fiRes.Marks)
	}

	// Resolve each requested name through the first matching private refspec (or
	// `*:*` when absent)!
	updatedByRef := make(map[string]object.ID, len(extra.PrivateUpdates))
	for _, u := range extra.PrivateUpdates {
		if u.New.Kind() == reference.UpdateSet && u.New.Value().IsDirect() {
			updatedByRef[u.Name.String()] = u.New.Value().TargetID()
		}
	}
	lookupPrivateTip := func(privName string) (object.ID, bool) {
		if id, ok := updatedByRef[privName]; ok && id.IsSet() && !id.IsNull() {
			return id, true
		}
		if s.opts.LocalReferences != nil {
			if pRef, nErr := reference.NewName(privName); nErr == nil {
				if resolved, lErr := reference.Resolve(noFetchCtx, s.opts.LocalReferences, pRef); lErr == nil && !resolved.Unborn && resolved.ID.IsSet() {
					return resolved.ID, true
				}
			}
		}
		return object.ID{}, false
	}

	var resolvedWants []object.ID
	for _, t := range targets {
		privName, ok := MapHelperRefspecs(s.caps.Refspecs, t.sendName.String(), true)
		if !ok {
			if ownedQuar {
				_ = quar.Discard()
			}
			return res, extra, report, &HelperFailureError{
				Helper: s.helperShort,
				Phase:  "import",
				Record: t.sendName.String(),
				Reason: fmt.Sprintf("imported reference %q matched no helper private refspec", t.sendName),
			}
		}
		tipID, found := lookupPrivateTip(privName)
		if !found {
			if ownedQuar {
				_ = quar.Discard()
			}
			return res, extra, report, &transport.FetchIncompleteError{
				Phase:  "import",
				Reason: fmt.Sprintf("import stream did not establish private reference %q for %q", privName, t.sendName),
			}
		}
		if !slices.Contains(resolvedWants, tipID) {
			resolvedWants = append(resolvedWants, tipID)
		}
		if t.hasRef {
			res.WantedRefs[t.requestedRef] = tipID
		} else {
			res.WantedRefs[t.sendName] = tipID
		}
	}
	res.ResolvedWants = slices.Clone(resolvedWants)

	fOpts := opts
	if fOpts.Objects == nil {
		fOpts.Objects = baseObjs
	}
	if fOpts.Persister == nil {
		fOpts.Persister = pers
	}
	if fOpts.Publisher == nil {
		fOpts.Publisher = pub
	}
	if fOpts.Shallow == nil {
		fOpts.Shallow = s.opts.Shallow
	}
	if fOpts.Promisor == nil {
		fOpts.Promisor = s.opts.Promisor
	}
	callerUnpromoted := opts.UnpromotedDelivery
	if effDryRun {
		fOpts.UnpromotedDelivery = true
	}

	finRes, finErr := transport.FinalizeHelperFetchQuarantine(
		noFetchCtx,
		format,
		fOpts,
		quar,
		transport.ShallowUpdate{},
		false,
		resolvedWants,
		&res,
	)
	if finErr != nil {
		if ownedQuar {
			_ = quar.Discard()
		}
		return finRes, extra, report, finErr
	}

	applyImportRefsAndMarks := func(pCtx context.Context, saveMarksToo bool) error {
		if len(extra.PrivateUpdates) > 0 && s.opts.Updater != nil {
			bRes, bErr := s.opts.Updater.Update(pCtx, reference.Batch{
				Updates: extra.PrivateUpdates,
			})
			if bErr != nil {
				return bErr
			}
			for _, outc := range bRes.Outcomes {
				if !outc.Applied {
					return &HelperFailureError{
						Helper: s.helperShort,
						Phase:  "import-refs",
						Record: outc.Update.Name.String(),
						Reason: "failed applying helper import reference update",
						Cause:  outc.Err,
					}
				}
			}
		}
		if saveMarksToo && len(pendingMarks) > 0 && s.opts.Marks != nil {
			keys := make([]string, 0, len(pendingMarks))
			for k := range pendingMarks {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				if sErr := s.opts.Marks.SaveMarks(pCtx, k, format, pendingMarks[k]); sErr != nil {
					return WrapHelperCodecError(sErr, s.helperShort, "marks")
				}
			}
		}
		return nil
	}

	if !effDryRun {
		if !callerUnpromoted {
			if err := applyImportRefsAndMarks(noFetchCtx, true); err != nil {
				return finRes, extra, report, err
			}
			if len(pendingMarks) > 0 && s.opts.Marks != nil {
				extra.MarksUpdated = true
			}
		} else if finRes.Quarantine != nil && (len(extra.PrivateUpdates) > 0 || len(pendingMarks) > 0) {
			finRes.Quarantine.AttachPostPromote(func(pCtx context.Context) error {
				return applyImportRefsAndMarks(pCtx, true)
			})
			if len(pendingMarks) > 0 && s.opts.Marks != nil {
				extra.MarksUpdated = true
			}
		}
	}

	if effDryRun && !callerUnpromoted && finRes.Quarantine != nil {
		_ = finRes.Quarantine.Discard()
		finRes.Quarantine = nil
	}
	return finRes, extra, report, nil
}

// PushHelper executes a `helper push` or `helper export` transfer for
// [transport.Peer.Push].
func (s *helperSession) PushHelper(
	ctx context.Context,
	expectedFormat object.Format,
	opts transport.PushOptions,
) (transport.PushResult, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in PushHelper is misuse")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	res, _, err := s.runPushOrExportLocked(ctx, expectedFormat, opts)
	return res, err
}

type pushExtraMetadata struct {
	ConfigChanges  []HelperConfigChange
	PrivateUpdates []reference.Update
	MarksUpdated   bool
	ExportedMarks  map[uint64]object.ID
}

func (s *helperSession) runPushOrExportLocked(
	ctx context.Context,
	expectedFormat object.Format,
	opts transport.PushOptions,
) (transport.PushResult, pushExtraMetadata, error) {
	noFetchCtx := promisor.WithoutFetch(ctx)
	var extra pushExtraMetadata

	mode, mErr := s.selectHelperModeLocked(transport.ServiceReceivePack)
	if mErr != nil {
		return transport.PushResult{Mode: transport.TransferModeHelper}, extra, mErr
	}

	res := transport.PushResult{
		Mode:       transport.TransferModeHelper,
		HelperMode: mode,
		Format:     cmp.Or(expectedFormat, s.opts.Format),
	}

	var observedShallow []object.ID
	shSrc := opts.Shallow
	if shSrc == nil {
		shSrc = s.opts.Shallow
	}
	if shSrc != nil {
		sb, sErr := shSrc.ShallowBoundary(noFetchCtx)
		if sErr != nil {
			return res, extra, sErr
		}
		observedShallow = object.NormalizeIDSet(sb)
		if observedShallow == nil {
			observedShallow = []object.ID{}
		}
	}

	if mode == transport.HelperModePush {
		qFmt := cmp.Or(res.Format, object.SHA1)
		if err := s.ensureQuarantineSessionLocked(ctx, qFmt, true, observedShallow); err != nil {
			return res, extra, err
		}
	} else if len(s.caps.Refspecs) == 0 {
		// Export MUST require at least one advertised refspec!
		_ = s.closeControlProcessLocked(ctx, true)
		return res, extra, &transport.CapabilityMissingError{
			Service: transport.ServiceReceivePack,
			Phase:   "export",
			Feature: "refspec",
			Reason:  fmt.Sprintf("remote helper %q does not advertise refspec capability required for export", s.helperShort),
		}
	}

	// Obtain `list for-push` (or `list` for export-only helpers).
	listResp, _, lErr := s.obtainListLocked(ctx, transport.ServiceReceivePack, res.Format)
	if lErr != nil {
		_ = s.closeControlProcessLocked(ctx, false)
		cfgChanges, _ := s.applyQuarantineConfigAfterExitLocked(ctx, opts.DryRun)
		extra.ConfigChanges = cfgChanges
		if s.quarSess != nil {
			_ = s.quarSess.Discard()
			s.quarSess = nil
		}
		return res, extra, lErr
	}

	effFmt := cmp.Or(res.Format, listResp.Format)
	res.Format = effFmt
	nullID, _ := effFmt.NullID()
	res.Listing = transport.ListResult{
		Recognition: transport.RecognitionPresent,
		Mode:        transport.TransferModeHelper,
		HelperMode:  mode,
		Service:     transport.ServiceReceivePack,
		Format:      effFmt,
		Refs:        listResp.ToServedRefs(),
	}

	listedByName := make(map[reference.Name]ListEntry, len(listResp.Entries))
	for _, ent := range listResp.Entries {
		listedByName[ent.Name] = ent
	}

	// 1. Compare explicit expectations BEFORE noop classification or changing
	// commands!
	var mismatches []transport.ExpectationConflict
	for _, cmd := range opts.Commands {
		ent, exists := listedByName[cmd.Ref]
		obsPresent := exists && !ent.Unknown && ent.ID.IsSet() && !ent.ID.IsNull()
		var obsID object.ID
		if obsPresent {
			obsID = ent.ID
		}
		switch cmd.ExpectKind {
		case transport.PushExpectAbsent:
			if exists && ent.Unknown {
				mismatches = append(mismatches, transport.ExpectationConflict{
					Ref:             cmd.Ref,
					ExpectedPresent: false,
					ObservedPresent: true,
				})
			} else if obsPresent {
				mismatches = append(mismatches, transport.ExpectationConflict{
					Ref:             cmd.Ref,
					ExpectedPresent: false,
					ObservedPresent: true,
					ObservedID:      obsID,
				})
			}
		case transport.PushExpectID:
			if !obsPresent || obsID != cmd.ExpectedID {
				mismatches = append(mismatches, transport.ExpectationConflict{
					Ref:             cmd.Ref,
					ExpectedPresent: true,
					ExpectedID:      cmd.ExpectedID,
					ObservedPresent: obsPresent,
					ObservedID:      obsID,
				})
			}
		}
	}
	if len(mismatches) > 0 {
		_ = s.closeControlProcessLocked(ctx, true)
		return res, extra, &transport.ExpectationMismatchError{
			Service:    transport.ServiceReceivePack,
			Phase:      "expectation",
			Mismatches: mismatches,
			Reason:     "remote reference state does not match explicit push expectations",
		}
	}

	// 2. Build active commands & check local object closure!
	objs := cmp.Or(opts.Objects, s.opts.Objects)
	res.Commands = make([]transport.PushCommandResult, len(opts.Commands))
	var activeIndices []int
	var newTips []object.ID
	var casPairs []string

	for i, cmd := range opts.Commands {
		ent, exists := listedByName[cmd.Ref]
		obsPresent := exists && !ent.Unknown && ent.ID.IsSet() && !ent.ID.IsNull()
		effOld := nullID
		if obsPresent {
			effOld = ent.ID
		}
		res.Commands[i] = transport.PushCommandResult{
			Command:        cmd,
			EffectiveOldID: effOld,
		}
		if (cmd.Delete && exists && !ent.Unknown && !obsPresent) ||
			(cmd.Delete && !exists) ||
			(!cmd.Delete && obsPresent && effOld == cmd.NewID) {
			res.Commands[i].Unchanged = true
			res.Commands[i].State = transport.CommandStateAppliedOrdinary
			continue
		}
		activeIndices = append(activeIndices, i)
		if !cmd.Delete {
			newTips = append(newTips, cmd.NewID)
		}
		requireCAS := !opts.Helper.RequireFastForward || cmd.ExpectKind == transport.PushExpectID || cmd.ExpectKind == transport.PushExpectAbsent
		if requireCAS {
			if mode == transport.HelperModeExport {
				// export cannot enforce remote CAS expectations!
				_ = s.closeControlProcessLocked(ctx, true)
				return res, extra, &transport.CapabilityMissingError{
					Service: transport.ServiceReceivePack,
					Phase:   "cas",
					Feature: "cas",
					Reason:  "helper export mode does not support remote compare-and-swap expectations",
				}
			}
			expOID := effOld
			switch cmd.ExpectKind {
			case transport.PushExpectID:
				expOID = cmd.ExpectedID
			case transport.PushExpectAbsent:
				expOID = nullID
			case transport.PushExpectOmitted:
				if exists && ent.Unknown {
					_ = s.closeControlProcessLocked(ctx, true)
					return res, extra, &transport.CapabilityMissingError{
						Service: transport.ServiceReceivePack,
						Phase:   "cas",
						Feature: "cas",
						Reason:  "helper push cannot enforce compare-and-swap on unknown remote reference value",
					}
				}
			}
			casPairs = append(casPairs, fmt.Sprintf("%s:%s", cmd.Ref, expOID))
		}
	}

	if len(activeIndices) == 0 {
		_ = s.closeControlProcessLocked(ctx, false)
		cfgChanges, _ := s.applyQuarantineConfigAfterExitLocked(ctx, opts.DryRun)
		extra.ConfigChanges = cfgChanges
		if s.quarSess != nil {
			_ = s.quarSess.Discard()
			s.quarSess = nil
		}
		return res, extra, nil
	}

	// Verify local object closure for non-deleted tips!
	if len(newTips) > 0 {
		if objs == nil {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, &transport.InvalidClientRequestError{
				Op:     "Push",
				Field:  "Objects",
				Reason: "non-delete helper push requires non-nil Objects reader",
			}
		}
		if err := verifyLocalPushClosure(noFetchCtx, objs, observedShallow, newTips); err != nil {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, err
		}
	}

	// 3. Negotiate required push options BEFORE sending the batch!
	for _, casVal := range casPairs {
		if err := s.requireOptionLocked(ctx, "cas", casVal); err != nil {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, &transport.CapabilityMissingError{
				Service: transport.ServiceReceivePack,
				Phase:   "option",
				Feature: "cas",
				Reason:  err.Error(),
				Cause:   err,
			}
		}
	}
	if opts.DryRun {
		if err := s.requireOptionLocked(ctx, "dry-run", "true"); err != nil {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, &transport.CapabilityMissingError{
				Service: transport.ServiceReceivePack,
				Phase:   "option",
				Feature: "dry-run",
				Reason:  err.Error(),
				Cause:   err,
			}
		}
	} else {
		switch opts.Cert.Mode {
		case transport.PushSignRequired:
			if err := s.requireOptionLocked(ctx, "pushcert", "true"); err != nil {
				_ = s.closeControlProcessLocked(ctx, true)
				return res, extra, &transport.CapabilityMissingError{
					Service: transport.ServiceReceivePack,
					Phase:   "option",
					Feature: "push-cert",
					Reason:  err.Error(),
					Cause:   err,
				}
			}
			res.Certified = true
		case transport.PushSignIfAsked:
			if err := s.requireOptionLocked(ctx, "pushcert", "if-asked"); err != nil {
				_ = s.closeControlProcessLocked(ctx, true)
				return res, extra, &transport.CapabilityMissingError{
					Service: transport.ServiceReceivePack,
					Phase:   "option",
					Feature: "push-cert",
					Reason:  err.Error(),
					Cause:   err,
				}
			}
		}
	}
	if opts.Atomic {
		if err := s.requireOptionLocked(ctx, "atomic", "true"); err != nil {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, &transport.CapabilityMissingError{
				Service: transport.ServiceReceivePack,
				Phase:   "option",
				Feature: "atomic",
				Reason:  err.Error(),
				Cause:   err,
			}
		}
	}
	if opts.Helper.ForceIfIncludes {
		if err := s.requireOptionLocked(ctx, "force-if-includes", "true"); err != nil {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, &transport.CapabilityMissingError{
				Service: transport.ServiceReceivePack,
				Phase:   "option",
				Feature: "force-if-includes",
				Reason:  err.Error(),
				Cause:   err,
			}
		}
	}
	for _, po := range opts.PushOptions {
		if err := s.requireOptionLocked(ctx, "push-option", po); err != nil {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, &transport.CapabilityMissingError{
				Service: transport.ServiceReceivePack,
				Phase:   "option",
				Feature: "push-options",
				Reason:  err.Error(),
				Cause:   err,
			}
		}
	}

	markRemainingUnknown := func() []reference.Name {
		var unc []reference.Name
		for _, idx := range activeIndices {
			cr := &res.Commands[idx]
			if cr.Sent && cr.State == transport.CommandStateNotApplied {
				cr.State = transport.CommandStateOutcomeUnknown
				unc = append(unc, cr.Command.Ref)
			}
		}
		return unc
	}

	var requestedDests []reference.Name
	for _, idx := range activeIndices {
		cmd := opts.Commands[idx]
		requestedDests = append(requestedDests, cmd.Ref)
		newWire := cmd.NewID
		if cmd.Delete {
			newWire = nullID
		}
		res.SentCommands = append(res.SentCommands, transport.PushCommand{
			Old: res.Commands[idx].EffectiveOldID,
			New: newWire,
			Ref: cmd.Ref,
		})
	}

	var (
		exportedMarks   map[uint64]object.ID
		expMarksKey     string
		preReadStatus   []HelperPushDestinationStatus
		hasPreReadStat  bool
		exportStreamErr error
	)

	if mode == transport.HelperModePush {
		var batch []HelperPushItem
		for _, idx := range activeIndices {
			cmd := opts.Commands[idx]
			// use stable full source IDs for nondeletions so a moving local branch cannot
			// change the value selected by the plan!
			src := ""
			if !cmd.Delete {
				src = cmd.NewID.String()
			}
			isForced := !opts.Helper.RequireFastForward || opts.Helper.Force || slices.Contains(opts.Helper.ForcedRefs, cmd.Ref)
			batch = append(batch, HelperPushItem{
				Force:       !cmd.Delete && isForced,
				Source:      src,
				Delete:      cmd.Delete,
				Destination: cmd.Ref,
			})
			res.Commands[idx].Sent = true
		}
		if err := WritePushBatch(ctx, s.stdinWriter(ctx, "push"), batch); err != nil {
			unc := markRemainingUnknown()
			_ = s.closeControlProcessLocked(ctx, true)
			hf := WrapHelperCodecError(err, s.helperShort, "push")
			var hfe *HelperFailureError
			if errors.As(hf, &hfe) {
				hfe.PartialPush = slices.Clone(res.Commands)
				hfe.UncertainRefs = unc
			}
			return res, extra, hf
		}
	} else {
		// `HelperModeExport`!
		_, impKey, expKey, mkErr := s.resolveMarksHostPathsLocked(ctx)
		if mkErr != nil {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, mkErr
		}
		expMarksKey = expKey

		anyForced := !opts.Helper.RequireFastForward || opts.Helper.Force
		if !anyForced {
			for _, idx := range activeIndices {
				if slices.Contains(opts.Helper.ForcedRefs, opts.Commands[idx].Ref) {
					anyForced = true
					break
				}
			}
		}
		if anyForced {
			_, _ = s.sendOptionLocked(ctx, "force", "true", false)
		}

		var importedMarks map[uint64]object.ID
		if s.opts.Marks != nil && impKey != "" {
			loaded, exists, lErr := s.opts.Marks.LoadMarks(noFetchCtx, impKey, effFmt)
			if lErr != nil {
				_ = s.closeControlProcessLocked(ctx, true)
				return res, extra, WrapHelperCodecError(lErr, s.helperShort, "marks")
			}
			if exists {
				importedMarks = loaded
			}
		}

		// Compute excluded private history (`^privateRef`) for each mapped destination
		// that exists locally!
		var excludedIDs []object.ID
		var selections []fastimport.ExportRefSelection
		for _, idx := range activeIndices {
			cmd := opts.Commands[idx]
			if privName, ok := MapHelperRefspecs(s.caps.Refspecs, cmd.Ref.String(), false); ok && s.opts.LocalReferences != nil {
				if pRef, nErr := reference.NewName(privName); nErr == nil {
					if resolved, rErr := reference.Resolve(noFetchCtx, s.opts.LocalReferences, pRef); rErr == nil && !resolved.Unborn && resolved.ID.IsSet() {
						if !slices.Contains(excludedIDs, resolved.ID) {
							excludedIDs = append(excludedIDs, resolved.ID)
						}
					}
				}
			}
			selID := cmd.NewID
			if cmd.Delete {
				selID = nullID
			}
			selections = append(selections, fastimport.ExportRefSelection{
				Name: cmd.Ref,
				ID:   selID,
			})
			res.Commands[idx].Sent = true
		}

		if err := writeAllControl(ctx, s.stdinWriter(ctx, "export"), s.helperShort, "export", s.rawDest, []byte("export\n")); err != nil {
			_ = s.closeControlProcessLocked(ctx, true)
			return res, extra, WrapHelperCodecError(err, s.helperShort, "export")
		}

		exOpts := fastimport.DefaultExportOptions()
		exOpts.Format = effFmt
		exOpts.Objects = objs
		exOpts.Selected = selections
		exOpts.Excluded = excludedIDs
		exOpts.ImportedMarks = importedMarks
		exOpts.UseDoneFeature = true
		exOpts.Output = s.stdinWriter(ctx, "export")
		exOpts.Bounds = s.opts.StreamBounds
		exOpts.SignatureFormats = slices.Clone(s.opts.SignatureFormats)
		if s.caps.SignedTags {
			exOpts.SignedTags = fastimport.SignVerbatim
		} else {
			exOpts.SignedTags = fastimport.SignWarnStrip
		}

		exRes, exErr := fastimport.Export(ctx, exOpts)
		if exErr != nil {
			if errors.Is(exErr, context.Canceled) || errors.Is(exErr, context.DeadlineExceeded) {
				_ = s.closeControlProcessLocked(ctx, true)
				return res, extra, exErr
			}
			var cerr *transport.CarrierFailureError
			if errors.As(exErr, &cerr) {
				_ = s.closeControlProcessLocked(ctx, true)
				return res, extra, cerr
			}
			exportStreamErr = exErr
			// If the export helper wrote structured `ok`/`error` ref replies to stdout
			// before closing stdin early (EPIPE), drain and honor those status lines!
			if earlyStatuses, rErr := readPushReplyFromControl(ctx, s.ctrl, effFmt, requestedDests, false); rErr == nil {
				for _, st := range earlyStatuses {
					if st.Reported {
						preReadStatus = earlyStatuses
						hasPreReadStat = true
						break
					}
				}
			}
			if !hasPreReadStat {
				unc := markRemainingUnknown()
				_ = s.closeControlProcessLocked(ctx, true)
				return res, extra, &HelperFailureError{
					Helper:        s.helperShort,
					Phase:         "export",
					PartialPush:   slices.Clone(res.Commands),
					UncertainRefs: unc,
					Reason:        exErr.Error(),
					Cause:         exErr,
				}
			}
		} else {
			exportedMarks = exRes.Marks
		}
	}

	// 4. Read push/export status report through terminating blank line!
	var (
		statuses []HelperPushDestinationStatus
		repErr   error
	)
	if hasPreReadStat {
		statuses = preReadStatus
	} else {
		requireAll := mode == transport.HelperModePush
		statuses, repErr = readPushReplyFromControl(ctx, s.ctrl, effFmt, requestedDests, requireAll)
	}

	// Always close & join helper and discard push quarantine!
	qSess := s.quarSess
	s.quarSess = nil
	closeErr := s.closeControlProcessLocked(ctx, false)
	if qSess != nil {
		if opts.DryRun {
			if rawRec, iErr := qSess.InspectReceipt(noFetchCtx, s.opts.Verification); iErr == nil {
				extra.ConfigChanges = slices.Clone(rawRec.ConfigChanges)
			}
		} else if cfgChanges, cErr := qSess.ApplyConfigChanges(ctx); cErr == nil {
			extra.ConfigChanges = cfgChanges
		}
		_ = qSess.Discard()
	}

	if repErr != nil {
		// Incorporate any partial reports decoded before failure!
		for pos, idx := range activeIndices {
			if pos < len(statuses) && statuses[pos].Reported {
				applyPushDestStatus(&res.Commands[idx], statuses[pos])
			}
		}
		unc := markRemainingUnknown()
		hf := WrapHelperCodecError(repErr, s.helperShort, mode.String())
		var hfe *HelperFailureError
		if errors.As(hf, &hfe) {
			hfe.PartialPush = slices.Clone(res.Commands)
			hfe.UncertainRefs = unc
		}
		return res, extra, hf
	}
	if closeErr != nil {
		for pos, idx := range activeIndices {
			if pos < len(statuses) && statuses[pos].Reported {
				applyPushDestStatus(&res.Commands[idx], statuses[pos])
			}
		}
		unc := markRemainingUnknown()
		hf := WrapHelperCodecError(closeErr, s.helperShort, "close")
		var hfe *HelperFailureError
		if errors.As(hf, &hfe) {
			hfe.PartialPush = slices.Clone(res.Commands)
			hfe.UncertainRefs = unc
		}
		return res, extra, hf
	}

	var (
		rejections []transport.PushCommandRejection
		uncertain  []reference.Name
	)
	for pos, idx := range activeIndices {
		st := statuses[pos]
		cr := &res.Commands[idx]
		if !st.Reported && mode == transport.HelperModeExport {
			if hasPreReadStat {
				cr.State = transport.CommandStateOutcomeUnknown
				cr.Reason = "export stream terminated before status confirmation"
				uncertain = append(uncertain, cr.Command.Ref)
				continue
			}
			// `export` helpers like `git-remote-testgit` omit status lines for deletions or unchanged refs!
			cr.State = transport.CommandStateAppliedOrdinary
			continue
		}
		applyPushDestStatus(cr, st)
		if len(st.Reports) > 0 {
			res.ReportStatusV2 = true
		}
		if !st.OK {
			rejections = append(rejections, transport.PushCommandRejection{
				Command:      res.SentCommands[pos],
				ResolvedName: cr.Command.Ref,
				HasResolved:  true,
				ClientReason: cmp.Or(st.Message, st.Kind.String()),
			})
		}
	}

	// 5. Publish `export-marks` ONLY after successful helper reports!
	if mode == transport.HelperModeExport && len(rejections) == 0 && len(uncertain) == 0 && !opts.DryRun && s.opts.Marks != nil && expMarksKey != "" && len(exportedMarks) > 0 {
		if mSaveErr := s.opts.Marks.SaveMarks(noFetchCtx, expMarksKey, effFmt, exportedMarks); mSaveErr != nil {
			return res, extra, WrapHelperCodecError(mSaveErr, s.helperShort, "marks")
		}
		extra.MarksUpdated = true
		extra.ExportedMarks = maps.Clone(exportedMarks)
	}

	// 6. Propagate helper-private reference updates (`update by helper`) for
	// confirmed `ok` updates when NOT dry-run, NOT `no-private-update`, and
	// refspecs are advertised!
	if !opts.DryRun && !s.caps.NoPrivateUpdate && len(s.caps.Refspecs) > 0 && s.opts.Updater != nil {
		privBatch, privUpdates, pErr := s.buildPrivatePushUpdates(noFetchCtx, effFmt, activeIndices, statuses, res.Commands)
		if pErr != nil {
			return res, extra, pErr
		}
		if len(privUpdates) > 0 {
			if bu, hasLog := reference.UnwrapAs[reflog.BatchUpdater](s.opts.Updater); hasLog {
				bRes, bErr := bu.UpdateWithLog(noFetchCtx, reflog.Batch{Updates: privBatch})
				if bErr != nil {
					return res, extra, bErr
				}
				for _, outc := range bRes.Outcomes {
					if !outc.Applied {
						return res, extra, &HelperFailureError{
							Helper:      s.helperShort,
							Phase:       "private-update",
							Record:      outc.Update.Name.String(),
							PartialPush: slices.Clone(res.Commands),
							Reason:      "failed applying helper private reference update",
							Cause:       outc.Err,
						}
					}
				}
			} else {
				bRes, bErr := s.opts.Updater.Update(noFetchCtx, reference.Batch{Updates: privUpdates})
				if bErr != nil {
					return res, extra, bErr
				}
				for _, outc := range bRes.Outcomes {
					if !outc.Applied {
						return res, extra, &HelperFailureError{
							Helper:      s.helperShort,
							Phase:       "private-update",
							Record:      outc.Update.Name.String(),
							PartialPush: slices.Clone(res.Commands),
							Reason:      "failed applying helper private reference update",
							Cause:       outc.Err,
						}
					}
				}
			}
			extra.PrivateUpdates = privUpdates
		}
	}

	if len(uncertain) > 0 {
		reason := "export stream terminated before confirming all push commands"
		if exportStreamErr != nil {
			reason = exportStreamErr.Error()
		}
		return res, extra, &HelperFailureError{
			Helper:        s.helperShort,
			Phase:         "export",
			PartialPush:   slices.Clone(res.Commands),
			UncertainRefs: uncertain,
			Reason:        reason,
			Cause:         exportStreamErr,
		}
	}

	if len(rejections) > 0 {
		return res, extra, &transport.PushRejectedError{
			Phase:      mode.String(),
			Rejections: rejections,
			Reason:     "one or more helper push commands were rejected",
		}
	}

	return res, extra, nil
}

func applyPushDestStatus(cr *transport.PushCommandResult, st HelperPushDestinationStatus) {
	if !st.Reported {
		return
	}
	if st.Kind == PushStatusUpToDate {
		cr.Unchanged = true
		cr.State = transport.CommandStateAppliedOrdinary
		return
	}
	if st.OK {
		if len(st.Reports) > 0 {
			cr.State = transport.CommandStateAppliedTakeover
			cr.ActualDestinations = slices.Clone(st.Reports)
		} else {
			cr.State = transport.CommandStateAppliedOrdinary
		}
		cr.Reason = st.Message
		return
	}
	cr.State = transport.CommandStateRejectedBuiltIn
	cr.Reason = cmp.Or(st.Message, st.Kind.String())
}

func (s *helperSession) buildPrivatePushUpdates(
	noFetchCtx context.Context,
	format object.Format,
	activeIndices []int,
	statuses []HelperPushDestinationStatus,
	cmdResults []transport.PushCommandResult,
) ([]reflog.BatchUpdate, []reference.Update, error) {
	var logUpdates []reflog.BatchUpdate
	var updates []reference.Update
	seenPriv := make(map[reference.Name]bool)

	committer := object.Identity{Name: "git-go", Email: "git-go@localhost"}
	if s.opts.Committer.IsSet() {
		committer = s.opts.Committer.ValueOrZero()
	}

	appendOne := func(remoteRef reference.Name, newOID object.ID, isDelete bool) error {
		privStr, ok := MapHelperRefspecs(s.caps.Refspecs, remoteRef.String(), false)
		if !ok || privStr == "" {
			return nil
		}
		privRef, err := reference.NewName(privStr)
		if err != nil || seenPriv[privRef] {
			return err
		}
		seenPriv[privRef] = true

		// Observe current private ref value for CAS expectation.
		exp := reference.ExpectAny()
		if s.opts.LocalReferences != nil {
			val, lErr := s.opts.LocalReferences.Lookup(noFetchCtx, privRef)
			if lErr == nil {
				exp = reference.ExpectValue(val)
			} else if errors.Is(lErr, reference.ErrNotExist) {
				exp = reference.ExpectNoRef()
			} else {
				return lErr
			}
		}

		var target reference.NewState
		if isDelete || !newOID.IsSet() || newOID.IsNull() {
			target = reference.Delete()
		} else {
			dv, vErr := reference.NewDirect(newOID)
			if vErr != nil {
				return vErr
			}
			target = reference.SetValue(dv)
		}
		refUpd := reference.Update{
			Name: privRef,
			Old:  exp,
			New:  target,
		}
		updates = append(updates, refUpd)
		logUpdates = append(logUpdates, reflog.BatchUpdate{
			Name: privRef,
			Old:  exp,
			New:  target,
			Log: opt.Of(reflog.Input{
				Committer: committer,
				Message:   "update by helper",
			}),
		})
		_ = format
		return nil
	}

	for pos, idx := range activeIndices {
		st := statuses[pos]
		cr := cmdResults[idx]
		if !st.Reported || !st.OK || st.Kind == PushStatusUpToDate {
			// Also handle export deletion (`!st.Reported && cr.Command.Delete`) so deleted remote branches prune their private ref!
			if !st.Reported && cr.State == transport.CommandStateAppliedOrdinary && cr.Command.Delete {
				if err := appendOne(cr.Command.Ref, object.ID{}, true); err != nil {
					return nil, nil, err
				}
			}
			continue
		}
		if len(st.Reports) == 0 {
			if err := appendOne(cr.Command.Ref, cr.Command.NewID, cr.Command.Delete); err != nil {
				return nil, nil, err
			}
			continue
		}
		for _, rep := range st.Reports {
			effRef := cr.Command.Ref
			if rep.HasRef {
				effRef = rep.Ref
			}
			effNew := cr.Command.NewID
			if rep.HasNewOID {
				effNew = rep.NewOID
			}
			isDel := cr.Command.Delete && !rep.HasNewOID
			if rep.HasNewOID && rep.NewOID.IsNull() {
				isDel = true
			}
			if err := appendOne(effRef, effNew, isDel); err != nil {
				return nil, nil, err
			}
		}
	}
	return logUpdates, updates, nil
}

func verifyLocalPushClosure(
	noFetchCtx context.Context,
	objs object.Reader,
	shallowBoundary []object.ID,
	tips []object.ID,
) error {
	walkReader := objs
	if len(shallowBoundary) > 0 {
		walkReader = shallow.WithBoundaries(objs, shallowBoundary)
	}
	shallowSet := make(map[object.ID]bool, len(shallowBoundary))
	for _, id := range shallowBoundary {
		shallowSet[id] = true
	}

	visited := make(map[object.ID]bool)
	var verifyTree func(treeID object.ID) error
	verifyTree = func(treeID object.ID) error {
		if visited[treeID] {
			return nil
		}
		visited[treeID] = true
		tObj, err := walkReader.Object(noFetchCtx, treeID)
		if err != nil {
			return err
		}
		tr, ok := tObj.(object.Tree)
		if !ok {
			return &object.UnexpectedObjectTypeError{ID: treeID, Expected: object.KindTree, Actual: tObj.Kind()}
		}
		entries, err := tr.Entries(noFetchCtx)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Mode() == object.ModeGitlink {
				continue
			}
			eid := e.TargetID()
			if e.Mode() == object.ModeDir {
				if err := verifyTree(eid); err != nil {
					return err
				}
				continue
			}
			if visited[eid] {
				continue
			}
			visited[eid] = true
			if _, bErr := walkReader.Object(noFetchCtx, eid); bErr != nil {
				return bErr
			}
		}
		return nil
	}

	var starts []object.Commit
	for _, id := range tips {
		curID := id
		seenTag := make(map[object.ID]bool)
		for {
			obj, err := walkReader.Object(noFetchCtx, curID)
			if err != nil {
				return err
			}
			switch obj.Kind() {
			case object.KindTag:
				if seenTag[curID] {
					return &object.CorruptError{ID: curID, Detail: "tag cycle"}
				}
				seenTag[curID] = true
				visited[curID] = true
				tg := obj.(object.Tag)
				tgt, tErr := tg.Target(noFetchCtx)
				if tErr != nil {
					return tErr
				}
				curID = tgt.ID()
				continue
			case object.KindCommit:
				cm := object.BindReader(obj, walkReader).(object.Commit)
				starts = append(starts, cm)
			case object.KindTree:
				if err := verifyTree(curID); err != nil {
					return err
				}
			case object.KindBlob:
				visited[curID] = true
			}
			break
		}
	}

	if len(starts) > 0 {
		_, walkErr := revision.Walk(noFetchCtx, revision.WalkDefinition{Starts: starts}, func(we revision.WalkEntry) error {
			tr, tErr := we.Commit.Tree(noFetchCtx)
			if tErr != nil {
				return tErr
			}
			if err := verifyTree(tr.ID()); err != nil {
				return err
			}
			if shallowSet[we.Commit.ID()] {
				return nil
			}
			return nil
		})
		if walkErr != nil {
			return walkErr
		}
	}
	return nil
}

// --- Standalone Helper Operations (`List`, `Fetch`, `Push`, `Get`) ---

// ListOptions configures standalone [List] over a remote helper paired with
// [DefaultListOptions].
type ListOptions struct {
	Destination   string
	Helper        HelperSessionOptions
	Format        object.Format
	Objects       object.Reader
	Service       transport.Service
	Origin        urlpolicy.Origin
	UserInitiated bool
	URLPolicy     urlpolicy.Policy
	SchemePolicy  transport.SchemePolicy
	AddressFamily transport.AddressFamily
	Bounds        transport.CarrierBounds
	Events        transport.EventSink
}

// DefaultListOptions returns standard [ListOptions].
func DefaultListOptions() ListOptions {
	return ListOptions{
		Helper:        DefaultHelperSessionOptions(),
		Service:       transport.ServiceUploadPack,
		UserInitiated: true,
		SchemePolicy:  transport.DefaultGitSchemePolicy(),
		Bounds:        transport.DefaultCarrierBounds(),
	}
}

// HelperListResult holds the advertised capabilities and listed references
// returned by [List].
type HelperListResult struct {
	Capabilities CapabilitySet
	Mode         transport.HelperCommandMode
	Response     ListResponse
	Refs         []transport.ServedRef
}

// List invokes the selected remote helper, reads `capabilities`, and executes
// `list` (or `list for-push`), returning the parsed capability set and resolved
// listing.
func List(ctx context.Context, opts ListOptions) (HelperListResult, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in List is misuse")
	}
	var out HelperListResult
	svc := cmp.Or(opts.Service, transport.ServiceUploadPack)

	// 1. Format mismatch & invalid local options BEFORE cancellation or program
	// invocation.
	effFmt, fErr := checkHelperPreflightFormat("List", object.FormatUnset, opts.Format, opts.Objects, nil)
	if fErr != nil {
		return out, fErr
	}
	if !svc.Valid() {
		return out, &transport.InvalidClientRequestError{Op: "List", Field: "Service", Value: string(svc), Reason: "invalid service"}
	}
	if err := transport.ValidateCarrierBounds(opts.Bounds, "helper", "preflight", opts.Destination); err != nil {
		return out, WrapHelperCodecError(err, "", "preflight")
	}
	if err := ValidateControlBounds(opts.Helper.ControlBounds, "helper", "preflight"); err != nil {
		return out, WrapHelperCodecError(err, "", "preflight")
	}
	addr, aErr := transport.ParseAddress(opts.Destination)
	if aErr != nil {
		return out, WrapHelperCodecError(aErr, "", "address")
	}
	if _, _, _, iErr := HelperInvocationArgs(opts.Helper.RemoteName, addr); iErr != nil {
		return out, WrapHelperCodecError(iErr, "", "invoke")
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}

	sreq := transport.ServiceRequest{
		Address:        addr,
		Origin:         opts.Origin,
		UserInitiated:  opts.UserInitiated,
		Service:        svc,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         opts.Bounds,
		AddressFamily:  opts.AddressFamily,
		URLPolicy:      opts.URLPolicy,
		SchemePolicy:   opts.SchemePolicy,
		Events:         opts.Events,
	}
	if sreq.Origin.Kind != "" {
		if err := urlpolicy.Check(ctx, sreq.URLPolicy, urlpolicy.URLCheckRequest{Target: addr.Raw(), Origin: sreq.Origin}); err != nil {
			return out, err
		}
	}
	if sreq.SchemePolicy != nil {
		schemeKey := addr.PolicyScheme()
		if addr.Kind() == transport.AddressHelper {
			schemeKey = strings.ToLower(addr.Helper())
		}
		if !sreq.SchemePolicy.AllowScheme(transport.SchemeCheckRequest{Scheme: strings.ToLower(schemeKey), UserInitiated: sreq.UserInitiated}) {
			return out, transport.NewCarrierFailureError(schemeKey, transport.ConversationUnknown, "scheme-policy", addr.Raw(), fmt.Sprintf("protocol %q is not allowed", schemeKey), nil)
		}
	}

	cOpts := helperSessionToCarrierOptions(opts.Helper)
	cOpts.Format = effFmt
	cOpts.Objects = opts.Objects

	sess, err := startHelperSession(ctx, cOpts, sreq, nil)
	if err != nil {
		return out, WrapHelperCodecError(err, addr.Helper(), "open")
	}
	defer func() { _ = sess.Close() }()

	sess.mu.Lock()
	defer sess.mu.Unlock()
	out.Capabilities = sess.caps
	resp, mode, err := sess.executeListLocked(ctx, svc, effFmt)
	out.Mode = mode
	if err != nil {
		return out, err
	}
	out.Response = resp
	out.Refs = resp.ToServedRefs()
	return out, nil
}

// TransferFetchOptions configures standalone [Fetch] over a remote helper
// without duplicating client [transport.FetchOptions] capabilities or `Events`,
// paired with [DefaultTransferFetchOptions].
type TransferFetchOptions struct {
	Destination          string
	Helper               HelperSessionOptions
	Fetch                transport.FetchOptions
	RequireDirectoryMode bool
	Origin               urlpolicy.Origin
	UserInitiated        bool
	URLPolicy            urlpolicy.Policy
	SchemePolicy         transport.SchemePolicy
	AddressFamily        transport.AddressFamily
	Bounds               transport.CarrierBounds
}

// DefaultTransferFetchOptions returns standard [TransferFetchOptions].
func DefaultTransferFetchOptions() TransferFetchOptions {
	return TransferFetchOptions{
		Helper:        DefaultHelperSessionOptions(),
		Fetch:         transport.DefaultFetchOptions(),
		UserInitiated: true,
		SchemePolicy:  transport.DefaultGitSchemePolicy(),
		Bounds:        transport.DefaultCarrierBounds(),
	}
}

// TransferFetchResult holds the client fetch result, selected helper capability
// set, lock paths, `connectivity-ok` evidence, verification report, marks
// changes, and helper configuration changes produced by [Fetch].
type TransferFetchResult struct {
	Capabilities       CapabilitySet
	Client             transport.FetchResult
	LockPaths          []string
	ConnectivityOK     bool
	VerificationReport object.VerifyReport
	ConfigChanges      []HelperConfigChange
	MarksUpdated       bool
	ExportedMarks      map[uint64]object.ID
	PrivateUpdates     []reference.Update
}

func isNilQuarantineProvider(p DirectoryQuarantineProvider) bool {
	if p == nil {
		return true
	}
	fn, ok := p.(DirectoryQuarantineProviderFunc)
	return ok && fn == nil
}

func isNilDownloadAuthority(d DownloadAuthority) bool {
	if d == nil {
		return true
	}
	fn, ok := d.(DownloadAuthorityFunc)
	return ok && fn == nil
}

// Fetch executes a helper `fetch` or `import` (`bidi-import`) transfer with
// strict preflight precedence, dry-run quarantine verification + discard, and
// delayed or immediate publication.
func Fetch(ctx context.Context, opts TransferFetchOptions) (TransferFetchResult, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in Fetch is misuse")
	}
	var out TransferFetchResult

	// 1. Format mismatch FIRST!
	effFmt, fErr := checkHelperPreflightFormat("Fetch", object.FormatUnset, opts.Fetch.Format, opts.Fetch.Objects, opts.Fetch.Persister)
	if fErr != nil {
		return out, fErr
	}
	for i, id := range opts.Fetch.WantIDs {
		if !id.IsSet() || id.IsNull() || !id.Format().Valid() {
			return out, &transport.InvalidClientRequestError{Op: "Fetch", Field: fmt.Sprintf("WantIDs[%d]", i), Value: id.String(), Reason: "invalid want ID"}
		}
		if effFmt.Valid() && id.Format() != effFmt {
			return out, &object.FormatMismatchError{Expected: effFmt, Actual: id.Format(), ID: id}
		}
		effFmt = id.Format()
	}

	// 2. Invalid local command / option / address values NEXT!
	for i, wr := range opts.Fetch.WantRefs {
		if wr.IsZero() {
			return out, &transport.InvalidClientRequestError{Op: "Fetch", Field: fmt.Sprintf("WantRefs[%d]", i), Reason: "empty WantRef"}
		}
	}
	if err := transport.ValidateCarrierBounds(opts.Bounds, "helper", "preflight", opts.Destination); err != nil {
		return out, WrapHelperCodecError(err, "", "preflight")
	}
	if err := ValidateControlBounds(opts.Helper.ControlBounds, "helper", "preflight"); err != nil {
		return out, WrapHelperCodecError(err, "", "preflight")
	}
	addr, aErr := transport.ParseAddress(opts.Destination)
	if aErr != nil {
		return out, WrapHelperCodecError(aErr, "", "address")
	}
	if _, _, _, iErr := HelperInvocationArgs(opts.Helper.RemoteName, addr); iErr != nil {
		return out, WrapHelperCodecError(iErr, "", "invoke")
	}

	// 3. Missing required local directory capability NEXT!
	if opts.RequireDirectoryMode && isNilQuarantineProvider(opts.Helper.DirectoryQuarantine) {
		return out, &transport.CapabilityMissingError{
			Service: transport.ServiceUploadPack,
			Phase:   "preflight",
			Feature: "directory",
			Reason:  "directory-backed object store capability is required before helper invocation",
		}
	}

	// 4. Already raised cancellation NEXT!
	if err := ctx.Err(); err != nil {
		return out, err
	}

	sreq := transport.ServiceRequest{
		Address:        addr,
		Origin:         opts.Origin,
		UserInitiated:  opts.UserInitiated,
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         opts.Bounds,
		AddressFamily:  opts.AddressFamily,
		URLPolicy:      opts.URLPolicy,
		SchemePolicy:   opts.SchemePolicy,
		Events:         opts.Fetch.Events,
	}
	if sreq.Origin.Kind != "" {
		if err := urlpolicy.Check(ctx, sreq.URLPolicy, urlpolicy.URLCheckRequest{Target: addr.Raw(), Origin: sreq.Origin}); err != nil {
			return out, err
		}
	}
	if sreq.SchemePolicy != nil {
		schemeKey := addr.PolicyScheme()
		if addr.Kind() == transport.AddressHelper {
			schemeKey = strings.ToLower(addr.Helper())
		}
		if !sreq.SchemePolicy.AllowScheme(transport.SchemeCheckRequest{Scheme: strings.ToLower(schemeKey), UserInitiated: sreq.UserInitiated}) {
			return out, transport.NewCarrierFailureError(schemeKey, transport.ConversationUnknown, "scheme-policy", addr.Raw(), fmt.Sprintf("protocol %q is not allowed", schemeKey), nil)
		}
	}

	cOpts := helperSessionToCarrierOptions(opts.Helper)
	cOpts.Format = effFmt
	cOpts.Objects = opts.Fetch.Objects
	cOpts.Persister = opts.Fetch.Persister
	cOpts.Publisher = opts.Fetch.Publisher
	cOpts.Shallow = opts.Fetch.Shallow
	cOpts.Promisor = opts.Fetch.Promisor

	sess, err := startHelperSession(ctx, cOpts, sreq, nil)
	if err != nil {
		return out, WrapHelperCodecError(err, addr.Helper(), "open")
	}
	defer func() { _ = sess.Close() }()

	sess.mu.Lock()
	defer sess.mu.Unlock()
	out.Capabilities = sess.caps

	mode, mErr := sess.selectHelperModeLocked(transport.ServiceUploadPack)
	if mErr != nil {
		return out, mErr
	}
	if len(opts.Fetch.ServerOptions) > 0 {
		return out, &transport.CapabilityMissingError{
			Service: transport.ServiceUploadPack,
			Phase:   "fetch",
			Feature: "server-option",
			Reason:  "remote helper line protocol does not support server-option",
		}
	}

	cRes, extra, rep, runErr := sess.runFetchOrImportLocked(ctx, mode, effFmt, opts.Fetch, opts.Fetch.DryRun)
	out.Client = cRes
	out.LockPaths = extra.LockPaths
	out.ConnectivityOK = extra.ConnectivityOK
	out.VerificationReport = rep
	out.ConfigChanges = extra.ConfigChanges
	out.MarksUpdated = extra.MarksUpdated
	out.ExportedMarks = extra.ExportedMarks
	out.PrivateUpdates = extra.PrivateUpdates
	return out, runErr
}

// TransferPushOptions configures standalone [Push] over a remote helper without
// duplicating client [transport.PushOptions] capabilities or `Events`, paired
// with [DefaultTransferPushOptions].
type TransferPushOptions struct {
	Destination          string
	Helper               HelperSessionOptions
	Push                 transport.PushOptions
	RequireDirectoryMode bool
	Origin               urlpolicy.Origin
	UserInitiated        bool
	URLPolicy            urlpolicy.Policy
	SchemePolicy         transport.SchemePolicy
	AddressFamily        transport.AddressFamily
	Bounds               transport.CarrierBounds
}

// DefaultTransferPushOptions returns standard [TransferPushOptions].
func DefaultTransferPushOptions() TransferPushOptions {
	pOpts := transport.DefaultPushOptions()
	pOpts.Helper.RequireFastForward = true
	return TransferPushOptions{
		Helper:        DefaultHelperSessionOptions(),
		Push:          pOpts,
		UserInitiated: true,
		SchemePolicy:  transport.DefaultGitSchemePolicy(),
		Bounds:        transport.DefaultCarrierBounds(),
	}
}

// TransferPushResult holds the client push result, selected helper capability
// set, applied helper-private reference updates, marks updates, and helper
// configuration changes produced by [Push].
type TransferPushResult struct {
	Capabilities   CapabilitySet
	Client         transport.PushResult
	ConfigChanges  []HelperConfigChange
	PrivateUpdates []reference.Update
	MarksUpdated   bool
	ExportedMarks  map[uint64]object.ID
}

// Push executes a helper `push` or `export` transfer with strict preflight
// precedence, remote `cas` option enforcement, `ok`/`error` report mapping, and
// helper-private reference propagation.
func Push(ctx context.Context, opts TransferPushOptions) (TransferPushResult, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in Push is misuse")
	}
	var out TransferPushResult

	// 1. Format mismatch FIRST!
	effFmt, fErr := checkHelperPreflightFormat("Push", object.FormatUnset, opts.Push.Format, opts.Push.Objects, nil)
	if fErr != nil {
		return out, fErr
	}
	seenDst := make(map[reference.Name]bool, len(opts.Push.Commands))
	for i, cmd := range opts.Push.Commands {
		if cmd.ExpectKind == transport.PushExpectID {
			if !cmd.ExpectedID.IsSet() || cmd.ExpectedID.IsNull() || !cmd.ExpectedID.Format().Valid() {
				return out, &transport.InvalidClientRequestError{Op: "Push", Field: fmt.Sprintf("Commands[%d].ExpectedID", i), Value: cmd.ExpectedID.String(), Reason: "invalid ExpectedID"}
			}
			if effFmt.Valid() && cmd.ExpectedID.Format() != effFmt {
				return out, &object.FormatMismatchError{Expected: effFmt, Actual: cmd.ExpectedID.Format(), ID: cmd.ExpectedID}
			}
			effFmt = cmd.ExpectedID.Format()
		}
		if !cmd.Delete {
			if !cmd.NewID.IsSet() || cmd.NewID.IsNull() || !cmd.NewID.Format().Valid() {
				return out, &transport.InvalidClientRequestError{Op: "Push", Field: fmt.Sprintf("Commands[%d].NewID", i), Value: cmd.NewID.String(), Reason: "invalid NewID"}
			}
			if effFmt.Valid() && cmd.NewID.Format() != effFmt {
				return out, &object.FormatMismatchError{Expected: effFmt, Actual: cmd.NewID.Format(), ID: cmd.NewID}
			}
			effFmt = cmd.NewID.Format()
		}
	}

	// 2. Invalid local command / option / address values NEXT!
	for i, cmd := range opts.Push.Commands {
		if cmd.Ref.IsZero() {
			return out, &transport.InvalidClientRequestError{Op: "Push", Field: fmt.Sprintf("Commands[%d].Ref", i), Reason: "empty destination reference"}
		}
		if seenDst[cmd.Ref] {
			return out, &transport.InvalidClientRequestError{Op: "Push", Field: fmt.Sprintf("Commands[%d].Ref", i), Value: cmd.Ref.String(), Reason: "duplicate destination reference"}
		}
		seenDst[cmd.Ref] = true
		if !cmd.ExpectKind.Valid() {
			return out, &transport.InvalidClientRequestError{Op: "Push", Field: fmt.Sprintf("Commands[%d].ExpectKind", i), Reason: "invalid ExpectKind"}
		}
	}
	for i, po := range opts.Push.PushOptions {
		if strings.IndexByte(po, 0) >= 0 || strings.IndexByte(po, '\n') >= 0 {
			return out, &transport.InvalidClientRequestError{Op: "Push", Field: fmt.Sprintf("PushOptions[%d]", i), Reason: "push option forbids NUL and LF"}
		}
	}
	if err := transport.ValidateCarrierBounds(opts.Bounds, "helper", "preflight", opts.Destination); err != nil {
		return out, WrapHelperCodecError(err, "", "preflight")
	}
	if err := ValidateControlBounds(opts.Helper.ControlBounds, "helper", "preflight"); err != nil {
		return out, WrapHelperCodecError(err, "", "preflight")
	}
	addr, aErr := transport.ParseAddress(opts.Destination)
	if aErr != nil {
		return out, WrapHelperCodecError(aErr, "", "address")
	}
	if _, _, _, iErr := HelperInvocationArgs(opts.Helper.RemoteName, addr); iErr != nil {
		return out, WrapHelperCodecError(iErr, "", "invoke")
	}

	// 3. Missing required local directory capability NEXT!
	if opts.RequireDirectoryMode && isNilQuarantineProvider(opts.Helper.DirectoryQuarantine) {
		return out, &transport.CapabilityMissingError{
			Service: transport.ServiceReceivePack,
			Phase:   "preflight",
			Feature: "directory",
			Reason:  "directory-backed object store capability is required before helper invocation",
		}
	}

	// 4. Already raised cancellation NEXT!
	if err := ctx.Err(); err != nil {
		return out, err
	}

	sreq := transport.ServiceRequest{
		Address:        addr,
		Origin:         opts.Origin,
		UserInitiated:  opts.UserInitiated,
		Service:        transport.ServiceReceivePack,
		OfferedVersion: transport.ProtocolV0,
		Bounds:         opts.Bounds,
		AddressFamily:  opts.AddressFamily,
		URLPolicy:      opts.URLPolicy,
		SchemePolicy:   opts.SchemePolicy,
		Events:         opts.Push.Events,
	}
	if sreq.Origin.Kind != "" {
		if err := urlpolicy.Check(ctx, sreq.URLPolicy, urlpolicy.URLCheckRequest{Target: addr.Raw(), Origin: sreq.Origin}); err != nil {
			return out, err
		}
	}
	if sreq.SchemePolicy != nil {
		schemeKey := addr.PolicyScheme()
		if addr.Kind() == transport.AddressHelper {
			schemeKey = strings.ToLower(addr.Helper())
		}
		if !sreq.SchemePolicy.AllowScheme(transport.SchemeCheckRequest{Scheme: strings.ToLower(schemeKey), UserInitiated: sreq.UserInitiated}) {
			return out, transport.NewCarrierFailureError(schemeKey, transport.ConversationUnknown, "scheme-policy", addr.Raw(), fmt.Sprintf("protocol %q is not allowed", schemeKey), nil)
		}
	}

	cOpts := helperSessionToCarrierOptions(opts.Helper)
	cOpts.Format = effFmt
	cOpts.Objects = opts.Push.Objects

	sess, err := startHelperSession(ctx, cOpts, sreq, nil)
	if err != nil {
		return out, WrapHelperCodecError(err, addr.Helper(), "open")
	}
	defer func() { _ = sess.Close() }()

	sess.mu.Lock()
	defer sess.mu.Unlock()
	out.Capabilities = sess.caps

	pRes, extra, runErr := sess.runPushOrExportLocked(ctx, effFmt, opts.Push)
	out.Client = pRes
	out.ConfigChanges = extra.ConfigChanges
	out.PrivateUpdates = extra.PrivateUpdates
	out.MarksUpdated = extra.MarksUpdated
	out.ExportedMarks = extra.ExportedMarks
	return out, runErr
}

// GetOptions configures standalone [Get] over a remote helper advertising the
// `get` capability, paired with [DefaultGetOptions].
type GetOptions struct {
	Destination   string
	URI           string
	Path          string
	Helper        HelperSessionOptions
	Origin        urlpolicy.Origin
	URIOrigin     urlpolicy.Origin
	UserInitiated bool
	URLPolicy     urlpolicy.Policy
	SchemePolicy  transport.SchemePolicy
	AddressFamily transport.AddressFamily
	Bounds        transport.CarrierBounds
	Events        transport.EventSink
}

// DefaultGetOptions returns standard [GetOptions].
func DefaultGetOptions() GetOptions {
	return GetOptions{
		Helper:        DefaultHelperSessionOptions(),
		UserInitiated: true,
		SchemePolicy:  transport.DefaultGitSchemePolicy(),
		Bounds:        transport.DefaultCarrierBounds(),
	}
}

// GetResult summarizes a completed helper `get <uri> <path>` download.
type GetResult struct {
	Capabilities        CapabilitySet
	ApprovedPath        string
	HasTempContinuation bool
	TempPath            string
}

// Get executes one `get <uri> <path>\n` auxiliary download through a remote
// helper after validating URI/path syntax, URL and scheme policies, and
// caller-owned download path authority.
func Get(ctx context.Context, opts GetOptions) (GetResult, error) {
	if ctx == nil {
		panic("remotehelper: nil context.Context in Get is misuse")
	}
	var out GetResult

	// 1. Validate local URI, path, bounds, and address BEFORE cancellation or
	// program invocation.
	if _, err := FormatGetCommand(opts.URI, opts.Path); err != nil {
		return out, WrapHelperCodecError(err, "", "get")
	}
	if err := transport.ValidateCarrierBounds(opts.Bounds, "helper", "preflight", opts.Destination); err != nil {
		return out, WrapHelperCodecError(err, "", "preflight")
	}
	if err := ValidateControlBounds(opts.Helper.ControlBounds, "helper", "preflight"); err != nil {
		return out, WrapHelperCodecError(err, "", "preflight")
	}
	addr, aErr := transport.ParseAddress(opts.Destination)
	if aErr != nil {
		return out, WrapHelperCodecError(aErr, "", "address")
	}
	uriAddr, uErr := transport.ParseAddress(opts.URI)
	if uErr != nil {
		return out, WrapHelperCodecError(uErr, "", "get")
	}
	if _, _, _, iErr := HelperInvocationArgs(opts.Helper.RemoteName, addr); iErr != nil {
		return out, WrapHelperCodecError(iErr, "", "invoke")
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}

	// 2. Check URL and scheme policy for BOTH the helper destination and the
	// download URI BEFORE helper invocation or path use.
	if opts.Origin.Kind != "" {
		if err := urlpolicy.Check(ctx, opts.URLPolicy, urlpolicy.URLCheckRequest{Target: addr.Raw(), Origin: opts.Origin}); err != nil {
			return out, err
		}
	}
	uriOrigin := opts.URIOrigin
	if uriOrigin.Kind == "" {
		uriOrigin = opts.Origin
	}
	if uriOrigin.Kind != "" {
		if err := urlpolicy.Check(ctx, opts.URLPolicy, urlpolicy.URLCheckRequest{Target: opts.URI, Origin: uriOrigin}); err != nil {
			return out, err
		}
	}
	if opts.SchemePolicy != nil {
		destScheme := addr.PolicyScheme()
		if addr.Kind() == transport.AddressHelper {
			destScheme = strings.ToLower(addr.Helper())
		}
		if !opts.SchemePolicy.AllowScheme(transport.SchemeCheckRequest{Scheme: strings.ToLower(destScheme), UserInitiated: opts.UserInitiated}) {
			return out, transport.NewCarrierFailureError(destScheme, transport.ConversationUnknown, "scheme-policy", addr.Raw(), fmt.Sprintf("protocol %q is not allowed", destScheme), nil)
		}
		uriScheme := uriAddr.PolicyScheme()
		if !opts.SchemePolicy.AllowScheme(transport.SchemeCheckRequest{
			Scheme:        strings.ToLower(uriScheme),
			UserInitiated: opts.UserInitiated && uriOrigin.Kind == "",
		}) {
			return out, transport.NewCarrierFailureError(uriScheme, transport.ConversationUnknown, "scheme-policy", opts.URI, fmt.Sprintf("download URI protocol %q is not allowed", uriScheme), nil)
		}
	}

	// 3. Approve caller-owned download path.
	if isNilDownloadAuthority(opts.Helper.Downloads) {
		return out, &HelperFailureError{
			Helper: addr.Helper(),
			Phase:  "get",
			Reason: "no DownloadAuthority configured for helper get",
		}
	}
	approval, dErr := opts.Helper.Downloads.ApproveDownload(ctx, opts.Path)
	if dErr != nil {
		return out, WrapHelperCodecError(dErr, addr.Helper(), "get")
	}
	if approval.HostPath == "" {
		approval.HostPath = opts.Path
	}
	if _, err := FormatGetCommand(opts.URI, approval.HostPath); err != nil {
		return out, WrapHelperCodecError(err, addr.Helper(), "get")
	}
	out.ApprovedPath = approval.HostPath
	out.HasTempContinuation = approval.TempPath != ""
	out.TempPath = approval.TempPath

	sreq := transport.ServiceRequest{
		Address:        addr,
		Origin:         opts.Origin,
		UserInitiated:  opts.UserInitiated,
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         opts.Bounds,
		AddressFamily:  opts.AddressFamily,
		URLPolicy:      opts.URLPolicy,
		SchemePolicy:   opts.SchemePolicy,
		Events:         opts.Events,
	}
	sess, err := startHelperSession(ctx, helperSessionToCarrierOptions(opts.Helper), sreq, nil)
	if err != nil {
		return out, WrapHelperCodecError(err, addr.Helper(), "open")
	}
	defer func() { _ = sess.Close() }()

	sess.mu.Lock()
	defer sess.mu.Unlock()
	out.Capabilities = sess.caps
	if !sess.caps.Get {
		return out, &transport.CapabilityMissingError{
			Service: transport.ServiceUploadPack,
			Phase:   "get",
			Feature: "get",
			Reason:  fmt.Sprintf("remote helper %q does not advertise get capability", sess.helperShort),
		}
	}

	if err := WriteGetCommand(ctx, sess.stdinWriter(ctx, "get"), opts.URI, approval.HostPath); err != nil {
		return out, WrapHelperCodecError(err, sess.helperShort, "get")
	}
	if err := readGetReplyFromControl(ctx, sess.ctrl); err != nil {
		return out, WrapHelperCodecError(err, sess.helperShort, "get")
	}
	if cErr := sess.closeControlProcessLocked(ctx, true); cErr != nil {
		return out, WrapHelperCodecError(cErr, sess.helperShort, "close")
	}
	return out, nil
}

func checkHelperPreflightFormat(
	op string,
	carrierFmt object.Format,
	opFmt object.Format,
	objs object.Reader,
	pers object.Persister,
) (object.Format, error) {
	var resolved object.Format
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			resolved = f.Format()
		}
	}
	if pers != nil {
		if f, ok := object.UnwrapAs[object.Formatter](pers); ok && f.Format().Valid() {
			if resolved.Valid() && f.Format() != resolved {
				return object.FormatUnset, &object.FormatMismatchError{Expected: resolved, Actual: f.Format()}
			}
			resolved = f.Format()
		}
	}
	if carrierFmt != object.FormatUnset {
		if !carrierFmt.Valid() {
			return object.FormatUnset, &transport.InvalidClientRequestError{Op: op, Field: "Carrier.Format", Reason: "invalid object format"}
		}
		if resolved.Valid() && carrierFmt != resolved {
			return object.FormatUnset, &object.FormatMismatchError{Expected: resolved, Actual: carrierFmt}
		}
		resolved = carrierFmt
	}
	if opFmt != object.FormatUnset {
		if !opFmt.Valid() {
			return object.FormatUnset, &transport.InvalidClientRequestError{Op: op, Field: "Format", Reason: "invalid object format"}
		}
		if resolved.Valid() && opFmt != resolved {
			return object.FormatUnset, &object.FormatMismatchError{Expected: resolved, Actual: opFmt}
		}
		resolved = opFmt
	}
	return resolved, nil
}
