package lfs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

const (
	defaultConcurrentTransfers = 8
	defaultMaxRetries          = 8
	defaultTLSTimeoutSeconds   = 30
	defaultMaxRetryDelaySecs   = 10
)

// ResolvedOptionReport records the resolved typed Go option mapping of
// `lfs.<url>.access`, `lfs.storage`, `lfs.extension.<name>.priority`,
// `lfs.gitprotocol`, `lfs.allowincompletepush`, and `lfs.skipdownloaderrors`
// without granting program, filesystem, URL, or credential permission.
type ResolvedOptionReport struct {
	AccessMode          lfshttp.AccessMode
	StorageRoot         string
	extensionPriorities map[string]int
	GitProtocol         string
	HasEmptyGitProtocol bool
	AllowIncompletePush bool
	SkipDownloadErrors  bool
}

// NewResolvedOptionReport constructs a [ResolvedOptionReport] cloning any
// supplied extension priority map.
func NewResolvedOptionReport(
	access lfshttp.AccessMode,
	storageRoot string,
	priorities map[string]int,
	gitProto string,
	hasEmptyProto bool,
	allowIncomplete bool,
	skipDownloadErrors bool,
) ResolvedOptionReport {
	return ResolvedOptionReport{
		AccessMode:          access.Effective(),
		StorageRoot:         storageRoot,
		extensionPriorities: maps.Clone(priorities),
		GitProtocol:         gitProto,
		HasEmptyGitProtocol: hasEmptyProto,
		AllowIncompletePush: allowIncomplete,
		SkipDownloadErrors:  skipDownloadErrors,
	}
}

// ExtensionPriorities returns a copy of the resolved extension priority map.
func (r ResolvedOptionReport) ExtensionPriorities() map[string]int {
	if len(r.extensionPriorities) == 0 {
		return nil
	}
	return maps.Clone(r.extensionPriorities)
}

// TranslateStorageRoot resolves `lfs.storage` into a host directory path:
// relative values resolve against `commonDir`, absolute values are used as-is,
// and absent or empty values default to `filepath.Join(commonDir, "lfs")`
// without opening or mutating filesystem directories.
func TranslateStorageRoot(mc MergedConfig, commonDir string) string {
	e, ok := mc.lookupLast("lfs", "", "storage", true)
	if !ok || e.Valueless || e.Value == "" {
		if commonDir == "" {
			return "lfs"
		}
		return filepath.Join(commonDir, "lfs")
	}
	if filepath.IsAbs(e.Value) {
		return filepath.Clean(e.Value)
	}
	if commonDir == "" {
		return filepath.Clean(e.Value)
	}
	return filepath.Join(commonDir, e.Value)
}

// StorageRootResolver translates `<commonDir>/config` `lfs.storage` into a host
// directory path and its [urlpolicy.Origin] provenance over a confined
// [filetree.Reader] without following symbolic links.
//
// Its [StorageRootResolver.ResolveStorageRoot] method implicitly satisfies
// `gitdir.StorageRootResolver`.
type StorageRootResolver struct{}

// NewStorageRootResolver returns a stateless [StorageRootResolver].
func NewStorageRootResolver() StorageRootResolver {
	return StorageRootResolver{}
}

// ResolveStorageRoot reads `<commonDir>/config` (when present as a regular file
// in `commonTree`) and resolves `lfs.storage` against `commonDir` via
// [TranslateStorageRoot], returning non-zero [urlpolicy.Origin] provenance when
// `<commonDir>/config` explicitly configures `lfs.storage`.
func (StorageRootResolver) ResolveStorageRoot(ctx context.Context, commonTree filetree.Reader, commonDir string) (string, urlpolicy.Origin, error) {
	if ctx == nil {
		panic("config/lfs: nil context.Context in StorageRootResolver.ResolveStorageRoot is misuse")
	}
	if err := ctx.Err(); err != nil {
		return "", urlpolicy.Origin{}, err
	}
	if commonTree == nil {
		return TranslateStorageRoot(MergedConfig{}, commonDir), urlpolicy.Origin{}, nil
	}
	cfgBytes, okCfg, rErr := readRegularNoSymlinkFromFileTree(ctx, commonTree, "config")
	if rErr != nil {
		return "", urlpolicy.Origin{}, rErr
	}
	if !okCfg {
		return TranslateStorageRoot(MergedConfig{}, commonDir), urlpolicy.Origin{}, nil
	}
	cfgName := "config"
	if commonDir != "" {
		cfgName = filepath.Join(commonDir, "config")
	}
	src, iErr := config.Parse(cfgBytes, config.Origin{Scope: config.ScopeLocal, Name: cfgName})
	if iErr != nil {
		return "", urlpolicy.Origin{}, iErr
	}
	vw, vErr := config.NewView(src)
	if vErr != nil {
		return "", urlpolicy.Origin{}, vErr
	}
	mc := Merge(&vw, Loaded{})
	root := TranslateStorageRoot(mc, commonDir)
	var orig urlpolicy.Origin
	if e, ok := mc.lookupLast("lfs", "", "storage", true); ok && !e.Valueless && e.Value != "" {
		orig = urlpolicy.Origin{
			Kind:   urlpolicy.OriginRemoteConfig,
			Source: cfgName,
			Key:    "lfs.storage",
		}
	}
	return root, orig, nil
}

// TranslateSkipDownloadErrors selects skip-download-errors when EITHER
// `lfs.skipdownloaderrors` OR `GIT_LFS_SKIP_DOWNLOAD_ERRORS` is true, treating
// absent or invalid booleans as false so a false environment value NEVER
// cancels a true configuration value.
func TranslateSkipDownloadErrors(mc MergedConfig, hostEnv host.Environment) bool {
	cfgTrue := lookupBoolDefaultFalse(mc, "lfs", "", "skipdownloaderrors", false)
	envRaw, envSet := hostEnv.LookupEnv("GIT_LFS_SKIP_DOWNLOAD_ERRORS")
	envTrue := false
	if envSet {
		if b, ok := config.ParseBool(envRaw, false); ok && b {
			envTrue = true
		}
	}
	return cfgTrue || envTrue
}

// TranslatePathSelection translates `lfs.fetchinclude` and `lfs.fetchexclude`
// as comma-separated gitignore-style patterns over root-relative slash paths,
// with exclude winning and absent lists empty, without changing clean
// selection.
func TranslatePathSelection(mc MergedConfig) lfs.PathSelection {
	var incRaw, excRaw string
	if e, ok := mc.lookupLast("lfs", "", "fetchinclude", false); ok && !e.Valueless {
		incRaw = e.Value
	}
	if e, ok := mc.lookupLast("lfs", "", "fetchexclude", false); ok && !e.Valueless {
		excRaw = e.Value
	}
	return lfs.PathSelection{
		Include: compileCommaGitignorePatterns(incRaw),
		Exclude: compileCommaGitignorePatterns(excRaw),
	}
}

func compileCommaGitignorePatterns(raw string) []pattern.Matcher {
	if raw == "" {
		return nil
	}
	var out []pattern.Matcher
	for part := range strings.SplitSeq(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		out = append(out, compileSingleGitignorePattern(trimmed))
	}
	return out
}

type gitignorePathMatcher struct {
	list *wildmatch.PathPatternList
}

func (m gitignorePathMatcher) Match(relPath string) bool {
	relPath = strings.Trim(relPath, "/")
	if relPath == "" {
		return false
	}
	// Evaluate ancestor directories too so directory patterns like `assets/` or
	// `vendor` match descendant file paths `assets/img.png` just like gitignore!
	for idx := 0; idx < len(relPath); idx++ {
		if relPath[idx] == '/' {
			dirPrefix := relPath[:idx]
			if m.list.Match(dirPrefix, true) == pattern.DecisionInclude {
				return true
			}
		}
	}
	return m.list.Match(relPath, false) == pattern.DecisionInclude
}

func compileSingleGitignorePattern(pat string) pattern.Matcher {
	list := wildmatch.ParsePathPatterns([]byte(pat+"\n"), wildmatch.PathPatternOptions{})
	return gitignorePathMatcher{list: list}
}

// ExtensionProgramOptions configures external extension command execution for
// [AdaptExtensionProgramOptions] without ambient `os/exec` authority.
type ExtensionProgramOptions struct {
	Authorizer host.ProgramAuthorizer
	Streamer   host.ProgramStreamer
	WorkingDir string
	Env        []string
}

// DefaultExtensionProgramOptions returns [ExtensionProgramOptions] with
// refusal-by-default program execution.
func DefaultExtensionProgramOptions() ExtensionProgramOptions {
	return ExtensionProgramOptions{}
}

func cloneProgramEnv(env []string) ([]string, bool) {
	if env == nil {
		return nil, false
	}
	cloned := slices.Clone(env)
	if cloned == nil {
		cloned = []string{}
	}
	return cloned, true
}

// AdaptExtensionProgramOptions adapts `host` authorization and streaming
// execution into `lfs.FilterOptions.{Authorizer,Streamer}` so translated
// [lfs.ExtensionSpec] command strings execute through [lfs.Clean] and
// [lfs.Smudge] with bounded output and fatal refusal semantics.
func AdaptExtensionProgramOptions(opts ExtensionProgramOptions) (lfs.ProgramAuthorizer, lfs.ProcessStreamer) {
	envClone, hasBaseEnv := cloneProgramEnv(opts.Env)
	workDir := opts.WorkingDir
	hasStreamer := opts.Streamer != nil
	if fn, ok := opts.Streamer.(host.ProgramStreamerFunc); ok && fn == nil {
		hasStreamer = false
	}

	buildHostReq := func(req lfs.ProcessRequest) host.ProgramRequest {
		useWorkDir := req.WorkingDir
		if useWorkDir == "" {
			useWorkDir = workDir
		}
		useEnv, hasReqEnv := cloneProgramEnv(req.Env)
		if !hasReqEnv && hasBaseEnv {
			useEnv, _ = cloneProgramEnv(envClone)
		}
		return host.ProgramRequest{
			Role:       host.RoleFilter,
			Program:    req.Program,
			Args:       slices.Clone(req.Args),
			WorkingDir: useWorkDir,
			Env:        useEnv,
		}
	}

	auth := lfs.ProgramAuthorizerFunc(func(ctx context.Context, req lfs.ProcessRequest) (bool, error) {
		pReq := buildHostReq(req)
		if err := host.AuthorizeProgram(ctx, pReq, opts.Authorizer, hasStreamer); err != nil {
			return false, err
		}
		return true, nil
	})

	streamer := lfs.ProcessStreamerFunc(func(ctx context.Context, req lfs.ProcessRequest) (lfs.RunningProcess, error) {
		pReq := buildHostReq(req)
		if !hasStreamer {
			hostErr := &host.ProgramRefusedError{
				Program: pReq.Program,
				Role:    pReq.Role,
				Args:    slices.Clone(pReq.Args),
			}
			return nil, &lfs.ProgramRefusedError{
				Program: req.Program,
				Role:    req.Role,
				Args:    slices.Clone(req.Args),
				Reason:  lfs.RedactDiagnostic(hostErr.Error()),
				Cause:   hostErr,
			}
		}
		proc, err := opts.Streamer.StartProgram(ctx, pReq)
		if err != nil {
			if errors.Is(err, host.ErrProgramRefused) {
				return nil, &lfs.ProgramRefusedError{
					Program: req.Program,
					Role:    req.Role,
					Args:    slices.Clone(req.Args),
					Reason:  lfs.RedactDiagnostic(err.Error()),
					Cause:   err,
				}
			}
			return nil, err
		}
		return proc, nil
	})
	return auth, streamer
}

// TranslatedFilterRegistration holds any
// `filter.lfs.{clean,smudge,process,required}` driver settings present in
// trusted `.gitconfig`.
type TranslatedFilterRegistration struct {
	CleanCommand   string
	SmudgeCommand  string
	ProcessCommand string
	Required       bool
}

// TranslateExtensions translates `lfs.extension.<name>.{clean,smudge,priority}`
// (plus `filter.lfs.*` registration) into ordered [lfs.ExtensionSpec] records:
//   - only 4-part `lfs.extension.<name>.<prop>` keys are admitted (skipping
//     empty or dotted `<name>` and preserving case);
//   - priority starts at `0`, is replaced by a non-negative representable
//     decimal integer, and is left unchanged by invalid or negative values;
//   - duplicate resolved priorities fail as [*lfs.InvalidOptionsError];
//   - `.clean` and `.smudge` command strings are admitted ONLY from trusted
//     `.gitconfig` sources — NEVER from in-tree `.lfsconfig` — keeping
//     `CleanFunc` and `SmudgeFunc` nil so external program execution goes
//     through `lfs.FilterOptions.{Authorizer,Streamer}`.
func TranslateExtensions(
	mc MergedConfig,
) ([]lfs.ExtensionSpec, TranslatedFilterRegistration, error) {
	var reg TranslatedFilterRegistration
	if e, ok := mc.lookupLast("filter", "lfs", "clean", true); ok && !e.Valueless {
		reg.CleanCommand = e.Value
	}
	if e, ok := mc.lookupLast("filter", "lfs", "smudge", true); ok && !e.Valueless {
		reg.SmudgeCommand = e.Value
	}
	if e, ok := mc.lookupLast("filter", "lfs", "process", true); ok && !e.Valueless {
		reg.ProcessCommand = e.Value
	}
	reg.Required = lookupBoolDefaultFalse(mc, "filter", "lfs", "required", true)

	type extAccum struct {
		name      string
		priority  int
		cleanCmd  string
		smudgeCmd string
	}
	var order []string
	byName := make(map[string]*extAccum)
	getOrCreate := func(name string) *extAccum {
		if ex, ok := byName[name]; ok {
			return ex
		}
		ex := &extAccum{name: name, priority: 0}
		byName[name] = ex
		order = append(order, name)
		return ex
	}

	for _, it := range mc.items {
		canon := CanonicalDotKey(it.entry.Key)
		parts := strings.Split(canon, ".")
		// Exactly 4 dot-separated parts (`lfs.extension.<name>.<prop>`), skipping dotted or empty names!
		if len(parts) != 4 || parts[0] != "lfs" || parts[1] != "extension" || parts[2] == "" {
			continue
		}
		extName := parts[2]
		prop := parts[3]

		switch prop {
		case "priority":
			ex := getOrCreate(extName)
			if !it.entry.Valueless {
				if v, ok := parseNonNegativeDecimalInt(it.entry.Value); ok {
					ex.priority = v
				}
			}
		case "clean":
			// Clean/smudge commands admitted ONLY from trusted `.gitconfig`!
			if !it.trusted {
				continue
			}
			ex := getOrCreate(extName)
			if !it.entry.Valueless {
				ex.cleanCmd = it.entry.Value
			} else {
				ex.cleanCmd = ""
			}
		case "smudge":
			if !it.trusted {
				continue
			}
			ex := getOrCreate(extName)
			if !it.entry.Valueless {
				ex.smudgeCmd = it.entry.Value
			} else {
				ex.smudgeCmd = ""
			}
		}
	}

	if len(order) == 0 {
		return nil, reg, nil
	}

	seenPrio := make(map[int]string, len(order))
	specs := make([]lfs.ExtensionSpec, 0, len(order))
	for _, name := range order {
		ex := byName[name]
		if prev, dup := seenPrio[ex.priority]; dup {
			return nil, reg, &lfs.InvalidOptionsError{
				Op:     "translate-extensions",
				Option: "Priority",
				Value:  strconv.Itoa(ex.priority),
				Reason: fmt.Sprintf("duplicate LFS extension priority %d shared by %q and %q", ex.priority, prev, ex.name),
			}
		}
		seenPrio[ex.priority] = ex.name

		specs = append(specs, lfs.ExtensionSpec{
			Name:          ex.name,
			Priority:      ex.priority,
			CleanCommand:  ex.cleanCmd,
			SmudgeCommand: ex.smudgeCmd,
		})
	}

	slices.SortFunc(specs, func(a, b lfs.ExtensionSpec) int {
		if a.Priority < b.Priority {
			return -1
		}
		if a.Priority > b.Priority {
			return 1
		}
		return 0
	})
	return specs, reg, nil
}

func parseNonNegativeDecimalInt(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(raw, 10, strconv.IntSize)
	if err != nil || v < 0 || v > int64(math.MaxInt) {
		return 0, false
	}
	return int(v), true
}

// TranslateAccessMode resolves `lfs.<url>.access` against `endpoint` via Git's
// URL matching (`config`), case-folds the mode, maps `"private"` to
// `AccessBasic`, selects `AccessNone` for absent/empty/`"none"`,
// `AccessNegotiate` for `"negotiate"`, and `AccessBasic` for every other
// non-empty value including `"ntlm"` and unknown strings.
func TranslateAccessMode(mc MergedConfig, endpoint string) (lfshttp.AccessMode, error) {
	if endpoint == "" {
		if e, ok := mc.lookupLast("lfs", "", "access", false); ok && !e.Valueless {
			return mapRawAccessMode(e.Value), nil
		}
		return lfshttp.AccessNone, nil
	}
	key := config.MustNewKey("lfs", "", "access")
	entry, found, err := config.LookupURL(mc.AllEntries(), key, endpoint)
	if err != nil {
		// Non-HTTP endpoints (such as `file://` or custom agent schemes) may not
		// normalize as URL-matchable HTTP URLs; fall back to unscoped `lfs.access`.
		if e, ok := mc.lookupLast("lfs", "", "access", false); ok && !e.Valueless {
			return mapRawAccessMode(e.Value), nil
		}
		return lfshttp.AccessNone, nil
	}
	if !found || entry.Valueless {
		return lfshttp.AccessNone, nil
	}
	return mapRawAccessMode(entry.Value), nil
}

func mapRawAccessMode(raw string) lfshttp.AccessMode {
	folded := strings.ToLower(strings.TrimSpace(raw))
	switch folded {
	case "", "none":
		return lfshttp.AccessNone
	case "negotiate":
		return lfshttp.AccessNegotiate
	case "private", "basic":
		return lfshttp.AccessBasic
	default:
		// Any other non-empty value (including `ntlm` and unknown modes) maps to
		// `basic`!
		return lfshttp.AccessBasic
	}
}

// TranslateLocksVerify resolves `lfs.locksverify` and URL-scoped
// `lfs.<url>.locksverify` into `off`, `required`, or `discover`.
func TranslateLocksVerify(mc MergedConfig, endpoint string) (lfs.LocksVerifyMode, error) {
	var entry config.Entry
	found := false
	if endpoint != "" {
		key := config.MustNewKey("lfs", "", "locksverify")
		if matched, ok, err := config.LookupURL(mc.AllEntries(), key, endpoint); err == nil && ok {
			entry = matched
			found = true
		}
	}
	if !found {
		if e, ok := mc.lookupLast("lfs", "", "locksverify", false); ok {
			entry = e
			found = true
		}
	}
	if !found {
		return lfs.LocksVerifyDiscover, nil
	}
	b, ok := config.ParseBool(entry.Value, entry.Valueless)
	if !ok {
		return lfs.LocksVerifyDiscover, nil
	}
	if b {
		return lfs.LocksVerifyRequired, nil
	}
	return lfs.LocksVerifyOff, nil
}

// TranslateSettingsOptions configures [TranslateTransferSettings] using plain
// scalar fields paired with [DefaultTranslateSettingsOptions].
type TranslateSettingsOptions struct {
	Endpoint    string
	CommonDir   string
	Environment host.Environment
	HardBounds  opt.Val[lfshttp.Bounds]
}

// DefaultTranslateSettingsOptions returns zero-valued [TranslateSettingsOptions].
func DefaultTranslateSettingsOptions() TranslateSettingsOptions {
	return TranslateSettingsOptions{}
}

// TranslatedTransferSettings holds the single-source-of-truth resolved typed Go
// adapter, SSH, lock-verification, Kerberos, [lfshttp.Bounds], and
// [ResolvedOptionReport] values produced by [TranslateTransferSettings].
type TranslatedTransferSettings struct {
	BasicTransfersOnly bool
	TusTransfers       bool
	SSHTransfer        lfs.SSHTransferMode
	LocksVerify        lfs.LocksVerifyMode
	Kerberos           host.KerberosSettings
	Bounds             lfshttp.Bounds
	Report             ResolvedOptionReport
}

// TranslateTransferSettings translates `lfs.*` settings into typed Go options
// while honoring independently supplied `opts.HardBounds` ceilings and never
// mutating caller HTTP clients or granting permissions merely by reading
// config.
func TranslateTransferSettings(
	ctx context.Context,
	mc MergedConfig,
	opts TranslateSettingsOptions,
) (TranslatedTransferSettings, error) {
	if ctx == nil {
		panic("config/lfs: nil context.Context in TranslateTransferSettings is misuse")
	}
	hardBounds, hasHardBounds := opts.HardBounds.Get()
	if hasHardBounds {
		if err := lfshttp.ValidateBounds("translate-settings", hardBounds); err != nil {
			return TranslatedTransferSettings{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return TranslatedTransferSettings{}, err
	}

	conc := lookupPositiveIntOrDefault(mc, "lfs", "", "concurrenttransfers", defaultConcurrentTransfers, true)
	maxRetries := lookupPositiveIntOrDefault(mc, "lfs", "transfer", "maxretries", defaultMaxRetries, true)
	tlsSec := lookupPositiveIntOrDefault(mc, "lfs", "", "tlstimeout", defaultTLSTimeoutSeconds, true)
	retryDelaySec := lookupNonNegativeIntOrDefault(mc, "lfs", "transfer", "maxretrydelay", defaultMaxRetryDelaySecs, true)

	basicOnly := lookupBoolDefaultFalse(mc, "lfs", "", "basictransfersonly", true)
	tusEnabled := lookupBoolDefaultFalse(mc, "lfs", "", "tustransfers", true) && !basicOnly
	allowIncomplete := lookupBoolDefaultFalse(mc, "lfs", "", "allowincompletepush", false)
	skipDLErrs := TranslateSkipDownloadErrors(mc, opts.Environment)
	storageRoot := TranslateStorageRoot(mc, opts.CommonDir)

	sshMode, err := translateSSHTransferMode(mc, basicOnly)
	if err != nil {
		return TranslatedTransferSettings{}, err
	}
	accessMode, err := TranslateAccessMode(mc, opts.Endpoint)
	if err != nil {
		return TranslatedTransferSettings{}, err
	}
	locksVerify, err := TranslateLocksVerify(mc, opts.Endpoint)
	if err != nil {
		return TranslatedTransferSettings{}, err
	}

	krb, kErr := host.ResolveKerberosSettings(ctx, opts.Environment)
	if kErr != nil {
		return TranslatedTransferSettings{}, kErr
	}

	bounds := lfshttp.DefaultBounds()
	if hasHardBounds {
		bounds = hardBounds
		if conc < bounds.Concurrency {
			bounds.Concurrency = conc
		}
		if maxRetries < bounds.MaxRetries {
			bounds.MaxRetries = maxRetries
		}
		cfgDelay := time.Duration(retryDelaySec) * time.Second
		if cfgDelay < bounds.MaxRetryDelay {
			bounds.MaxRetryDelay = cfgDelay
		}
		cfgTLS := time.Duration(tlsSec) * time.Second
		if cfgTLS < bounds.TLSTimeout {
			bounds.TLSTimeout = cfgTLS
		}
	} else {
		bounds.Concurrency = conc
		bounds.MaxRetries = maxRetries
		bounds.MaxRetryDelay = time.Duration(retryDelaySec) * time.Second
		bounds.TLSTimeout = time.Duration(tlsSec) * time.Second
	}

	gitProto, emptyGitProto, _ := resolveGitProtocol(mc)
	extPrios := collectExtensionPriorityMap(mc)

	report := NewResolvedOptionReport(
		accessMode,
		storageRoot,
		extPrios,
		gitProto,
		emptyGitProto,
		allowIncomplete,
		skipDLErrs,
	)

	return TranslatedTransferSettings{
		BasicTransfersOnly: basicOnly,
		TusTransfers:       tusEnabled,
		SSHTransfer:        sshMode,
		LocksVerify:        locksVerify,
		Kerberos:           krb,
		Bounds:             bounds,
		Report:             report,
	}, nil
}

func collectExtensionPriorityMap(mc MergedConfig) map[string]int {
	out := make(map[string]int)
	for _, it := range mc.items {
		canon := CanonicalDotKey(it.entry.Key)
		parts := strings.Split(canon, ".")
		if len(parts) != 4 || parts[0] != "lfs" || parts[1] != "extension" || parts[2] == "" {
			continue
		}
		name := parts[2]
		switch parts[3] {
		case "priority":
			if _, exists := out[name]; !exists {
				out[name] = 0
			}
			if !it.entry.Valueless {
				if v, ok := parseNonNegativeDecimalInt(it.entry.Value); ok {
					out[name] = v
				}
			}
		case "clean", "smudge":
			if it.trusted {
				if _, exists := out[name]; !exists {
					out[name] = 0
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func translateSSHTransferMode(mc MergedConfig, basicOnly bool) (lfs.SSHTransferMode, error) {
	if basicOnly {
		return lfs.SSHTransferNever, nil
	}
	e, ok := mc.lookupLast("lfs", "", "sshtransfer", true)
	if !ok || e.Valueless || strings.TrimSpace(e.Value) == "" {
		return lfs.SSHTransferNegotiate, nil
	}
	switch strings.ToLower(strings.TrimSpace(e.Value)) {
	case "negotiate":
		return lfs.SSHTransferNegotiate, nil
	case "always":
		return lfs.SSHTransferAlways, nil
	case "never":
		return lfs.SSHTransferNever, nil
	default:
		return lfs.SSHTransferNegotiate, &InvalidConfigError{
			Key:    "lfs.sshtransfer",
			Value:  lfs.RedactEndpoint(e.Value),
			Origin: e.Origin,
			Reason: "lfs.sshtransfer must be always, never, or negotiate",
		}
	}
}

func lookupBoolDefaultFalse(mc MergedConfig, section, subsection, name string, trustedOnly bool) bool {
	e, ok := mc.lookupLast(section, subsection, name, trustedOnly)
	if !ok {
		return false
	}
	b, valid := config.ParseBool(e.Value, e.Valueless)
	if !valid {
		return false
	}
	return b
}

func lookupPositiveIntOrDefault(mc MergedConfig, section, subsection, name string, def int, trustedOnly bool) int {
	e, ok := mc.lookupLast(section, subsection, name, trustedOnly)
	if !ok || e.Valueless {
		return def
	}
	v, err := config.ParseSigned(strings.TrimSpace(e.Value), 32)
	if err != nil || v < 1 || v > int64(math.MaxInt32) {
		return def
	}
	return int(v)
}

func lookupNonNegativeIntOrDefault(mc MergedConfig, section, subsection, name string, def int, trustedOnly bool) int {
	e, ok := mc.lookupLast(section, subsection, name, trustedOnly)
	if !ok || e.Valueless {
		return def
	}
	v, err := config.ParseSigned(strings.TrimSpace(e.Value), 32)
	if err != nil || v < 0 || v > int64(math.MaxInt32) {
		return def
	}
	return int(v)
}

// NewEnvironmentSPNEGOHostResolver returns an [lfshttp.SPNEGOHostResolver]
// backed by `hostEnv.AddressLookup`.
func NewEnvironmentSPNEGOHostResolver(hostEnv host.Environment) lfshttp.SPNEGOHostResolver {
	return lfshttp.SPNEGOHostResolverFunc(func(ctx context.Context, dest credential.Destination) (string, error) {
		return host.ResolveNegotiateSPNHost(ctx, dest, dest.Hostname(), hostEnv.AddressLookup())
	})
}

// BuildHTTPClientCloneWithTLSTimeout constructs an isolated shallow copy of
// `base` (or a new `*http.Client` when `base == nil`) with an isolated
// `*http.Transport` clone applying `tlsTimeout` WITHOUT mutating `base` or
// `base.Transport`.
func BuildHTTPClientCloneWithTLSTimeout(base *http.Client, tlsTimeout time.Duration) *http.Client {
	var out http.Client
	if base != nil {
		out = *base
	}
	switch tr := out.Transport.(type) {
	case nil:
		if defTr, ok := http.DefaultTransport.(*http.Transport); ok && defTr != nil {
			cloned := defTr.Clone()
			cloned.Proxy = nil
			if tlsTimeout > 0 {
				cloned.TLSHandshakeTimeout = tlsTimeout
			}
			out.Transport = cloned
		} else {
			cloned := &http.Transport{Proxy: nil}
			if tlsTimeout > 0 {
				cloned.TLSHandshakeTimeout = tlsTimeout
			}
			out.Transport = cloned
		}
	case *http.Transport:
		if tlsTimeout > 0 {
			cloned := tr.Clone()
			cloned.TLSHandshakeTimeout = tlsTimeout
			out.Transport = cloned
		}
	}
	return &out
}
