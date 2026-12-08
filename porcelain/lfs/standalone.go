package lfs

import (
	"context"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
	lfsagent "github.com/greatliontech/git-go/lfs/agent"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

func isNilStandaloneFactory(f lfs.StandaloneFactory) bool {
	if f == nil {
		return true
	}
	if fn, ok := f.(lfs.StandaloneFactoryFunc); ok && fn == nil {
		return true
	}
	return false
}

// StandaloneFileOptions configures [UploadStandaloneFile],
// [DownloadStandaloneFile], and [TransferStandaloneFile] using plain scalar and
// narrow capability fields paired with [DefaultStandaloneFileOptions].
type StandaloneFileOptions struct {
	Remote            string
	StandaloneFactory lfs.StandaloneFactory
	SchemePolicy      transport.SchemePolicy
	UserInitiated     bool
	URLPolicy         urlpolicy.Policy
	Origin            urlpolicy.Origin
	Bounds            lfs.IOBounds
}

// DefaultStandaloneFileOptions returns [StandaloneFileOptions] initialized with
// [lfs.DefaultIOBounds], [transport.DefaultGitSchemePolicy], and
// `UserInitiated: true` for explicit caller-supplied local-file operations
// (`Origin.Kind == ""`).
func DefaultStandaloneFileOptions() StandaloneFileOptions {
	return StandaloneFileOptions{
		SchemePolicy:  transport.DefaultGitSchemePolicy(),
		UserInitiated: true,
		Bounds:        lfs.DefaultIOBounds(),
	}
}

func parseStandaloneRemoteAddress(remoteTarget string) (transport.Address, error) {
	redactedTarget := lfs.RedactEndpoint(remoteTarget)
	if strings.TrimSpace(remoteTarget) == "" {
		return transport.Address{}, &lfs.EndpointUnavailableError{
			Op:     "standalone-file",
			Reason: "standalone-file requires a non-empty local-path or file:// remote",
		}
	}
	addr, pErr := transport.ParseAddress(remoteTarget)
	if pErr != nil || (addr.Kind() != transport.AddressFile && addr.Kind() != transport.AddressLocal) {
		return transport.Address{}, &lfs.EndpointUnavailableError{
			Op:       "standalone-file",
			Endpoint: redactedTarget,
			Reason:   "standalone-file requires a local-path or file:// remote",
			Cause:    credential.RedactError(pErr),
		}
	}
	return addr, nil
}

func openAuthorizedRemoteFileStore(
	ctx context.Context,
	remoteTarget string,
	addr transport.Address,
	op lfs.TransferOperation,
	factory lfs.StandaloneFactory,
	schemePolicy transport.SchemePolicy,
	userInitiated bool,
	uPol urlpolicy.Policy,
	orig urlpolicy.Origin,
) (lfs.PayloadReadWriter, io.Closer, error) {
	redactedTarget := lfs.RedactEndpoint(remoteTarget)
	if orig.Kind != "" || uPol != nil {
		if err := urlpolicy.Check(ctx, uPol, urlpolicy.URLCheckRequest{
			Target: remoteTarget,
			Origin: orig,
		}); err != nil {
			return nil, nil, err
		}
	}
	if schemePolicy == nil {
		return nil, nil, transport.NewCarrierFailureError("file", transport.ConversationUnknown, "standalone-file", redactedTarget, `protocol "file" is disabled (nil SchemePolicy)`, nil)
	}
	if fn, ok := schemePolicy.(transport.SchemePolicyFunc); ok && fn == nil {
		return nil, nil, transport.NewCarrierFailureError("file", transport.ConversationUnknown, "standalone-file", redactedTarget, `protocol "file" is disabled (nil SchemePolicyFunc)`, nil)
	}
	effectiveUserInit := userInitiated && orig.Kind == ""
	if !schemePolicy.AllowScheme(transport.SchemeCheckRequest{Scheme: "file", UserInitiated: effectiveUserInit}) {
		return nil, nil, transport.NewCarrierFailureError("file", transport.ConversationUnknown, "standalone-file", redactedTarget, `protocol "file" is disabled by SchemePolicy`, nil)
	}
	rw, closer, err := factory.OpenStandaloneStore(ctx, lfs.StandaloneOpenRequest{
		Target:    remoteTarget,
		LocalPath: addr.Path(),
		IsFileURL: addr.Kind() == transport.AddressFile,
		Operation: op,
		URLPolicy: uPol,
		Origin:    orig,
	})
	if err != nil {
		return nil, nil, err
	}
	if rw == nil {
		if closer != nil {
			_ = closer.Close()
		}
		return nil, nil, &lfs.EndpointUnavailableError{
			Op:       "standalone-file",
			Endpoint: redactedTarget,
			Reason:   "standalone-file factory returned nil PayloadReadWriter",
		}
	}
	return rw, closer, nil
}

// UploadStandaloneFile executes the in-process `lfs-standalone-file` upload
// adapter from narrow `src` ([lfs.PayloadReader]) into the local-path/`file://`
// remote holding opened via `opts.StandaloneFactory` without HTTP batch calls
// or subprocesses.
func UploadStandaloneFile(
	ctx context.Context,
	src lfs.PayloadReader,
	pairs []lfs.PayloadPair,
	opts StandaloneFileOptions,
) ([]lfshttp.ItemOutcome, error) {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in UploadStandaloneFile is misuse")
	}
	if src == nil {
		return nil, &lfs.InvalidOptionsError{Op: "standalone-file", Option: "Source", Reason: "Source PayloadReader is required"}
	}
	if err := lfs.ValidateIOBounds("standalone-file", opts.Bounds); err != nil {
		return nil, err
	}
	dedupPairs, pErr := lfs.ValidateBatchPairs("standalone-file", pairs)
	if pErr != nil {
		return nil, pErr
	}
	addr, aErr := parseStandaloneRemoteAddress(opts.Remote)
	if aErr != nil {
		return nil, aErr
	}
	if isNilStandaloneFactory(opts.StandaloneFactory) {
		return nil, &lfs.InvalidOptionsError{Op: "standalone-file", Option: "StandaloneFactory", Reason: "StandaloneFactory is required"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	remoteStore, closer, err := openAuthorizedRemoteFileStore(
		ctx,
		opts.Remote,
		addr,
		lfs.TransferUpload,
		opts.StandaloneFactory,
		opts.SchemePolicy,
		opts.UserInitiated,
		opts.URLPolicy,
		opts.Origin,
	)
	if err != nil {
		return nil, err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}

	return copyPayloadsWithDirection(ctx, "standalone-file", lfs.StandaloneFileAdapterName, true, src, remoteStore, dedupPairs, opts.Bounds)
}

// DownloadStandaloneFile executes the in-process `lfs-standalone-file` download
// adapter from the local-path/`file://` remote holding opened via
// `opts.StandaloneFactory` into narrow `dst` ([lfs.PayloadWriter]) without HTTP
// batch calls or subprocesses.
func DownloadStandaloneFile(
	ctx context.Context,
	dst lfs.PayloadWriter,
	pairs []lfs.PayloadPair,
	opts StandaloneFileOptions,
) ([]lfshttp.ItemOutcome, error) {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in DownloadStandaloneFile is misuse")
	}
	if dst == nil {
		return nil, &lfs.InvalidOptionsError{Op: "standalone-file", Option: "Destination", Reason: "Destination PayloadWriter is required"}
	}
	if err := lfs.ValidateIOBounds("standalone-file", opts.Bounds); err != nil {
		return nil, err
	}
	dedupPairs, pErr := lfs.ValidateBatchPairs("standalone-file", pairs)
	if pErr != nil {
		return nil, pErr
	}
	addr, aErr := parseStandaloneRemoteAddress(opts.Remote)
	if aErr != nil {
		return nil, aErr
	}
	if isNilStandaloneFactory(opts.StandaloneFactory) {
		return nil, &lfs.InvalidOptionsError{Op: "standalone-file", Option: "StandaloneFactory", Reason: "StandaloneFactory is required"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	remoteStore, closer, err := openAuthorizedRemoteFileStore(
		ctx,
		opts.Remote,
		addr,
		lfs.TransferDownload,
		opts.StandaloneFactory,
		opts.SchemePolicy,
		opts.UserInitiated,
		opts.URLPolicy,
		opts.Origin,
	)
	if err != nil {
		return nil, err
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}

	return copyPayloadsWithDirection(ctx, "standalone-file", lfs.StandaloneFileAdapterName, false, remoteStore, dst, dedupPairs, opts.Bounds)
}

// TransferStandaloneFile dispatches `op` (`download` or `upload`) between
// `localStore` and the local-path/`file://` remote holding via
// [UploadStandaloneFile] or [DownloadStandaloneFile].
func TransferStandaloneFile(
	ctx context.Context,
	op lfs.TransferOperation,
	localStore lfs.PayloadReadWriter,
	pairs []lfs.PayloadPair,
	opts StandaloneFileOptions,
) ([]lfshttp.ItemOutcome, error) {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in TransferStandaloneFile is misuse")
	}
	if !op.ValidDirection() {
		return nil, &lfs.InvalidOptionsError{Op: "standalone-file", Option: "Operation", Value: string(op), Reason: "Operation must be download or upload"}
	}
	if localStore == nil {
		return nil, &lfs.InvalidOptionsError{Op: "standalone-file", Option: "LocalStore", Reason: "LocalStore is required"}
	}
	if op == lfs.TransferUpload {
		return UploadStandaloneFile(ctx, localStore, pairs, opts)
	}
	return DownloadStandaloneFile(ctx, localStore, pairs, opts)
}

func stagingHostDirOf(ctx context.Context, t filetree.Tree) string {
	root, ok, _ := filetree.ResolveHostRoot(context.WithoutCancel(ctx), t)
	if ok {
		return root
	}
	return ""
}

func hasTopLevelTreeCapability[T any](t any) bool {
	if _, ok := t.(T); ok {
		return true
	}
	if ic, ok := t.(filetree.TreeCapabilityInterceptor); ok {
		for _, c := range ic.InterceptedTreeCapabilities() {
			if c != nil {
				if _, ok := c.(T); ok {
					return true
				}
			}
		}
	}
	return false
}

// StandaloneFileAgentHandlerOptions configures [NewStandaloneFileAgentHandler]
// and [ServeStandaloneFileAgent] using plain scalar and confined capability
// fields paired with [DefaultStandaloneFileAgentHandlerOptions].
type StandaloneFileAgentHandlerOptions struct {
	StagingTree       filetree.Tree
	Remote            string
	StandaloneFactory lfs.StandaloneFactory
	SchemePolicy      transport.SchemePolicy
	UserInitiated     bool
	URLPolicy         urlpolicy.Policy
	Origin            urlpolicy.Origin
	Bounds            lfs.IOBounds
}

// DefaultStandaloneFileAgentHandlerOptions returns
// [StandaloneFileAgentHandlerOptions] initialized with [lfs.DefaultIOBounds],
// [transport.DefaultGitSchemePolicy], and `UserInitiated: true` for explicit
// caller-supplied local-file operations (`Origin.Kind == ""`).
func DefaultStandaloneFileAgentHandlerOptions() StandaloneFileAgentHandlerOptions {
	return StandaloneFileAgentHandlerOptions{
		SchemePolicy:  transport.DefaultGitSchemePolicy(),
		UserInitiated: true,
		Bounds:        lfs.DefaultIOBounds(),
	}
}

type standaloneFileAgentHandler struct {
	opts      StandaloneFileAgentHandlerOptions
	stageSeq  atomic.Uint64
	activeOp  lfsagent.Operation
	remoteRef string
}

func wireOpToTransferOp(op lfsagent.Operation) lfs.TransferOperation {
	if op == lfsagent.OperationUpload {
		return lfs.TransferUpload
	}
	return lfs.TransferDownload
}

func (h *standaloneFileAgentHandler) Init(ctx context.Context, req lfsagent.InitRequest) *lfsagent.WireError {
	h.activeOp = req.Operation
	h.remoteRef = req.Remote
	target := h.opts.Remote
	effOrigin := h.opts.Origin
	if target == "" {
		target = req.Remote
		if effOrigin.Kind == "" {
			effOrigin = urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: lfs.StandaloneFileAdapterName}
		}
	}
	addr, aErr := parseStandaloneRemoteAddress(target)
	if aErr != nil {
		return &lfsagent.WireError{Message: lfs.RedactDiagnostic(aErr.Error())}
	}
	if err := ctx.Err(); err != nil {
		return &lfsagent.WireError{Message: lfs.RedactDiagnostic(err.Error())}
	}
	_, closer, err := openAuthorizedRemoteFileStore(
		ctx,
		target,
		addr,
		wireOpToTransferOp(req.Operation),
		h.opts.StandaloneFactory,
		h.opts.SchemePolicy,
		h.opts.UserInitiated,
		h.opts.URLPolicy,
		effOrigin,
	)
	if err != nil {
		return &lfsagent.WireError{Message: lfs.RedactDiagnostic(err.Error())}
	}
	if closer != nil {
		_ = closer.Close()
	}
	return nil
}

func (h *standaloneFileAgentHandler) Transfer(
	ctx context.Context,
	req lfsagent.ItemRequest,
	emitProgress lfsagent.ProgressReporter,
) (lfsagent.ServerItemResult, error) {
	fail := func(msg string) (lfsagent.ServerItemResult, error) {
		return lfsagent.ServerItemResult{
			Error: &lfsagent.WireError{Message: lfs.RedactDiagnostic(msg)},
		}, nil
	}
	if h.opts.StagingTree == nil {
		return fail("StagingTree is required for standalone-file wire transfers")
	}
	if req.Event != lfsagent.OperationUpload && req.Event != lfsagent.OperationDownload {
		return fail("unsupported standalone-file item event: " + string(req.Event))
	}
	stageHostRoot := stagingHostDirOf(ctx, h.opts.StagingTree)

	oid, err := lfs.ParseOID(req.OID)
	if err != nil {
		return fail(err.Error())
	}
	pair := lfs.PayloadPair{OID: oid, Size: req.Size}
	if err := pair.ValidateForStorage("standalone-file-wire"); err != nil {
		return fail(err.Error())
	}
	if err := lfs.CheckKnownSizeAdmission("standalone-file-wire", pair.Size, h.opts.Bounds); err != nil {
		return fail(err.Error())
	}
	var uploadRelPath string
	if req.Event == lfsagent.OperationUpload {
		var ok bool
		uploadRelPath, ok = resolveConfinedDownloadPath(req.Path, stageHostRoot)
		if !ok {
			return fail("upload path is outside confined StagingTree authority")
		}
	}

	target := h.opts.Remote
	effOrigin := h.opts.Origin
	if target == "" {
		target = h.remoteRef
		if effOrigin.Kind == "" {
			effOrigin = urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: lfs.StandaloneFileAdapterName}
		}
	}
	addr, aErr := parseStandaloneRemoteAddress(target)
	if aErr != nil {
		return fail(aErr.Error())
	}
	if err := ctx.Err(); err != nil {
		return fail(err.Error())
	}
	remoteStore, closer, err := openAuthorizedRemoteFileStore(
		ctx,
		target,
		addr,
		wireOpToTransferOp(req.Event),
		h.opts.StandaloneFactory,
		h.opts.SchemePolicy,
		h.opts.UserInitiated,
		h.opts.URLPolicy,
		effOrigin,
	)
	if err != nil {
		return fail(err.Error())
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}

	if req.Event == lfsagent.OperationUpload {
		relPath := uploadRelPath
		info, stErr := h.opts.StagingTree.Lstat(ctx, relPath)
		if stErr != nil {
			return fail(stErr.Error())
		}
		if info.Kind != filetree.KindRegular {
			return fail("upload path is not a regular file")
		}
		if info.Size != uint64(pair.Size) {
			return fail(fmt.Sprintf("upload file size %d does not match declared size %d", info.Size, pair.Size))
		}
		has := false
		if pres, hasPres := lfs.UnwrapPayloadAs[lfs.PayloadPresence](remoteStore); hasPres && pres != nil {
			var hErr error
			has, hErr = pres.HasPayload(ctx, pair)
			if hErr != nil {
				return fail(hErr.Error())
			}
		}
		if has || pair.Size == 0 {
			if pair.Size > 0 && emitProgress != nil {
				_ = emitProgress(pair.Size, pair.Size)
			}
			return lfsagent.ServerItemResult{}, nil
		}
		putOpts := lfs.PutPayloadOptions{Expected: pair, Bounds: h.opts.Bounds}
		linked := false
		if strings.IndexByte(relPath, '/') < 0 {
			if dstLinker, hasDstLink := lfs.UnwrapPayloadAs[lfs.PayloadFileLinker](remoteStore); hasDstLink && dstLinker != nil {
				srcHostPath, hostOK, hostErr := filetree.ResolveHostRegularFile(ctx, h.opts.StagingTree, relPath)
				if hostErr != nil {
					return fail(hostErr.Error())
				}
				if hostOK && srcHostPath != "" {
					_, okLink, lErr := dstLinker.LinkVerifiedPayload(ctx, srcHostPath, putOpts)
					if lErr != nil {
						return fail(lErr.Error())
					}
					linked = okLink
				}
			}
		}
		if !linked {
			rc, oErr := h.opts.StagingTree.Open(ctx, relPath)
			if oErr != nil {
				return fail(oErr.Error())
			}
			_, pErr := remoteStore.PutPayload(ctx, rc, putOpts)
			cErr := rc.Close()
			if pErr != nil {
				return fail(pErr.Error())
			}
			if cErr != nil {
				return fail(cErr.Error())
			}
		}
		if emitProgress != nil {
			_ = emitProgress(pair.Size, pair.Size)
		}
		return lfsagent.ServerItemResult{}, nil
	}

	seq := h.stageSeq.Add(1)
	relOut := fmt.Sprintf("dl-%s-%d", pair.OID.Hex(), seq)
	if pair.Size == 0 {
		if err := h.opts.StagingTree.PublishFile(ctx, relOut, nil, filetree.WriteOptions{CreateParents: true}); err != nil {
			return fail(err.Error())
		}
	} else {
		linked := false
		_, hasHostRoot := filetree.UnwrapAs[filetree.HostRooter](h.opts.StagingTree)
		allowUnwrappedLinker := !hasHostRoot || stageHostRoot != "" || hasTopLevelTreeCapability[filetree.ExternalFileLinker](h.opts.StagingTree)
		if allowUnwrappedLinker {
			if linker, hasLinker := filetree.UnwrapAs[filetree.ExternalFileLinker](h.opts.StagingTree); hasLinker && linker != nil {
				if borrower, hasBorrow := lfs.UnwrapPayloadAs[lfs.PayloadFileBorrower](remoteStore); hasBorrow && borrower != nil {
					srcPath, relBorrow, ok, bErr := borrower.BorrowPayloadFile(ctx, pair)
					if bErr != nil {
						return fail(bErr.Error())
					}
					if ok && srcPath != "" {
						okLink, lErr := linker.LinkExternalRegularFile(
							ctx,
							srcPath,
							relOut,
							true,
							true,
							func(r io.Reader) error {
								_, vErr := lfs.ConsumeAndVerifyInput(ctx, "standalone-file-wire", r, pair, h.opts.Bounds, io.Discard)
								return vErr
							},
						)
						if relBorrow != nil {
							_ = relBorrow()
						}
						if lErr != nil {
							return fail(lErr.Error())
						}
						linked = okLink
					} else if relBorrow != nil {
						_ = relBorrow()
					}
				}
			}
		}
		if !linked {
			rc, oErr := remoteStore.OpenPayload(ctx, pair, h.opts.Bounds)
			if oErr != nil {
				return fail(oErr.Error())
			}
			pErr := h.opts.StagingTree.PublishStream(ctx, relOut, rc, filetree.WriteOptions{CreateParents: true})
			cErr := rc.Close()
			if pErr != nil {
				return fail(pErr.Error())
			}
			if cErr != nil {
				_ = h.opts.StagingTree.Remove(context.WithoutCancel(ctx), relOut)
				return fail(cErr.Error())
			}
		}
		if emitProgress != nil {
			_ = emitProgress(pair.Size, pair.Size)
		}
	}
	if dlHostPath, hostOK, _ := filetree.ResolveHostRegularFile(ctx, h.opts.StagingTree, relOut); hostOK && dlHostPath != "" {
		return lfsagent.ServerItemResult{DownloadPath: dlHostPath}, nil
	}
	return lfsagent.ServerItemResult{DownloadPath: relOut}, nil
}

// NewStandaloneFileAgentHandler constructs the [lfsagent.ServerHandler] for the
// wire form of `lfs-standalone-file`.
func NewStandaloneFileAgentHandler(opts StandaloneFileAgentHandlerOptions) (lfsagent.ServerHandler, error) {
	if err := lfs.ValidateIOBounds("standalone-file-agent", opts.Bounds); err != nil {
		return nil, err
	}
	if isNilStandaloneFactory(opts.StandaloneFactory) {
		return nil, &lfs.InvalidOptionsError{
			Op:     "standalone-file-agent",
			Option: "StandaloneFactory",
			Reason: "StandaloneFactory is required",
		}
	}
	return &standaloneFileAgentHandler{opts: opts}, nil
}

// ServeStandaloneFileAgent serves the `lfs-standalone-file` line-delimited JSON
// wire protocol over `r` and `w` with `StandaloneFileWire: true`.
func ServeStandaloneFileAgent(
	ctx context.Context,
	r io.Reader,
	w io.Writer,
	opts StandaloneFileAgentHandlerOptions,
	serveOpts lfsagent.ServeOptions,
) error {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in ServeStandaloneFileAgent is misuse")
	}
	handler, err := NewStandaloneFileAgentHandler(opts)
	if err != nil {
		return err
	}
	serveOpts.StandaloneFileWire = true
	if serveOpts.AgentName == "" {
		serveOpts.AgentName = lfs.StandaloneFileAdapterName
	}
	return lfsagent.Serve(ctx, r, w, handler, serveOpts)
}

func resolveConfinedDownloadPath(returnedPath, stagingHostDir string) (string, bool) {
	if returnedPath == "" {
		return "", false
	}
	if stagingHostDir != "" && filepath.IsAbs(returnedPath) {
		rel, err := filepath.Rel(stagingHostDir, returnedPath)
		if err != nil {
			return "", false
		}
		slash := filepath.ToSlash(rel)
		if slash == "." || slash == ".." || strings.HasPrefix(slash, "../") {
			return "", false
		}
		return slash, true
	}
	if filepath.IsAbs(returnedPath) || filepath.VolumeName(returnedPath) != "" {
		return "", false
	}
	slash := filepath.ToSlash(returnedPath)
	if strings.HasPrefix(slash, "/") {
		return "", false
	}
	cleaned := path.Clean(slash)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return slash, true
}
