package lfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
	lfsagent "github.com/greatliontech/git-go/lfs/agent"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// IncompletePushFinding records a locally missing or corrupt upload input
// skipped when `AllowIncompletePush` is true without claiming the payload was
// uploaded or remotely available.
type IncompletePushFinding struct {
	Path  string
	Pair  lfs.PayloadPair
	Cause error
}

// LockVerifyDiscoveryOutcome reports the client lock-verification outcome for
// [UploadBeforePush] without writing discovered support back into
// configuration.
type LockVerifyDiscoveryOutcome struct {
	Mode         lfs.LocksVerifyMode
	Supported    bool
	Ours         []lfs.Lock
	Theirs       []lfs.Lock
	DiscoveryErr error
}

// UploadBeforePushOptions configures [UploadBeforePush] using plain scalar and
// narrow capability fields paired with [DefaultUploadBeforePushOptions].
type UploadBeforePushOptions struct {
	RefName             string
	Endpoint            lfs.Endpoint
	BasicTransfersOnly  bool
	TusTransfers        bool
	SSHTransfer         lfs.SSHTransferMode
	LocksVerify         lfs.LocksVerifyMode
	AllowIncompletePush bool
	Bounds              lfshttp.Bounds
	StandaloneAgent     string
	StandaloneFactory   lfs.StandaloneFactory
	SchemePolicy        transport.SchemePolicy
	UserInitiated       bool
	HTTPClient          *lfshttp.Client
	LockClient          *lfshttp.LockClient
	SSHOpener           transport.SSHCommandOpener
	CustomAgents        []lfs.CustomAgent
	AgentAuthorizer     lfsagent.ProcessAuthorizer
	AgentStarter        lfsagent.ProcessStarter
	AgentStagingTree    filetree.Tree
	URLPolicy           urlpolicy.Policy
	AllowCleartext      bool
	Now                 time.Time
}

// DefaultUploadBeforePushOptions returns [UploadBeforePushOptions] initialized
// with [lfshttp.DefaultBounds] and [transport.DefaultGitSchemePolicy] while
// keeping `UserInitiated` and `URLPolicy` at their safe deny-by-default zero
// values.
func DefaultUploadBeforePushOptions() UploadBeforePushOptions {
	return UploadBeforePushOptions{
		Bounds:       lfshttp.DefaultBounds(),
		SchemePolicy: transport.DefaultGitSchemePolicy(),
	}
}

// UploadBeforePushResult summarizes a completed [UploadBeforePush] pre-push
// composition, setting `ProceedToGitPush: true` ONLY when all required lock and
// payload checks pass.
type UploadBeforePushResult struct {
	Outcomes           []lfshttp.ItemOutcome
	IncompleteFindings []IncompletePushFinding
	LockOutcome        LockVerifyDiscoveryOutcome
	TerminateFindings  []lfsagent.TerminateFinding
	ProceedToGitPush   bool
}

// UploadBeforePush executes the explicit upload-before-push composition over
// narrow `src` ([lfs.PayloadReader]) and `candidates`.
func UploadBeforePush(
	ctx context.Context,
	src lfs.PayloadReader,
	candidates []lfs.PointerCandidate,
	opts UploadBeforePushOptions,
) (UploadBeforePushResult, error) {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in UploadBeforePush is misuse")
	}
	if src == nil {
		return UploadBeforePushResult{}, &lfs.InvalidOptionsError{Op: "upload-before-push", Option: "Source", Reason: "Source PayloadReader is required"}
	}
	if !opts.SSHTransfer.Valid() {
		return UploadBeforePushResult{}, &lfs.InvalidOptionsError{Op: "upload-before-push", Option: "SSHTransfer", Value: opts.SSHTransfer.String(), Reason: "invalid SSHTransferMode"}
	}
	if !opts.LocksVerify.Valid() {
		return UploadBeforePushResult{}, &lfs.InvalidOptionsError{Op: "upload-before-push", Option: "LocksVerify", Value: opts.LocksVerify.String(), Reason: "invalid LocksVerifyMode"}
	}
	if strings.ContainsAny(opts.RefName, "\x00\r\n") {
		return UploadBeforePushResult{}, &lfs.InvalidOptionsError{Op: "upload-before-push", Option: "RefName", Reason: "RefName contains NUL, CR, or LF"}
	}
	if err := lfshttp.ValidateBounds("upload-before-push", opts.Bounds); err != nil {
		return UploadBeforePushResult{}, err
	}
	rawPairs := make([]lfs.PayloadPair, len(candidates))
	for i, c := range candidates {
		rawPairs[i] = c.Pair
	}
	if _, err := lfs.ValidateBatchPairs("upload-before-push", rawPairs); err != nil {
		return UploadBeforePushResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return UploadBeforePushResult{}, err
	}

	var res UploadBeforePushResult
	res.LockOutcome.Mode = opts.LocksVerify
	allowIncomplete := opts.AllowIncompletePush

	var uniquePairs []lfs.PayloadPair
	pathByPair := make(map[lfs.PayloadPair]string, len(candidates))
	seenPairs := make(map[lfs.PayloadPair]bool, len(candidates))
	for _, c := range candidates {
		if c.Pair.Size == 0 {
			continue
		}
		if !seenPairs[c.Pair] {
			seenPairs[c.Pair] = true
			uniquePairs = append(uniquePairs, c.Pair)
			pathByPair[c.Pair] = c.Path
		}
	}
	if len(uniquePairs) > opts.Bounds.MaxObjects {
		return res, &lfs.LimitExceededError{
			Op:          "upload-before-push",
			LimitName:   "MaxObjects",
			Limit:       int64(opts.Bounds.MaxObjects),
			Observed:    int64(len(uniquePairs)),
			HasObserved: true,
			Reason:      "upload object count exceeds MaxObjects",
		}
	}
	for _, pair := range uniquePairs {
		if err := lfs.CheckKnownSizeAdmission("upload-before-push", pair.Size, opts.Bounds.PayloadBounds); err != nil {
			return res, err
		}
	}

	// Phase 1: Standalone mode (no batch negotiation).
	if opts.StandaloneAgent != "" {
		if err := verifyHTTPClientLocks(ctx, candidates, opts, &res.LockOutcome); err != nil {
			return res, err
		}
		if len(uniquePairs) == 0 {
			res.ProceedToGitPush = true
			return res, nil
		}
		var readyPairs []lfs.PayloadPair
		for _, pair := range uniquePairs {
			if err := verifyLocalPayloadPresentAndIntact(ctx, src, pair, opts.Bounds.PayloadBounds); err != nil {
				if allowIncomplete && (errors.Is(err, lfs.ErrPayloadMissing) || errors.Is(err, lfs.ErrPayloadCorrupt)) {
					res.IncompleteFindings = append(res.IncompleteFindings, IncompletePushFinding{
						Path:  pathByPair[pair],
						Pair:  pair,
						Cause: err,
					})
					continue
				}
				return res, err
			}
			readyPairs = append(readyPairs, pair)
		}
		if len(readyPairs) == 0 {
			res.ProceedToGitPush = true
			return res, nil
		}
		if opts.StandaloneAgent == lfs.StandaloneFileAdapterName {
			if opts.Bounds.Concurrency == 0 {
				return res, &lfs.LimitExceededError{
					Op:        "upload-before-push",
					LimitName: "Concurrency",
					Limit:     0,
					Reason:    "zero Concurrency admits no non-empty payload transfer",
				}
			}
			remoteTarget := opts.Endpoint.Endpoint
			if remoteTarget == "" {
				remoteTarget = opts.Endpoint.LocalPath
			}
			if isNilStandaloneFactory(opts.StandaloneFactory) {
				return res, &lfs.EndpointUnavailableError{
					Op:       "upload-before-push",
					Endpoint: lfs.RedactEndpoint(remoteTarget),
					Reason:   "standalone-file adapter requires a configured StandaloneFactory",
				}
			}
			sfOpts := StandaloneFileOptions{
				Remote:            remoteTarget,
				StandaloneFactory: opts.StandaloneFactory,
				SchemePolicy:      opts.SchemePolicy,
				UserInitiated:     opts.UserInitiated && opts.Endpoint.Origin.Kind == "",
				URLPolicy:         opts.URLPolicy,
				Origin:            opts.Endpoint.Origin,
				Bounds:            opts.Bounds.PayloadBounds,
			}
			outcomes, sfErr := UploadStandaloneFile(ctx, src, readyPairs, sfOpts)
			res.Outcomes = outcomes
			if sfErr != nil {
				return res, sfErr
			}
			res.ProceedToGitPush = true
			return res, nil
		}
		if err := checkEndpointURLAndSchemeAdmission(
			ctx,
			"upload-before-push",
			opts.Endpoint,
			opts.Endpoint.Origin,
			opts.URLPolicy,
			opts.SchemePolicy,
			opts.UserInitiated,
			opts.URLPolicy != nil,
		); err != nil {
			return res, err
		}
		agCfg, found := findCustomAgent(opts.CustomAgents, opts.StandaloneAgent, lfs.TransferUpload)
		if !found {
			return res, &lfs.EndpointUnavailableError{
				Op:       "upload-before-push",
				Endpoint: lfs.RedactEndpoint(opts.Endpoint.Endpoint),
				Reason:   fmt.Sprintf("standalone transfer agent %q is not configured or not eligible for upload", lfs.RedactDiagnostic(opts.StandaloneAgent)),
			}
		}
		outcomes, termFindings, agErr := runExternalAgentUpload(ctx, src, agCfg, readyPairs, nil, nil, nil, opts)
		res.Outcomes = outcomes
		res.TerminateFindings = termFindings
		if agErr != nil {
			return res, agErr
		}
		res.ProceedToGitPush = true
		return res, nil
	}

	// Phase 2: Pure SSH (`always` or `negotiate` BEFORE hybrid/HTTP lock or batch contact unless `BasicTransfersOnly`).
	sshMode := opts.SSHTransfer
	if opts.BasicTransfersOnly {
		sshMode = lfs.SSHTransferNever
	}
	if opts.Endpoint.HasSSH() && opts.SSHOpener != nil && sshMode != lfs.SSHTransferNever {
		if len(uniquePairs) == 0 && opts.LocksVerify == lfs.LocksVerifyOff {
			res.ProceedToGitPush = true
			return res, nil
		}
		sshOutcomes, sshIncomplete, sshLockOut, negotiated, sshErr := tryPureSSHUploadWithMissingSupport(ctx, src, candidates, uniquePairs, pathByPair, opts)
		if sshErr == nil {
			res.LockOutcome = sshLockOut
			res.Outcomes = sshOutcomes
			res.IncompleteFindings = append(res.IncompleteFindings, sshIncomplete...)
			res.ProceedToGitPush = true
			return res, nil
		}
		if sshMode == lfs.SSHTransferAlways || negotiated || isFatalNonNegotiableSSHError(sshErr) {
			res.LockOutcome = sshLockOut
			res.Outcomes = sshOutcomes
			res.IncompleteFindings = append(res.IncompleteFindings, sshIncomplete...)
			return res, sshErr
		}
	} else if sshMode == lfs.SSHTransferAlways {
		return res, &lfs.EndpointUnavailableError{
			Op:       "upload-before-push",
			Endpoint: lfs.RedactEndpoint(opts.Endpoint.Endpoint),
			Reason:   "SSHTransferAlways requires an SSH endpoint and SSHCommandOpener",
		}
	}

	// Phase 3: HTTP lock verification + Batch negotiation.
	if err := verifyHTTPClientLocks(ctx, candidates, opts, &res.LockOutcome); err != nil {
		return res, err
	}
	if len(uniquePairs) == 0 {
		res.ProceedToGitPush = true
		return res, nil
	}

	if opts.HTTPClient == nil {
		return res, &lfs.EndpointUnavailableError{
			Op:       "upload-before-push",
			Endpoint: lfs.RedactEndpoint(opts.Endpoint.Endpoint),
			Reason:   "HTTP LFS client is required for batch upload",
		}
	}
	effClient, cErr := prepareHTTPClient(
		ctx,
		"upload-before-push",
		opts.HTTPClient,
		opts.Endpoint,
		opts.Bounds,
		opts.URLPolicy,
		opts.SchemePolicy,
		opts.UserInitiated,
		opts.AllowCleartext,
		opts.Now,
	)
	if cErr != nil {
		return res, cErr
	}

	offers := lfs.OfferedAdapters(lfs.TransferUpload, opts.BasicTransfersOnly, opts.TusTransfers, opts.CustomAgents)
	selectedAdapter, batchObjs, bErr := effClient.Batch(ctx, lfs.TransferUpload, uniquePairs, opts.RefName, offers)
	if bErr != nil {
		return res, bErr
	}

	var needUploadPairs []lfs.PayloadPair
	var needUploadObjs []lfshttp.BatchResponseObject
	needUploadActions := make(map[lfs.PayloadPair]lfshttp.BatchResponseObject)
	var firstBatchObjErr error
	for _, ans := range batchObjs {
		pair := ans.Pair
		if ans.Error != nil {
			objErr := lfshttp.ObjectErrorToErr(lfs.TransferUpload, effClient.Engine().Endpoint(), pair, ans.Error)
			res.Outcomes = append(res.Outcomes, lfshttp.ItemOutcome{
				Pair:    pair,
				Adapter: selectedAdapter,
				Err:     objErr,
			})
			if firstBatchObjErr == nil {
				firstBatchObjErr = objErr
			}
			continue
		}
		_, hasUpload := ans.Actions["upload"]
		if !hasUpload {
			// Actionless already-available response accepted regardless of AllowIncompletePush!
			res.Outcomes = append(res.Outcomes, lfshttp.ItemOutcome{
				Pair:            pair,
				Adapter:         selectedAdapter,
				SkippedExisting: true,
				Uploaded:        true,
			})
			continue
		}
		if lErr := verifyLocalPayloadPresentAndIntact(ctx, src, pair, opts.Bounds.PayloadBounds); lErr != nil {
			if allowIncomplete && (errors.Is(lErr, lfs.ErrPayloadMissing) || errors.Is(lErr, lfs.ErrPayloadCorrupt)) {
				res.IncompleteFindings = append(res.IncompleteFindings, IncompletePushFinding{
					Path:  pathByPair[pair],
					Pair:  pair,
					Cause: lErr,
				})
				continue
			}
			return res, lErr
		}
		needUploadPairs = append(needUploadPairs, pair)
		needUploadObjs = append(needUploadObjs, ans)
		needUploadActions[pair] = ans
	}

	if len(needUploadPairs) == 0 {
		if firstBatchObjErr != nil {
			return res, firstBatchObjErr
		}
		res.ProceedToGitPush = true
		return res, nil
	}

	adapter := selectedAdapter
	if adapter == "" {
		adapter = "basic"
	}
	if adapter == "basic" || adapter == "tus" {
		upRes, uErr := effClient.ExecuteUploadBatch(ctx, src, adapter, needUploadObjs, needUploadPairs, opts.RefName, offers)
		res.Outcomes = append(res.Outcomes, upRes.Outcomes...)
		if uErr != nil {
			return res, uErr
		}
		if firstBatchObjErr != nil {
			return res, firstBatchObjErr
		}
		res.ProceedToGitPush = true
		return res, nil
	}

	agCfg, found := findCustomAgent(opts.CustomAgents, adapter, lfs.TransferUpload)
	if !found {
		return res, &lfs.EndpointUnavailableError{
			Op:       "upload-before-push",
			Endpoint: lfs.RedactEndpoint(effClient.Engine().Endpoint()),
			Reason:   fmt.Sprintf("peer selected unsupported or unoffered adapter %q", lfs.RedactDiagnostic(adapter)),
		}
	}
	agOutcomes, termFindings, agErr := runExternalAgentUpload(ctx, src, agCfg, needUploadPairs, needUploadActions, offers, effClient, opts)
	res.Outcomes = append(res.Outcomes, agOutcomes...)
	res.TerminateFindings = termFindings
	if agErr != nil {
		return res, agErr
	}
	if firstBatchObjErr != nil {
		return res, firstBatchObjErr
	}
	res.ProceedToGitPush = true
	return res, nil
}

func checkCandidateTheirsLocks(candidates []lfs.PointerCandidate, theirs []lfs.Lock) error {
	if len(candidates) == 0 || len(theirs) == 0 {
		return nil
	}
	candPaths := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		if c.Path != "" {
			candPaths[c.Path] = true
		}
	}
	for _, lk := range theirs {
		if candPaths[lk.Path] {
			return &lfs.LockHeldError{
				Op:          "upload-before-push",
				Path:        lk.Path,
				LockID:      lk.ID,
				Existing:    lk,
				HasExisting: true,
				Reason:      "remote path is locked by another principal",
			}
		}
	}
	return nil
}

func isFatalLockDiscoveryError(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, urlpolicy.ErrURLRefused) ||
		errors.Is(err, credential.ErrCleartextRefused) ||
		isProgramRefusal(err) ||
		errors.Is(err, lfs.ErrInvalidOptions) ||
		errors.Is(err, lfs.ErrLimitExceeded) ||
		errors.Is(err, lfs.ErrLockHeld)
}

func verifyHTTPClientLocks(
	ctx context.Context,
	candidates []lfs.PointerCandidate,
	opts UploadBeforePushOptions,
	lockOut *LockVerifyDiscoveryOutcome,
) error {
	lockOut.Mode = opts.LocksVerify
	if opts.LocksVerify == lfs.LocksVerifyOff {
		return nil
	}
	if opts.LockClient == nil {
		lockOut.Supported = false
		if opts.LocksVerify == lfs.LocksVerifyRequired {
			return &lfs.EndpointUnavailableError{
				Op:       "upload-before-push",
				Endpoint: lfs.RedactEndpoint(opts.Endpoint.Endpoint),
				Reason:   "LocksVerifyRequired requires a LockClient or pure-SSH locking session",
			}
		}
		return nil
	}
	effLockCli, pErr := prepareLockClient(
		ctx,
		"upload-before-push",
		opts.LockClient,
		opts.Endpoint,
		opts.Bounds,
		opts.URLPolicy,
		opts.SchemePolicy,
		opts.UserInitiated,
		opts.AllowCleartext,
		opts.Now,
	)
	if pErr != nil {
		if opts.LocksVerify == lfs.LocksVerifyRequired || isFatalLockDiscoveryError(pErr) {
			return pErr
		}
		lockOut.Supported = false
		lockOut.DiscoveryErr = pErr
		return nil
	}
	ours, theirs, vErr := effLockCli.VerifyAll(ctx, lfshttp.LockVerifyOptions{RefName: opts.RefName})
	if vErr != nil {
		if opts.LocksVerify == lfs.LocksVerifyRequired || isFatalLockDiscoveryError(vErr) {
			return vErr
		}
		lockOut.Supported = false
		lockOut.DiscoveryErr = vErr
		return nil
	}
	lockOut.Supported = true
	lockOut.Ours = ours
	lockOut.Theirs = theirs
	return checkCandidateTheirsLocks(candidates, theirs)
}

func allowSchemeNonNil(p transport.SchemePolicy, req transport.SchemeCheckRequest) bool {
	if p == nil {
		return false
	}
	if fn, ok := p.(transport.SchemePolicyFunc); ok && fn == nil {
		return false
	}
	return p.AllowScheme(req)
}

func mergeSchemePolicies(a, b transport.SchemePolicy) transport.SchemePolicy {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return transport.SchemePolicyFunc(func(req transport.SchemeCheckRequest) bool {
		return allowSchemeNonNil(a, req) && allowSchemeNonNil(b, req)
	})
}

func extractEndpointScheme(ep lfs.Endpoint) string {
	if ep.IsFileEndpoint {
		return "file"
	}
	if idx := strings.Index(ep.Endpoint, "://"); idx > 0 {
		return strings.ToLower(ep.Endpoint[:idx])
	}
	return ""
}

func checkEndpointURLAndSchemeAdmission(
	ctx context.Context,
	opName string,
	ep lfs.Endpoint,
	origin urlpolicy.Origin,
	uPol urlpolicy.Policy,
	schemePol transport.SchemePolicy,
	userInitiated bool,
	explicitURLPolicy bool,
) error {
	target := ep.Endpoint
	if target == "" {
		target = ep.LocalPath
	}
	if origin.Kind != "" || explicitURLPolicy {
		if err := urlpolicy.Check(ctx, uPol, urlpolicy.URLCheckRequest{
			Target: target,
			Origin: origin,
		}); err != nil {
			return err
		}
	}
	scheme := extractEndpointScheme(ep)
	if scheme != "" && schemePol != nil {
		if !allowSchemeNonNil(schemePol, transport.SchemeCheckRequest{
			Scheme:        scheme,
			UserInitiated: userInitiated && origin.Kind == "",
		}) {
			return &lfs.EndpointUnavailableError{
				Op:       opName,
				Endpoint: lfs.RedactEndpoint(target),
				Scheme:   scheme,
				Reason:   fmt.Sprintf("scheme %q is disabled by SchemePolicy", scheme),
			}
		}
	}
	return nil
}

func checkHTTPEndpointAdmission(
	ctx context.Context,
	opName string,
	targetURL string,
	origin urlpolicy.Origin,
	uPol urlpolicy.Policy,
	schemePol transport.SchemePolicy,
	userInitiated bool,
	explicitURLPolicy bool,
) error {
	if targetURL == "" {
		return nil
	}
	if origin.Kind != "" || explicitURLPolicy {
		if err := urlpolicy.Check(ctx, uPol, urlpolicy.URLCheckRequest{
			Target: targetURL,
			Origin: origin,
		}); err != nil {
			return err
		}
	}
	dest, _, _, _, cleanURL, pErr := credential.ParseURL(targetURL)
	if pErr == nil && (dest.Scheme() == "http" || dest.Scheme() == "https") && schemePol != nil {
		if !allowSchemeNonNil(schemePol, transport.SchemeCheckRequest{
			Scheme:        dest.Scheme(),
			UserInitiated: userInitiated && origin.Kind == "",
		}) {
			return &lfs.EndpointUnavailableError{
				Op:       opName,
				Endpoint: lfs.RedactEndpoint(cleanURL),
				Scheme:   dest.Scheme(),
				Reason:   fmt.Sprintf("HTTP scheme %q is disabled by SchemePolicy", dest.Scheme()),
			}
		}
	}
	return nil
}

func buildDerivedExchangeOptions(
	ctx context.Context,
	opName string,
	baseEng *lfshttp.ExchangeEngine,
	ep lfs.Endpoint,
	bounds lfshttp.Bounds,
	uPol urlpolicy.Policy,
	schemePol transport.SchemePolicy,
	userInitiated bool,
	allowCleartext bool,
	now time.Time,
) (lfshttp.ExchangeOptions, bool, bool, error) {
	if baseEng == nil {
		return lfshttp.ExchangeOptions{}, false, false, &lfs.InvalidOptionsError{Op: opName, Option: "ExchangeEngine", Reason: "nil ExchangeEngine"}
	}
	ex := baseEng.Options()
	ex.Bounds = bounds
	if ep.Origin.Kind != "" {
		ex.Origin = ep.Origin
	}
	explicitPol := uPol != nil
	if uPol != nil {
		ex.URLPolicy = uPol
	}
	ex.SchemePolicy = mergeSchemePolicies(ex.SchemePolicy, schemePol)
	rawUserInit := userInitiated || ex.UserInitiated
	ex.UserInitiated = rawUserInit && ex.Origin.Kind == ""
	ex.AllowCleartext = allowCleartext || ex.AllowCleartext
	if !now.IsZero() {
		ex.Clock = object.FixedClock(now.UTC())
	}
	if ep.Endpoint != "" {
		if err := checkEndpointURLAndSchemeAdmission(ctx, opName, ep, ex.Origin, ex.URLPolicy, ex.SchemePolicy, rawUserInit, explicitPol); err != nil {
			return lfshttp.ExchangeOptions{}, false, false, err
		}
		ex.Endpoint = ep.Endpoint
	} else {
		if err := checkHTTPEndpointAdmission(ctx, opName, ex.Endpoint, ex.Origin, ex.URLPolicy, ex.SchemePolicy, rawUserInit, explicitPol); err != nil {
			return lfshttp.ExchangeOptions{}, false, false, err
		}
	}
	return ex, rawUserInit, explicitPol, nil
}

func prepareHTTPClient(
	ctx context.Context,
	opName string,
	baseCli *lfshttp.Client,
	ep lfs.Endpoint,
	bounds lfshttp.Bounds,
	uPol urlpolicy.Policy,
	schemePol transport.SchemePolicy,
	userInitiated bool,
	allowCleartext bool,
	now time.Time,
) (*lfshttp.Client, error) {
	if baseCli == nil || baseCli.Engine() == nil {
		return nil, &lfs.InvalidOptionsError{Op: opName, Option: "HTTPClient", Reason: "nil HTTPClient"}
	}
	ex, rawUserInit, explicitPol, err := buildDerivedExchangeOptions(
		ctx, opName, baseCli.Engine(), ep, bounds, uPol, schemePol, userInitiated, allowCleartext, now,
	)
	if err != nil {
		return nil, err
	}
	derived, err := baseCli.WithExchangeOptions(ex)
	if err != nil {
		return nil, err
	}
	if err := checkHTTPEndpointAdmission(ctx, opName, derived.Engine().Endpoint(), ex.Origin, ex.URLPolicy, ex.SchemePolicy, rawUserInit, explicitPol); err != nil {
		return nil, err
	}
	return derived, nil
}

func prepareLockClient(
	ctx context.Context,
	opName string,
	baseLockCli *lfshttp.LockClient,
	ep lfs.Endpoint,
	bounds lfshttp.Bounds,
	uPol urlpolicy.Policy,
	schemePol transport.SchemePolicy,
	userInitiated bool,
	allowCleartext bool,
	now time.Time,
) (*lfshttp.LockClient, error) {
	if baseLockCli == nil || baseLockCli.Engine() == nil {
		return nil, &lfs.InvalidOptionsError{Op: opName, Option: "LockClient", Reason: "nil LockClient"}
	}
	ex, rawUserInit, explicitPol, err := buildDerivedExchangeOptions(
		ctx, opName, baseLockCli.Engine(), ep, bounds, uPol, schemePol, userInitiated, allowCleartext, now,
	)
	if err != nil {
		return nil, err
	}
	derivedEng, err := baseLockCli.Engine().WithOptions(ex)
	if err != nil {
		return nil, err
	}
	if err := checkHTTPEndpointAdmission(ctx, opName, derivedEng.Endpoint(), ex.Origin, ex.URLPolicy, ex.SchemePolicy, rawUserInit, explicitPol); err != nil {
		return nil, err
	}
	return lfshttp.NewLockClientWithEngine(derivedEng)
}

func isProgramRefusal(err error) bool {
	return errors.Is(err, transport.ErrProgramRefused) || lfs.IsProgramRefusal(err)
}

func isFatalNonNegotiableSSHError(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, urlpolicy.ErrURLRefused) ||
		isProgramRefusal(err) ||
		errors.Is(err, lfs.ErrInvalidOptions) ||
		errors.Is(err, lfs.ErrLimitExceeded) ||
		errors.Is(err, lfs.ErrLockHeld) ||
		errors.Is(err, lfs.ErrPayloadMissing) ||
		errors.Is(err, lfs.ErrPayloadCorrupt) ||
		errors.Is(err, lfs.ErrOutcomeUnknown) ||
		errors.Is(err, filetree.ErrStorageFailure)
}

func verifyLocalPayloadPresentAndIntact(ctx context.Context, store lfs.PayloadReader, pair lfs.PayloadPair, bounds lfs.IOBounds) error {
	if err := lfs.CheckKnownSizeAdmission("upload-before-push", pair.Size, bounds); err != nil {
		return err
	}
	rc, err := store.OpenPayload(ctx, pair, bounds)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(io.Discard, rc)
	closeErr := rc.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func applyHTTPBoundsToSSHSession(sessOpts *lfsssh.SessionOptions, hb lfshttp.Bounds) {
	sessOpts.Bounds.MaxObjects = hb.MaxObjects
	sessOpts.Bounds.MaxPages = hb.MaxPages
	sessOpts.Bounds.MaxRetries = hb.MaxRetries
	sessOpts.Bounds.MaxRetryDelay = hb.MaxRetryDelay
	sessOpts.Bounds.Concurrency = hb.Concurrency
	sessOpts.Bounds.PayloadBounds = hb.PayloadBounds
	sessOpts.Bounds.CarrierBounds.IdleTimeout = hb.PayloadBounds.IdleTimeout
}

func tryPureSSHUploadWithMissingSupport(
	ctx context.Context,
	src lfs.PayloadReader,
	candidates []lfs.PointerCandidate,
	pairs []lfs.PayloadPair,
	pathByPair map[lfs.PayloadPair]string,
	opts UploadBeforePushOptions,
) (outcomes []lfshttp.ItemOutcome, incomplete []IncompletePushFinding, lockOut LockVerifyDiscoveryOutcome, negotiated bool, err error) {
	lockOut.Mode = opts.LocksVerify
	sshAddr, parseErr := transport.ParseAddress(opts.Endpoint.SSHAddress)
	if parseErr != nil {
		return nil, nil, lockOut, false, &lfs.InvalidOptionsError{
			Op:     "upload-before-push",
			Option: "Endpoint.SSHAddress",
			Value:  lfs.RedactEndpoint(opts.Endpoint.SSHAddress),
			Reason: lfs.RedactDiagnostic(parseErr.Error()),
			Cause:  parseErr,
		}
	}
	sessOpts := lfsssh.DefaultSessionOptions()
	sessOpts.Address = sshAddr
	sessOpts.Origin = opts.Endpoint.Origin
	sessOpts.UserInitiated = opts.UserInitiated && opts.Endpoint.Origin.Kind == ""
	sessOpts.Operation = lfs.TransferUpload
	sessOpts.Opener = opts.SSHOpener
	sessOpts.URLPolicy = opts.URLPolicy
	sessOpts.SchemePolicy = opts.SchemePolicy
	if !opts.Now.IsZero() {
		sessOpts.Clock = object.FixedClock(opts.Now.UTC())
	}
	applyHTTPBoundsToSSHSession(&sessOpts, opts.Bounds)

	sess, oErr := lfsssh.OpenSession(ctx, sessOpts)
	if oErr != nil {
		return nil, nil, lockOut, false, oErr
	}
	defer func() { _ = sess.Close() }()

	if opts.LocksVerify != lfs.LocksVerifyOff {
		if !sess.SupportsLocking() {
			discErr := &lfs.EndpointUnavailableError{
				Op:       "ssh-verify-locks",
				Endpoint: lfs.RedactEndpoint(opts.Endpoint.SSHAddress),
				Scheme:   "ssh",
				Adapter:  "ssh",
				Reason:   "server did not advertise locking capability",
			}
			lockOut.Supported = false
			lockOut.DiscoveryErr = discErr
			if opts.LocksVerify == lfs.LocksVerifyRequired {
				return nil, nil, lockOut, true, discErr
			}
		} else {
			ours, theirs, lErr := sess.VerifyAllLocks(ctx, lfsssh.ListLocksOptions{RefName: opts.RefName})
			if lErr != nil {
				if opts.LocksVerify == lfs.LocksVerifyRequired || isFatalLockDiscoveryError(lErr) {
					return nil, nil, lockOut, true, lErr
				}
				lockOut.Supported = false
				lockOut.DiscoveryErr = lErr
			} else {
				lockOut.Supported = true
				lockOut.Ours = ours
				lockOut.Theirs = theirs
				if hErr := checkCandidateTheirsLocks(candidates, theirs); hErr != nil {
					return nil, nil, lockOut, true, hErr
				}
			}
		}
	}

	if len(pairs) == 0 {
		qErr := sess.CloseGracefully(ctx)
		return nil, nil, lockOut, true, qErr
	}

	rows, bErr := sess.Batch(ctx, pairs, opts.RefName)
	if bErr != nil {
		return nil, nil, lockOut, lockOut.Supported, bErr
	}
	negotiated = true

	var out []lfshttp.ItemOutcome
	var firstErr error
	for _, row := range rows {
		if row.Err != nil {
			out = append(out, lfshttp.ItemOutcome{
				Pair:    row.Pair,
				Adapter: "ssh",
				Err:     row.Err,
			})
			if firstErr == nil {
				firstErr = row.Err
			}
			continue
		}
		if row.AlreadyPresent || !row.HasUpload {
			out = append(out, lfshttp.ItemOutcome{
				Pair:            row.Pair,
				Adapter:         "ssh",
				SkippedExisting: true,
				Uploaded:        true,
			})
			continue
		}
		if lErr := verifyLocalPayloadPresentAndIntact(ctx, src, row.Pair, opts.Bounds.PayloadBounds); lErr != nil {
			if opts.AllowIncompletePush && (errors.Is(lErr, lfs.ErrPayloadMissing) || errors.Is(lErr, lfs.ErrPayloadCorrupt)) {
				incomplete = append(incomplete, IncompletePushFinding{
					Path:  pathByPair[row.Pair],
					Pair:  row.Pair,
					Cause: lErr,
				})
				continue
			}
			return out, incomplete, lockOut, negotiated, lErr
		}
		rowOut, _, uErr := sess.ExecuteUploadRow(ctx, src, row, opts.RefName)
		if uErr != nil {
			out = append(out, lfshttp.ItemOutcome{
				Pair:            row.Pair,
				Adapter:         "ssh",
				SkippedExisting: rowOut.SkippedExisting,
				Uploaded:        rowOut.Uploaded,
				Verified:        rowOut.Verified,
				Err:             uErr,
			})
			if firstErr == nil {
				firstErr = uErr
			}
			if errors.Is(uErr, lfs.ErrOutcomeUnknown) {
				return out, incomplete, lockOut, negotiated, firstErr
			}
			continue
		}
		out = append(out, lfshttp.ItemOutcome{
			Pair:            row.Pair,
			Adapter:         "ssh",
			SkippedExisting: rowOut.SkippedExisting,
			Uploaded:        rowOut.Uploaded || rowOut.SkippedExisting,
			Verified:        rowOut.Verified,
		})
	}
	qErr := sess.CloseGracefully(ctx)
	if firstErr != nil {
		return out, incomplete, lockOut, negotiated, firstErr
	}
	if qErr != nil {
		return out, incomplete, lockOut, negotiated, qErr
	}
	return out, incomplete, lockOut, negotiated, nil
}

func findCustomAgent(agents []lfs.CustomAgent, name string, op lfs.TransferOperation) (lfs.CustomAgent, bool) {
	for _, ag := range agents {
		if ag.Name == name && ag.Direction.Supports(op) {
			return ag, true
		}
	}
	return lfs.CustomAgent{}, false
}

func buildAgentWireAction(act lfshttp.WireAction) *lfsagent.Action {
	out := &lfsagent.Action{
		Href:      act.Href,
		Header:    act.Header(),
		ExpiresIn: act.ExpiresIn.ValueOrZero(),
	}
	if act.RawExpiresAt != "" {
		out.ExpiresAt = act.ExpiresAt
	}
	return out
}

func isAgentActionExpired(act lfshttp.WireAction, explicitNow time.Time, httpClient *lfshttp.Client) bool {
	if !act.HasExpiry {
		return false
	}
	if !explicitNow.IsZero() {
		return act.ExpiredAt(explicitNow.UTC())
	}
	if httpClient != nil && httpClient.Engine() != nil && httpClient.Engine().HasExplicitClock() {
		return act.ExpiredAt(httpClient.Engine().Now())
	}
	if sec, ok := act.ExpiresIn.Get(); ok {
		return sec <= 0
	}
	return act.ExpiredAt(time.Unix(0, 0).UTC())
}

func effectiveNowForStore(explicitNow time.Time, httpClient *lfshttp.Client) time.Time {
	if !explicitNow.IsZero() {
		return explicitNow.UTC()
	}
	if httpClient != nil && httpClient.Engine() != nil && httpClient.Engine().HasExplicitClock() {
		return httpClient.Engine().Now()
	}
	return time.Time{}
}

func resolveAgentPolicySettings(
	ep lfs.Endpoint,
	uPol urlpolicy.Policy,
	allowCleartext bool,
	httpClient *lfshttp.Client,
) (effEP lfs.Endpoint, effPol urlpolicy.Policy, effCleartext bool) {
	effEP = ep
	effPol = uPol
	effCleartext = allowCleartext
	if httpClient != nil && httpClient.Engine() != nil {
		ex := httpClient.Engine().Options()
		if effEP.Endpoint == "" {
			effEP.Endpoint = ex.Endpoint
		}
		if effEP.Origin.Kind == "" {
			effEP.Origin = ex.Origin
		}
		if effPol == nil {
			effPol = ex.URLPolicy
		}
		effCleartext = effCleartext || ex.AllowCleartext
	}
	return effEP, effPol, effCleartext
}

func runExternalAgentUpload(
	ctx context.Context,
	src lfs.PayloadReader,
	agCfg lfs.CustomAgent,
	pairs []lfs.PayloadPair,
	batchAnswers map[lfs.PayloadPair]lfshttp.BatchResponseObject,
	offered []string,
	effClient *lfshttp.Client,
	opts UploadBeforePushOptions,
) ([]lfshttp.ItemOutcome, []lfsagent.TerminateFinding, error) {
	var releases []func() error
	defer func() {
		for _, r := range releases {
			if r != nil {
				_ = r()
			}
		}
	}()

	effEP, effPol, effCleartext := resolveAgentPolicySettings(opts.Endpoint, opts.URLPolicy, opts.AllowCleartext, effClient)
	outcomes := make([]lfshttp.ItemOutcome, len(pairs))
	for i, p := range pairs {
		outcomes[i] = lfshttp.ItemOutcome{Pair: p, Adapter: agCfg.Name}
	}

	var items []lfsagent.ItemRequest
	var itemOutIdx []int
	for i, pair := range pairs {
		var wireAct *lfsagent.Action
		if batchAnswers != nil {
			ans := batchAnswers[pair]
			upAct, hasUp := ans.Actions["upload"]
			if hasUp && isAgentActionExpired(upAct, opts.Now, effClient) {
				if effClient == nil || opts.Bounds.MaxRetries <= 0 {
					return nil, nil, &lfs.EndpointUnavailableError{
						Op:       "agent-upload",
						Endpoint: lfs.RedactEndpoint(upAct.Href),
						Reason:   "agent action expired before starting transfer",
					}
				}
				refreshed := false
				for retry := 0; retry < opts.Bounds.MaxRetries; retry++ {
					_, newObjs, bErr := effClient.Batch(ctx, lfs.TransferUpload, []lfs.PayloadPair{pair}, opts.RefName, offered)
					if bErr != nil {
						return nil, nil, bErr
					}
					if len(newObjs) == 0 {
						hasUp = false
						refreshed = true
						break
					}
					newAns := newObjs[0]
					if newAns.Error != nil {
						return nil, nil, lfshttp.ObjectErrorToErr(lfs.TransferUpload, effClient.Engine().Endpoint(), pair, newAns.Error)
					}
					batchAnswers[pair] = newAns
					upAct, hasUp = newAns.Actions["upload"]
					if !hasUp || !isAgentActionExpired(upAct, opts.Now, effClient) {
						refreshed = true
						break
					}
				}
				if !refreshed {
					return nil, nil, &lfs.EndpointUnavailableError{
						Op:       "agent-upload",
						Endpoint: lfs.RedactEndpoint(upAct.Href),
						Reason:   "agent action remained expired after MaxRetries",
					}
				}
			}
			if !hasUp {
				outcomes[i].SkippedExisting = true
				outcomes[i].Uploaded = true
				continue
			}
			if vErr := validateActionDestinationForAgent(ctx, upAct, effEP, effPol, effCleartext); vErr != nil {
				return nil, nil, vErr
			}
			wireAct = buildAgentWireAction(upAct)
		}

		hostPath, relFn, sErr := stageOrBorrowUploadFile(ctx, src, opts.AgentStagingTree, pair, i, opts.Bounds.PayloadBounds)
		if sErr != nil {
			return nil, nil, sErr
		}
		releases = append(releases, relFn)

		items = append(items, lfsagent.ItemRequest{
			Event:  lfsagent.OperationUpload,
			OID:    pair.OID.Hex(),
			Size:   pair.Size,
			Path:   hostPath,
			Action: wireAct,
		})
		itemOutIdx = append(itemOutIdx, i)
	}

	if len(items) == 0 {
		return outcomes, nil, nil
	}

	bOpts := lfsagent.DefaultBatchOptions()
	bOpts.AgentName = agCfg.Name
	bOpts.Program = agCfg.Program
	bOpts.Args = slices.Clone(agCfg.Args)
	bOpts.Operation = lfsagent.OperationUpload
	bOpts.Remote = opts.Endpoint.Remote
	if bOpts.Remote == "" {
		bOpts.Remote = effEP.Endpoint
	}
	bOpts.Concurrent = agCfg.Concurrent
	bOpts.Concurrency = opts.Bounds.Concurrency
	bOpts.Items = items
	bOpts.Authorizer = opts.AgentAuthorizer
	bOpts.Starter = opts.AgentStarter

	batchRes, runErr := lfsagent.RunBatch(ctx, bOpts)
	var firstErr error
	if runErr != nil {
		firstErr = translateAgentError("agent-upload", runErr)
	}
	for j, ioOut := range batchRes.Outcomes {
		outIdx := itemOutIdx[j]
		pair := pairs[outIdx]
		if ioOut.Err != nil {
			outcomes[outIdx].Err = translateAgentError("agent-upload", ioOut.Err)
			if firstErr == nil {
				firstErr = outcomes[outIdx].Err
			}
			continue
		}
		if ioOut.Succeeded {
			outcomes[outIdx].Uploaded = true
			if batchAnswers != nil && effClient != nil {
				ans := batchAnswers[pair]
				if verAct, hasVer := ans.Actions["verify"]; hasVer {
					if vErr := effClient.VerifyAction(ctx, pair, verAct, ans.Authenticated.IsTrue(), opts.RefName, offered); vErr != nil {
						outcomes[outIdx].Err = vErr
						if firstErr == nil {
							firstErr = vErr
						}
						continue
					}
					outcomes[outIdx].Verified = true
				}
			}
		}
	}
	return outcomes, batchRes.TerminateFindings, firstErr
}

func translateAgentError(op string, err error) error {
	if err == nil {
		return nil
	}
	var ou *lfsagent.OutcomeUnknownError
	if errors.As(err, &ou) {
		oid, _ := lfs.ParseOID(ou.OID)
		return &lfs.OutcomeUnknownError{
			Op:     op,
			Pair:   lfs.PayloadPair{OID: oid, Size: ou.Size},
			Reason: ou.Reason,
			Cause:  err,
		}
	}
	var af *lfsagent.FailedError
	if errors.As(err, &af) {
		oid, _ := lfs.ParseOID(af.OID)
		return &lfs.AgentFailedError{
			Op:          op,
			Phase:       af.Phase,
			Agent:       af.Agent,
			Pair:        lfs.PayloadPair{OID: oid, Size: af.Size},
			Code:        af.Code,
			HasCode:     af.HasCode,
			ExitCode:    af.ExitCode,
			HasExitCode: af.HasExitCode,
			Message:     af.Message,
			Cause:       err,
		}
	}
	var le *lfsagent.LimitExceededError
	if errors.As(err, &le) {
		return &lfs.LimitExceededError{
			Op:          op,
			LimitName:   le.LimitName,
			Limit:       le.Limit,
			Observed:    le.Observed,
			HasObserved: le.HasObserved,
			Reason:      le.Reason,
			Cause:       err,
		}
	}
	var ioe *lfsagent.InvalidOptionsError
	if errors.As(err, &ioe) {
		return &lfs.InvalidOptionsError{
			Op:     op,
			Option: ioe.Option,
			Value:  ioe.Value,
			Reason: ioe.Reason,
			Cause:  err,
		}
	}
	var pr *lfsagent.ProgramRefusedError
	if errors.As(err, &pr) {
		return &transport.ProgramRefusedError{
			Program: pr.Program,
			Role:    "lfs-agent",
			Args:    slices.Clone(pr.Args),
			Reason:  pr.Reason,
			Cause:   err,
		}
	}
	return err
}

func stageOrBorrowUploadFile(
	ctx context.Context,
	store lfs.PayloadReader,
	stagingTree filetree.Tree,
	pair lfs.PayloadPair,
	idx int,
	bounds lfs.IOBounds,
) (hostPath string, release func() error, err error) {
	if borrower, ok := lfs.UnwrapPayloadAs[lfs.PayloadFileBorrower](store); ok && borrower != nil {
		p, rel, borrowed, bErr := borrower.BorrowPayloadFile(ctx, pair)
		if bErr != nil {
			return "", nil, bErr
		}
		if borrowed && p != "" {
			return p, rel, nil
		}
		if rel != nil {
			_ = rel()
		}
	}
	if stagingTree == nil || stagingHostDirOf(ctx, stagingTree) == "" {
		return "", nil, &lfs.InvalidOptionsError{
			Op:     "agent-stage-upload",
			Option: "AgentStagingTree",
			Reason: "non-directory payload store requires a host-rooted AgentStagingTree for external agent upload",
		}
	}
	relStage := fmt.Sprintf("agent-up-%s-%d", pair.OID.Hex(), idx)
	rc, oErr := store.OpenPayload(ctx, pair, bounds)
	if oErr != nil {
		return "", nil, oErr
	}
	pErr := stagingTree.PublishStream(ctx, relStage, rc, filetree.WriteOptions{CreateParents: true})
	cErr := rc.Close()
	if pErr != nil {
		return "", nil, pErr
	}
	if cErr != nil {
		_ = stagingTree.Remove(context.WithoutCancel(ctx), relStage)
		return "", nil, cErr
	}
	absPath, hostOK, hErr := filetree.ResolveHostRegularFile(ctx, stagingTree, relStage)
	if hErr != nil {
		_ = stagingTree.Remove(context.WithoutCancel(ctx), relStage)
		return "", nil, hErr
	}
	if !hostOK || absPath == "" {
		_ = stagingTree.Remove(context.WithoutCancel(ctx), relStage)
		return "", nil, &lfs.InvalidOptionsError{
			Op:     "agent-stage-upload",
			Option: "AgentStagingTree",
			Reason: "AgentStagingTree does not expose a direct host regular-file path for staged upload",
		}
	}
	return absPath, func() error {
		return stagingTree.Remove(context.Background(), relStage)
	}, nil
}

// FetchPayloadsOptions configures [FetchPayloads] as an explicit separate LFS
// payload download composition.
//
// A zero `Selection` ([lfs.PathSelection]) selects all candidate paths; any
// non-empty `Selection.Include` or `Selection.Exclude` filters candidate paths
// directly without requiring a separate boolean flag.
type FetchPayloadsOptions struct {
	Selection          lfs.PathSelection
	RefName            string
	Endpoint           lfs.Endpoint
	BasicTransfersOnly bool
	SSHTransfer        lfs.SSHTransferMode
	Bounds             lfshttp.Bounds
	StandaloneAgent    string
	StandaloneFactory  lfs.StandaloneFactory
	SchemePolicy       transport.SchemePolicy
	UserInitiated      bool
	HTTPClient         *lfshttp.Client
	SSHOpener          transport.SSHCommandOpener
	CustomAgents       []lfs.CustomAgent
	AgentAuthorizer    lfsagent.ProcessAuthorizer
	AgentStarter       lfsagent.ProcessStarter
	AgentStagingTree   filetree.Tree
	URLPolicy          urlpolicy.Policy
	AllowCleartext     bool
	Now                time.Time
}

// DefaultFetchPayloadsOptions returns [FetchPayloadsOptions] initialized with
// [lfshttp.DefaultBounds] and [transport.DefaultGitSchemePolicy] while keeping
// `UserInitiated` and `URLPolicy` at their safe deny-by-default zero values.
func DefaultFetchPayloadsOptions() FetchPayloadsOptions {
	return FetchPayloadsOptions{
		Bounds:       lfshttp.DefaultBounds(),
		SchemePolicy: transport.DefaultGitSchemePolicy(),
	}
}

// FetchPayloadsResult summarizes a completed [FetchPayloads] run.
type FetchPayloadsResult struct {
	Outcomes          []lfshttp.ItemOutcome
	TerminateFindings []lfsagent.TerminateFinding
}

// FetchPayloads downloads selected LFS payloads into narrow `dst`
// ([lfs.PayloadWriter]) as an explicit composition separate from Git `fetch`.
func FetchPayloads(
	ctx context.Context,
	dst lfs.PayloadWriter,
	candidates []lfs.PointerCandidate,
	opts FetchPayloadsOptions,
) (FetchPayloadsResult, error) {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in FetchPayloads is misuse")
	}
	if dst == nil {
		return FetchPayloadsResult{}, &lfs.InvalidOptionsError{Op: "fetch-payloads", Option: "Destination", Reason: "Destination PayloadWriter is required"}
	}
	if !opts.SSHTransfer.Valid() {
		return FetchPayloadsResult{}, &lfs.InvalidOptionsError{Op: "fetch-payloads", Option: "SSHTransfer", Value: opts.SSHTransfer.String(), Reason: "invalid SSHTransferMode"}
	}
	if strings.ContainsAny(opts.RefName, "\x00\r\n") {
		return FetchPayloadsResult{}, &lfs.InvalidOptionsError{Op: "fetch-payloads", Option: "RefName", Reason: "RefName contains NUL, CR, or LF"}
	}
	if err := lfshttp.ValidateBounds("fetch-payloads", opts.Bounds); err != nil {
		return FetchPayloadsResult{}, err
	}
	allRawPairs := make([]lfs.PayloadPair, len(candidates))
	for i, c := range candidates {
		allRawPairs[i] = c.Pair
	}
	if _, err := lfs.ValidateBatchPairs("fetch-payloads", allRawPairs); err != nil {
		return FetchPayloadsResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return FetchPayloadsResult{}, err
	}

	var selectedRawPairs []lfs.PayloadPair
	for _, c := range candidates {
		if c.Path != "" && !opts.Selection.Selects(c.Path) {
			continue
		}
		selectedRawPairs = append(selectedRawPairs, c.Pair)
	}
	dedupSelected, err := lfs.ValidateBatchPairs("fetch-payloads", selectedRawPairs)
	if err != nil {
		return FetchPayloadsResult{}, err
	}

	var pairs []lfs.PayloadPair
	for _, p := range dedupSelected {
		if p.Size == 0 {
			continue
		}
		pairs = append(pairs, p)
	}
	if len(pairs) == 0 {
		return FetchPayloadsResult{}, nil
	}
	if len(pairs) > opts.Bounds.MaxObjects {
		return FetchPayloadsResult{}, &lfs.LimitExceededError{
			Op:          "fetch-payloads",
			LimitName:   "MaxObjects",
			Limit:       int64(opts.Bounds.MaxObjects),
			Observed:    int64(len(pairs)),
			HasObserved: true,
			Reason:      "download object count exceeds MaxObjects",
		}
	}
	for _, p := range pairs {
		if err := lfs.CheckKnownSizeAdmission("fetch-payloads", p.Size, opts.Bounds.PayloadBounds); err != nil {
			return FetchPayloadsResult{}, err
		}
	}

	presence, hasPresence := lfs.UnwrapPayloadAs[lfs.PayloadPresence](dst)
	var needDownload []lfs.PayloadPair
	needSet := make(map[lfs.PayloadPair]bool, len(pairs))
	for _, p := range pairs {
		if hasPresence && presence != nil {
			has, hErr := presence.HasPayload(ctx, p)
			if hErr != nil {
				return FetchPayloadsResult{}, hErr
			}
			if has {
				continue
			}
		}
		needDownload = append(needDownload, p)
		needSet[p] = true
	}

	if opts.StandaloneAgent == lfs.StandaloneFileAdapterName {
		if len(needDownload) > 0 && opts.Bounds.Concurrency == 0 {
			return FetchPayloadsResult{}, &lfs.LimitExceededError{
				Op:        "fetch-payloads",
				LimitName: "Concurrency",
				Limit:     0,
				Reason:    "zero Concurrency admits no non-empty payload transfer",
			}
		}
		remoteTarget := opts.Endpoint.Endpoint
		if remoteTarget == "" {
			remoteTarget = opts.Endpoint.LocalPath
		}
		if isNilStandaloneFactory(opts.StandaloneFactory) {
			return FetchPayloadsResult{}, &lfs.EndpointUnavailableError{
				Op:       "fetch-payloads",
				Endpoint: lfs.RedactEndpoint(remoteTarget),
				Reason:   "standalone-file adapter requires a configured StandaloneFactory",
			}
		}
		sfOpts := StandaloneFileOptions{
			Remote:            remoteTarget,
			StandaloneFactory: opts.StandaloneFactory,
			SchemePolicy:      opts.SchemePolicy,
			UserInitiated:     opts.UserInitiated && opts.Endpoint.Origin.Kind == "",
			URLPolicy:         opts.URLPolicy,
			Origin:            opts.Endpoint.Origin,
			Bounds:            opts.Bounds.PayloadBounds,
		}
		outcomes, err := DownloadStandaloneFile(ctx, dst, pairs, sfOpts)
		return FetchPayloadsResult{Outcomes: outcomes}, err
	}
	if opts.StandaloneAgent != "" {
		if err := checkEndpointURLAndSchemeAdmission(
			ctx,
			"fetch-payloads",
			opts.Endpoint,
			opts.Endpoint.Origin,
			opts.URLPolicy,
			opts.SchemePolicy,
			opts.UserInitiated,
			opts.URLPolicy != nil,
		); err != nil {
			return FetchPayloadsResult{}, err
		}
		agCfg, found := findCustomAgent(opts.CustomAgents, opts.StandaloneAgent, lfs.TransferDownload)
		if !found {
			return FetchPayloadsResult{}, &lfs.EndpointUnavailableError{
				Op:       "fetch-payloads",
				Endpoint: lfs.RedactEndpoint(opts.Endpoint.Endpoint),
				Reason:   fmt.Sprintf("standalone transfer agent %q is not configured or not eligible for download", lfs.RedactDiagnostic(opts.StandaloneAgent)),
			}
		}
		if len(needDownload) == 0 {
			out := make([]lfshttp.ItemOutcome, len(pairs))
			for i, p := range pairs {
				out[i] = lfshttp.ItemOutcome{Pair: p, Adapter: agCfg.Name, SkippedExisting: true}
			}
			return FetchPayloadsResult{Outcomes: out}, nil
		}
		agOut, termFindings, err := runExternalAgentDownload(ctx, dst, agCfg, needDownload, nil, nil, nil, opts)
		outcomes := mergeSkippedAndActiveDownloadOutcomes(pairs, needSet, agCfg.Name, agOut)
		return FetchPayloadsResult{Outcomes: outcomes, TerminateFindings: termFindings}, err
	}

	if len(needDownload) == 0 {
		adapter := "basic"
		if opts.Endpoint.HasSSH() && opts.SSHOpener != nil && !opts.BasicTransfersOnly && opts.SSHTransfer != lfs.SSHTransferNever {
			adapter = "ssh"
		}
		out := make([]lfshttp.ItemOutcome, len(pairs))
		for i, p := range pairs {
			out[i] = lfshttp.ItemOutcome{
				Pair:            p,
				Adapter:         adapter,
				SkippedExisting: true,
			}
		}
		return FetchPayloadsResult{Outcomes: out}, nil
	}

	sshMode := opts.SSHTransfer
	if opts.BasicTransfersOnly {
		sshMode = lfs.SSHTransferNever
	}
	if opts.Endpoint.HasSSH() && opts.SSHOpener != nil && sshMode != lfs.SSHTransferNever {
		sshOut, negotiated, sshErr := tryPureSSHDownload(ctx, dst, needDownload, pairs, needSet, opts)
		if sshErr == nil {
			return FetchPayloadsResult{Outcomes: sshOut}, nil
		}
		if sshMode == lfs.SSHTransferAlways || negotiated || isFatalNonNegotiableSSHError(sshErr) {
			return FetchPayloadsResult{Outcomes: sshOut}, sshErr
		}
	} else if sshMode == lfs.SSHTransferAlways {
		return FetchPayloadsResult{}, &lfs.EndpointUnavailableError{
			Op:       "fetch-payloads",
			Endpoint: lfs.RedactEndpoint(opts.Endpoint.Endpoint),
			Reason:   "SSHTransferAlways requires an SSH endpoint and SSHCommandOpener",
		}
	}

	if opts.HTTPClient == nil {
		return FetchPayloadsResult{}, &lfs.EndpointUnavailableError{
			Op:       "fetch-payloads",
			Endpoint: lfs.RedactEndpoint(opts.Endpoint.Endpoint),
			Reason:   "HTTP LFS client is required for batch download",
		}
	}
	effClient, cErr := prepareHTTPClient(
		ctx,
		"fetch-payloads",
		opts.HTTPClient,
		opts.Endpoint,
		opts.Bounds,
		opts.URLPolicy,
		opts.SchemePolicy,
		opts.UserInitiated,
		opts.AllowCleartext,
		opts.Now,
	)
	if cErr != nil {
		return FetchPayloadsResult{}, cErr
	}

	offers := lfs.OfferedAdapters(lfs.TransferDownload, opts.BasicTransfersOnly, false, opts.CustomAgents)
	selectedAdapter, batchObjs, bErr := effClient.Batch(ctx, lfs.TransferDownload, needDownload, opts.RefName, offers)
	if bErr != nil {
		return FetchPayloadsResult{}, bErr
	}
	if selectedAdapter == "" || selectedAdapter == "basic" {
		dlRes, err := effClient.ExecuteDownloadBatch(ctx, dst, "basic", batchObjs, pairs, opts.RefName, offers)
		return FetchPayloadsResult{Outcomes: dlRes.Outcomes}, err
	}

	agCfg, found := findCustomAgent(opts.CustomAgents, selectedAdapter, lfs.TransferDownload)
	if !found {
		return FetchPayloadsResult{}, &lfs.EndpointUnavailableError{
			Op:       "fetch-payloads",
			Endpoint: lfs.RedactEndpoint(effClient.Engine().Endpoint()),
			Reason:   fmt.Sprintf("peer selected unsupported or unoffered download adapter %q", lfs.RedactDiagnostic(selectedAdapter)),
		}
	}
	ansMap := make(map[lfs.PayloadPair]lfshttp.BatchResponseObject, len(batchObjs))
	var activePairs []lfs.PayloadPair
	outcomes := make([]lfshttp.ItemOutcome, 0, len(pairs))
	for _, p := range pairs {
		if !needSet[p] {
			outcomes = append(outcomes, lfshttp.ItemOutcome{
				Pair:            p,
				Adapter:         selectedAdapter,
				SkippedExisting: true,
			})
		}
	}
	var firstObjErr error
	for _, ans := range batchObjs {
		p := ans.Pair
		if ans.Error != nil {
			objErr := lfshttp.ObjectErrorToErr(lfs.TransferDownload, effClient.Engine().Endpoint(), p, ans.Error)
			outcomes = append(outcomes, lfshttp.ItemOutcome{Pair: p, Adapter: selectedAdapter, Err: objErr})
			if firstObjErr == nil {
				firstObjErr = objErr
			}
			continue
		}
		if _, hasDL := ans.Actions["download"]; !hasDL {
			outcomes = append(outcomes, lfshttp.ItemOutcome{
				Pair:            p,
				Adapter:         selectedAdapter,
				SkippedExisting: true,
			})
			continue
		}
		ansMap[p] = ans
		activePairs = append(activePairs, p)
	}
	if len(activePairs) == 0 {
		return FetchPayloadsResult{Outcomes: outcomes}, firstObjErr
	}
	agOut, termFindings, agErr := runExternalAgentDownload(ctx, dst, agCfg, activePairs, ansMap, offers, effClient, opts)
	outcomes = append(outcomes, agOut...)
	if firstObjErr != nil && agErr == nil {
		agErr = firstObjErr
	}
	return FetchPayloadsResult{Outcomes: outcomes, TerminateFindings: termFindings}, agErr
}

func mergeSkippedAndActiveDownloadOutcomes(
	allPairs []lfs.PayloadPair,
	needSet map[lfs.PayloadPair]bool,
	adapter string,
	activeOut []lfshttp.ItemOutcome,
) []lfshttp.ItemOutcome {
	byPair := make(map[lfs.PayloadPair]lfshttp.ItemOutcome, len(activeOut))
	for _, o := range activeOut {
		byPair[o.Pair] = o
	}
	out := make([]lfshttp.ItemOutcome, len(allPairs))
	for i, p := range allPairs {
		if !needSet[p] {
			out[i] = lfshttp.ItemOutcome{
				Pair:            p,
				Adapter:         adapter,
				SkippedExisting: true,
			}
			continue
		}
		if ao, ok := byPair[p]; ok {
			out[i] = ao
		} else {
			out[i] = lfshttp.ItemOutcome{Pair: p, Adapter: adapter}
		}
	}
	return out
}

func tryPureSSHDownload(
	ctx context.Context,
	dst lfs.PayloadWriter,
	needDownload []lfs.PayloadPair,
	allPairs []lfs.PayloadPair,
	needSet map[lfs.PayloadPair]bool,
	opts FetchPayloadsOptions,
) (outcomes []lfshttp.ItemOutcome, negotiated bool, err error) {
	if opts.Bounds.Concurrency == 0 && len(needDownload) > 0 {
		return nil, false, &lfs.LimitExceededError{
			Op:        "fetch-payloads",
			LimitName: "Concurrency",
			Limit:     0,
			Reason:    "zero Concurrency admits no non-empty payload transfer",
		}
	}
	sshAddr, parseErr := transport.ParseAddress(opts.Endpoint.SSHAddress)
	if parseErr != nil {
		return nil, false, &lfs.InvalidOptionsError{
			Op:     "fetch-payloads",
			Option: "Endpoint.SSHAddress",
			Value:  lfs.RedactEndpoint(opts.Endpoint.SSHAddress),
			Reason: lfs.RedactDiagnostic(parseErr.Error()),
			Cause:  parseErr,
		}
	}
	sessOpts := lfsssh.DefaultSessionOptions()
	sessOpts.Address = sshAddr
	sessOpts.Origin = opts.Endpoint.Origin
	sessOpts.UserInitiated = opts.UserInitiated && opts.Endpoint.Origin.Kind == ""
	sessOpts.Operation = lfs.TransferDownload
	sessOpts.Opener = opts.SSHOpener
	sessOpts.URLPolicy = opts.URLPolicy
	sessOpts.SchemePolicy = opts.SchemePolicy
	if !opts.Now.IsZero() {
		sessOpts.Clock = object.FixedClock(opts.Now.UTC())
	}
	applyHTTPBoundsToSSHSession(&sessOpts, opts.Bounds)

	sess, oErr := lfsssh.OpenSession(ctx, sessOpts)
	if oErr != nil {
		return nil, false, oErr
	}
	defer func() { _ = sess.Close() }()

	rows, bErr := sess.Batch(ctx, needDownload, opts.RefName)
	if bErr != nil {
		return nil, false, bErr
	}
	negotiated = true

	outcomes = make([]lfshttp.ItemOutcome, len(allPairs))
	idxByPair := make(map[lfs.PayloadPair]int, len(allPairs))
	for i, p := range allPairs {
		outcomes[i] = lfshttp.ItemOutcome{
			Pair:            p,
			Adapter:         "ssh",
			SkippedExisting: !needSet[p],
		}
		idxByPair[p] = i
	}

	var firstErr error
	for _, row := range rows {
		outIdx, ok := idxByPair[row.Pair]
		if !ok {
			continue
		}
		rowOut, _, rErr := sess.ExecuteDownloadRow(ctx, dst, row, opts.RefName)
		outcomes[outIdx] = lfshttp.ItemOutcome{
			Pair:            row.Pair,
			Adapter:         "ssh",
			Downloaded:      rowOut.Downloaded,
			SkippedExisting: rowOut.SkippedExisting,
			PutResult:       rowOut.PutResult,
			Err:             rowOut.Err,
		}
		if rErr != nil && firstErr == nil {
			firstErr = rErr
		}
	}

	qErr := sess.CloseGracefully(ctx)
	if firstErr != nil {
		return outcomes, negotiated, firstErr
	}
	if qErr != nil {
		return outcomes, negotiated, qErr
	}
	return outcomes, negotiated, nil
}

func validateActionDestinationForAgent(
	ctx context.Context,
	act lfshttp.WireAction,
	ep lfs.Endpoint,
	uPol urlpolicy.Policy,
	allowCleartext bool,
) error {
	orig := ep.Origin
	if orig.Kind == "" {
		orig = urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: "lfs-agent-action", Base: ep.Endpoint}
	} else {
		orig = urlpolicy.ResolvePreservingOrigin(urlpolicy.URLCheckRequest{Target: ep.Endpoint, Origin: orig}, act.Href).Origin
	}
	if err := urlpolicy.Check(ctx, uPol, urlpolicy.URLCheckRequest{
		Target: act.Href,
		Origin: orig,
	}); err != nil {
		return err
	}
	lowerHref := strings.ToLower(act.Href)
	if strings.HasPrefix(lowerHref, "http://") || strings.HasPrefix(lowerHref, "https://") {
		dest, _, _, hasURLPass, _, err := credential.ParseURL(act.Href)
		if err != nil {
			return err
		}
		if hasURLPass || len(act.Header()) > 0 {
			if err := dest.CheckCleartext(allowCleartext); err != nil {
				return err
			}
		}
	}
	return nil
}

func runExternalAgentDownload(
	ctx context.Context,
	dst lfs.PayloadWriter,
	agCfg lfs.CustomAgent,
	pairs []lfs.PayloadPair,
	batchAnswers map[lfs.PayloadPair]lfshttp.BatchResponseObject,
	offered []string,
	effClient *lfshttp.Client,
	opts FetchPayloadsOptions,
) ([]lfshttp.ItemOutcome, []lfsagent.TerminateFinding, error) {
	if opts.AgentStagingTree == nil {
		return nil, nil, &lfs.InvalidOptionsError{
			Op:     "agent-download",
			Option: "AgentStagingTree",
			Reason: "AgentStagingTree is required to consume downloaded agent files within confined authority",
		}
	}
	stageHostDir := stagingHostDirOf(ctx, opts.AgentStagingTree)
	effEP, effPol, effCleartext := resolveAgentPolicySettings(opts.Endpoint, opts.URLPolicy, opts.AllowCleartext, effClient)

	outcomes := make([]lfshttp.ItemOutcome, len(pairs))
	for i, p := range pairs {
		outcomes[i] = lfshttp.ItemOutcome{Pair: p, Adapter: agCfg.Name}
	}

	var items []lfsagent.ItemRequest
	var itemOutIdx []int
	for i, pair := range pairs {
		var wireAct *lfsagent.Action
		if batchAnswers != nil {
			ans := batchAnswers[pair]
			dlAct, hasDL := ans.Actions["download"]
			if hasDL && isAgentActionExpired(dlAct, opts.Now, effClient) {
				if effClient == nil || opts.Bounds.MaxRetries <= 0 {
					return nil, nil, &lfs.EndpointUnavailableError{
						Op:       "agent-download",
						Endpoint: lfs.RedactEndpoint(dlAct.Href),
						Reason:   "agent action expired before starting transfer",
					}
				}
				refreshed := false
				for retry := 0; retry < opts.Bounds.MaxRetries; retry++ {
					_, newObjs, bErr := effClient.Batch(ctx, lfs.TransferDownload, []lfs.PayloadPair{pair}, opts.RefName, offered)
					if bErr != nil {
						return nil, nil, bErr
					}
					if len(newObjs) == 0 {
						hasDL = false
						refreshed = true
						break
					}
					newAns := newObjs[0]
					if newAns.Error != nil {
						return nil, nil, lfshttp.ObjectErrorToErr(lfs.TransferDownload, effClient.Engine().Endpoint(), pair, newAns.Error)
					}
					batchAnswers[pair] = newAns
					dlAct, hasDL = newAns.Actions["download"]
					if !hasDL || !isAgentActionExpired(dlAct, opts.Now, effClient) {
						refreshed = true
						break
					}
				}
				if !refreshed {
					return nil, nil, &lfs.EndpointUnavailableError{
						Op:       "agent-download",
						Endpoint: lfs.RedactEndpoint(dlAct.Href),
						Reason:   "agent action remained expired after MaxRetries",
					}
				}
			}
			if !hasDL {
				outcomes[i].SkippedExisting = true
				continue
			}
			if vErr := validateActionDestinationForAgent(ctx, dlAct, effEP, effPol, effCleartext); vErr != nil {
				return nil, nil, vErr
			}
			wireAct = buildAgentWireAction(dlAct)
		}
		items = append(items, lfsagent.ItemRequest{
			Event:  lfsagent.OperationDownload,
			OID:    pair.OID.Hex(),
			Size:   pair.Size,
			Action: wireAct,
		})
		itemOutIdx = append(itemOutIdx, i)
	}

	if len(items) == 0 {
		return outcomes, nil, nil
	}

	bOpts := lfsagent.DefaultBatchOptions()
	bOpts.AgentName = agCfg.Name
	bOpts.Program = agCfg.Program
	bOpts.Args = slices.Clone(agCfg.Args)
	bOpts.Operation = lfsagent.OperationDownload
	bOpts.Remote = opts.Endpoint.Remote
	if bOpts.Remote == "" {
		bOpts.Remote = effEP.Endpoint
	}
	bOpts.Concurrent = agCfg.Concurrent
	bOpts.Concurrency = opts.Bounds.Concurrency
	bOpts.Items = items
	bOpts.Authorizer = opts.AgentAuthorizer
	bOpts.Starter = opts.AgentStarter

	batchRes, runErr := lfsagent.RunBatch(ctx, bOpts)
	var firstErr error
	if runErr != nil {
		firstErr = translateAgentError("agent-download", runErr)
	}
	storeNow := effectiveNowForStore(opts.Now, effClient)
	for j, ioOut := range batchRes.Outcomes {
		outIdx := itemOutIdx[j]
		pair := pairs[outIdx]
		if ioOut.Err != nil {
			outcomes[outIdx].Err = translateAgentError("agent-download", ioOut.Err)
			if firstErr == nil {
				firstErr = outcomes[outIdx].Err
			}
			continue
		}
		if ioOut.Succeeded {
			relPath, ok := resolveConfinedDownloadPath(ioOut.DownloadPath, stageHostDir)
			if !ok {
				outsideErr := &lfs.InvalidOptionsError{
					Op:     "agent-download",
					Option: "DownloadPath",
					Value:  lfs.RedactDiagnostic(ioOut.DownloadPath),
					Reason: "agent returned download path outside confined AgentStagingTree authority",
				}
				outcomes[outIdx].Err = outsideErr
				if firstErr == nil {
					firstErr = outsideErr
				}
				continue
			}
			cleanupCtx := context.WithoutCancel(ctx)
			info, stErr := opts.AgentStagingTree.Lstat(cleanupCtx, relPath)
			if stErr != nil {
				if err := ctx.Err(); err != nil {
					stErr = err
				}
				outcomes[outIdx].Err = stErr
				if firstErr == nil {
					firstErr = stErr
				}
				continue
			}
			if info.Kind != filetree.KindRegular {
				nonRegErr := &lfs.InvalidOptionsError{
					Op:     "agent-download",
					Option: "DownloadPath",
					Value:  lfs.RedactDiagnostic(ioOut.DownloadPath),
					Reason: "agent returned non-regular download entry",
				}
				outcomes[outIdx].Err = nonRegErr
				if firstErr == nil {
					firstErr = nonRegErr
				}
				continue
			}
			if err := ctx.Err(); err != nil {
				_ = opts.AgentStagingTree.Remove(cleanupCtx, relPath)
				outcomes[outIdx].Err = err
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			rc, oErr := opts.AgentStagingTree.Open(ctx, relPath)
			if oErr != nil {
				_ = opts.AgentStagingTree.Remove(cleanupCtx, relPath)
				outcomes[outIdx].Err = oErr
				if firstErr == nil {
					firstErr = oErr
				}
				continue
			}
			putRes, pErr := dst.PutPayload(ctx, rc, lfs.PutPayloadOptions{
				Expected: pair,
				Bounds:   opts.Bounds.PayloadBounds,
				Now:      storeNow,
			})
			_ = rc.Close()
			_ = opts.AgentStagingTree.Remove(cleanupCtx, relPath)
			if pErr != nil {
				outcomes[outIdx].Err = pErr
				if firstErr == nil {
					firstErr = pErr
				}
				continue
			}
			outcomes[outIdx].PutResult = putRes
			outcomes[outIdx].Downloaded = true
		}
	}
	return outcomes, batchRes.TerminateFindings, firstErr
}
