package remote

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/credential"
	hostpkg "github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	credfile "github.com/greatliontech/git-go/stores/credential/file"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	gossh "golang.org/x/crypto/ssh"
)

// TranslatedCredentialConfig holds the URL-scoped `credential.*` settings
// resolved for one destination before `credential.useHttpPath` strips
// HTTP/HTTPS paths.
type TranslatedCredentialConfig struct {
	Helpers     []string
	Username    string
	HasUsername bool
	UseHTTPPath bool
}

type partialCredentialURL struct {
	protocol string
	host     string
	path     string
	username string
}

func parsePartialCredentialURL(raw string) (partialCredentialURL, bool) {
	if raw == "" || strings.ContainsAny(raw, "\x00\n\r") {
		return partialCredentialURL{}, false
	}
	var out partialCredentialURL
	cp := raw
	hasScheme := false
	if idx := strings.Index(raw, "://"); idx >= 0 {
		if idx == 0 {
			return partialCredentialURL{}, false
		}
		out.protocol = strings.ToLower(raw[:idx])
		cp = raw[idx+3:]
		hasScheme = true
	}
	slashIdx := strings.IndexAny(cp, "/?#")
	authHost := cp
	rest := ""
	if slashIdx >= 0 {
		authHost = cp[:slashIdx]
		rest = cp[slashIdx:]
	}
	atIdx := strings.IndexByte(authHost, '@')
	colonIdx := strings.IndexByte(authHost, ':')
	var rawHost string
	if atIdx < 0 {
		rawHost = authHost
	} else if colonIdx < 0 || atIdx <= colonIdx {
		uDec, ok := decodePercentSimple(authHost[:atIdx])
		if !ok {
			return partialCredentialURL{}, false
		}
		out.username = uDec
		rawHost = authHost[atIdx+1:]
	} else {
		uDec, ok1 := decodePercentSimple(authHost[:colonIdx])
		if !ok1 {
			return partialCredentialURL{}, false
		}
		out.username = uDec
		rawHost = authHost[atIdx+1:]
	}
	hDec, ok := decodePercentSimple(rawHost)
	if !ok {
		return partialCredentialURL{}, false
	}
	// In partial URL matching, an empty host in `https://` or `cert:///path` leaves host unset.
	if hDec != "" || !hasScheme {
		out.host = strings.ToLower(hDec)
	}
	rest = strings.TrimLeft(rest, "/")
	if rest != "" {
		pDec, pOK := decodePercentSimple(rest)
		if !pOK {
			return partialCredentialURL{}, false
		}
		for len(pDec) > 1 && strings.HasSuffix(pDec, "/") {
			pDec = pDec[:len(pDec)-1]
		}
		out.path = pDec
	}
	return out, true
}

func decodePercentSimple(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return "", false
		}
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := hexNib(s[i+1])
			lo, ok2 := hexNib(s[i+2])
			if ok1 && ok2 {
				v := (hi << 4) | lo
				if v == 0 || v == '\n' {
					return "", false
				}
				b.WriteByte(v)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String(), true
}

func hexNib(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func matchPartialCredentialURL(sub string, protocol, wireHost, path, explicitUser string) bool {
	want, ok := parsePartialCredentialURL(sub)
	if !ok {
		return false
	}
	if want.protocol != "" && !strings.EqualFold(want.protocol, protocol) {
		return false
	}
	if want.host != "" && !strings.EqualFold(want.host, wireHost) {
		return false
	}
	if want.path != "" && want.path != path {
		return false
	}
	if want.username != "" && want.username != explicitUser {
		return false
	}
	return true
}

// TranslateCredentialConfig resolves `credential.helper`,
// `credential.username`, and `credential.useHttpPath` (along with URL-scoped
// `credential.<url>.*` entries in configuration order, where an empty `helper =
// ""` resets earlier helpers and explicit URL usernames take precedence ahead
// of `credential.username`) BEFORE `useHttpPath` strips HTTP/HTTPS paths.
func TranslateCredentialConfig(
	view *config.View,
	dest credential.Destination,
	explicitURLUsername string,
	events transport.EventSink,
) (TranslatedCredentialConfig, error) {
	var out TranslatedCredentialConfig
	if explicitURLUsername != "" {
		out.Username = explicitURLUsername
		out.HasUsername = true
	}
	if view == nil || dest.IsZero() {
		return out, nil
	}

	protocol := dest.Scheme()
	wireHost := dest.HelperHost()
	reqPath := dest.Path()

	// Build normalized target URL for standard RFC 3986 URL pattern matching when host is non-empty.
	var normTarget urlpolicy.NormalizedURL
	hasNormTarget := false
	if wireHost != "" {
		built := url.URL{
			Scheme: protocol,
			Host:   wireHost,
		}
		if explicitURLUsername != "" {
			built.User = url.User(explicitURLUsername)
		}
		if reqPath != "" {
			built.Path = "/" + strings.TrimLeft(reqPath, "/")
		}
		if nt, err := config.NormalizeURL(built.String()); err == nil {
			normTarget = nt
			hasNormTarget = true
		}
	}

	entries, _ := view.Entries()
	for _, entry := range entries {
		if entry.Key.Section() != "credential" {
			continue
		}
		keyStr := entry.Key.String()
		if entry.Key.HasSubsection() {
			sub := entry.Key.Subsection()
			matched := false
			if hasNormTarget {
				if pat, pErr := config.NormalizeURLPattern(sub); pErr == nil {
					_, matched = config.MatchURL(normTarget, pat)
				} else {
					matched = matchPartialCredentialURL(sub, protocol, wireHost, reqPath, out.Username)
				}
			} else {
				matched = matchPartialCredentialURL(sub, protocol, wireHost, reqPath, out.Username)
			}
			if !matched {
				if _, ok := parsePartialCredentialURL(sub); !ok {
					emitNotice(events, "credential", fmt.Sprintf("warning: skipping invalid credential pattern %q\n", urlpolicy.RedactURL(sub)))
				}
				continue
			}
		}

		switch entry.Key.Name() {
		case "helper":
			if entry.Valueless {
				return TranslatedCredentialConfig{}, &InvalidConfigError{
					Key:    keyStr,
					Origin: entry.Origin,
					Reason: "credential.helper requires a value",
				}
			}
			val, err := entry.StringValue()
			if err != nil {
				return TranslatedCredentialConfig{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
			}
			if val == "" {
				out.Helpers = nil
			} else {
				out.Helpers = append(out.Helpers, val)
			}

		case "username":
			val, err := entry.StringValue()
			if err != nil {
				return TranslatedCredentialConfig{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
			}
			if explicitURLUsername == "" {
				out.Username = val
				out.HasUsername = true
			}

		case "usehttppath":
			b, err := entry.Bool()
			if err != nil {
				return TranslatedCredentialConfig{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
			}
			out.UseHTTPPath = b
		}
	}

	return out, nil
}

// HelperProcessOptions configures external Git credential-helper execution via
// [NewConfiguredHelperSource] paired with [DefaultHelperProcessOptions].
type HelperProcessOptions struct {
	ShellPath  string
	WorkingDir string
	Env        []string
	Origin     config.Origin
	Authorizer hostpkg.ProgramAuthorizer
	Streamer   hostpkg.ProgramStreamer
	Source     credential.HelperSourceOptions
	Events     transport.EventSink
}

// DefaultHelperProcessOptions returns standard [HelperProcessOptions] with
// capability announcements enabled and [credential.DefaultHelperLimits].
func DefaultHelperProcessOptions() HelperProcessOptions {
	return HelperProcessOptions{
		Source: credential.DefaultHelperSourceOptions(),
	}
}

type configuredCredentialSource struct {
	view   *config.View
	proc   HelperProcessOptions
	events transport.EventSink
}

func (s *configuredCredentialSource) Name() string {
	return cmp.Or(s.proc.Source.Name, "git-helper")
}

func (s *configuredCredentialSource) Get(ctx context.Context, req credential.Request) (credential.Credential, bool, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in configuredCredentialSource.Get is misuse")
	}
	if err := req.Validate(); err != nil {
		return credential.Credential{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return credential.Credential{}, false, err
	}
	cfg, err := TranslateCredentialConfig(s.view, req.Destination, req.Username, s.events)
	if err != nil {
		return credential.Credential{}, false, err
	}
	if len(cfg.Helpers) == 0 {
		return credential.Credential{}, false, nil
	}
	effectiveReq := req
	if effectiveReq.Username == "" && cfg.HasUsername {
		effectiveReq.Username = cfg.Username
	}
	effectiveReq.UseHTTPPath = req.UseHTTPPath || cfg.UseHTTPPath

	hs, err := buildHelperSourceForSpecs(cfg.Helpers, s.proc)
	if err != nil {
		return credential.Credential{}, false, err
	}
	return hs.Get(ctx, effectiveReq)
}

func (s *configuredCredentialSource) ReportOutcome(ctx context.Context, out credential.Outcome) error {
	if ctx == nil {
		panic("config/remote: nil context.Context in configuredCredentialSource.ReportOutcome is misuse")
	}
	if err := out.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dest := out.Destination
	if dest.IsZero() {
		dest = out.Credential.Destination()
	}
	cfg, err := TranslateCredentialConfig(s.view, dest, out.Credential.Username(), s.events)
	if err != nil {
		return err
	}
	if len(cfg.Helpers) == 0 {
		return nil
	}
	effectiveOut := out
	effectiveOut.UseHTTPPath = out.UseHTTPPath || cfg.UseHTTPPath
	hs, err := buildHelperSourceForSpecs(cfg.Helpers, s.proc)
	if err != nil {
		return err
	}
	return hs.ReportOutcome(ctx, effectiveOut)
}

func buildHelperSourceForSpecs(specs []string, opts HelperProcessOptions) (*credential.HelperSource, error) {
	perm := credential.ProgramPermissionCheckerFunc(func(ctx context.Context, helperSpec string, _ string) error {
		cmdLine, err := credential.FormatHelperCommand(helperSpec, credential.HelperOpGet)
		if err != nil {
			return err
		}
		prog, args := hostpkg.PrepareShellCommand(opts.ShellPath, cmdLine)
		req := hostpkg.ProgramRequest{
			Program:    prog,
			Role:       hostpkg.RoleCredentialHelper,
			Args:       args,
			WorkingDir: opts.WorkingDir,
			Env:        slices.Clone(opts.Env),
			Origin:     opts.Origin,
		}
		hasStreamer := opts.Streamer != nil
		if fn, ok := opts.Streamer.(hostpkg.ProgramStreamerFunc); ok && fn == nil {
			hasStreamer = false
		}
		if err := hostpkg.AuthorizeProgram(ctx, req, opts.Authorizer, hasStreamer); err != nil {
			if errors.Is(err, hostpkg.ErrProgramRefused) {
				return newDualProgramRefusedErrorWithCause(helperSpec, req, err)
			}
			if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				return err
			}
			return &helperAuthorizerFailedError{cause: err}
		}
		return nil
	})

	runner := credential.HelperRunnerFunc(func(ctx context.Context, inv credential.HelperInvocation) ([]byte, error) {
		prog, args := hostpkg.PrepareShellCommand(opts.ShellPath, inv.Command)
		runCtx := ctx
		var cancel context.CancelFunc
		if inv.IdleTimeout > 0 {
			runCtx, cancel = context.WithTimeout(ctx, inv.IdleTimeout)
			defer cancel()
		}
		pReq := hostpkg.ProgramRequest{
			Program:    prog,
			Role:       hostpkg.RoleCredentialHelper,
			Args:       args,
			WorkingDir: opts.WorkingDir,
			Env:        slices.Clone(opts.Env),
			Origin:     opts.Origin,
		}
		if opts.Streamer == nil {
			return nil, newDualProgramRefusedError(inv.Spec, pReq)
		}
		if fn, ok := opts.Streamer.(hostpkg.ProgramStreamerFunc); ok && fn == nil {
			return nil, newDualProgramRefusedError(inv.Spec, pReq)
		}
		startedAt := time.Now()
		idleTimeoutErr := func(cause error) error {
			phase := credential.PhaseGet
			switch inv.Operation {
			case credential.HelperOpStore:
				phase = credential.PhaseApprove
			case credential.HelperOpErase:
				phase = credential.PhaseReject
			}
			limitMS := max(int64(1), inv.IdleTimeout.Milliseconds())
			observedMS := max(limitMS, time.Since(startedAt).Milliseconds())
			if cause != nil && (errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, context.Canceled)) {
				// Do not expose internal idle-timeout context sentinels via Unwrap when
				// the caller's own ctx remains active.
				cause = nil
			}
			return &credential.SourceFailedError{
				Phase:     phase,
				Source:    inv.Spec,
				LimitName: "idle",
				Limit:     limitMS,
				Observed:  observedMS,
				Reason:    fmt.Sprintf("credential helper timed out after %s", inv.IdleTimeout),
				Cause:     cause,
			}
		}
		rp, sErr := opts.Streamer.StartProgram(runCtx, pReq)
		if sErr != nil {
			if runCtx.Err() != nil && ctx.Err() == nil {
				return nil, idleTimeoutErr(sErr)
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(sErr, hostpkg.ErrProgramRefused) {
				return nil, newDualProgramRefusedErrorWithCause(inv.Spec, pReq, sErr)
			}
			return nil, sErr
		}
		defer func() { _ = rp.Close() }()
		copyErrCh := make(chan error, 1)
		go func() {
			in := rp.Stdin()
			if in == nil {
				copyErrCh <- nil
				return
			}
			var wErr error
			if len(inv.Input) > 0 {
				// Static or one-liner credential helpers may emit credentials and exit
				// without reading stdin; ignore broken-pipe write errors so stdout and
				// the subprocess exit status determine helper success or failure.
				if _, err := in.Write(inv.Input); err != nil && !fsio.IsBrokenPipe(err) {
					wErr = err
				}
			}
			if cErr := in.Close(); cErr != nil && !fsio.IsBrokenPipe(cErr) && wErr == nil {
				wErr = cErr
			}
			copyErrCh <- wErr
		}()
		var stdout []byte
		var rErr error
		if out := rp.Stdout(); out != nil {
			if inv.WantOutput {
				maxRead := opts.Source.Limits.MaxBytes
				if maxRead > 0 {
					stdout, rErr = io.ReadAll(io.LimitReader(out, maxRead+1))
				} else {
					stdout, rErr = io.ReadAll(out)
				}
			} else {
				_, _ = io.Copy(io.Discard, out)
			}
			_ = out.Close()
		}
		if rErr != nil {
			_ = rp.Close()
		}
		inErr := <-copyErrCh
		if inErr != nil {
			if runCtx.Err() != nil && ctx.Err() == nil {
				return nil, idleTimeoutErr(inErr)
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		exitCode, waitErr := rp.Wait()
		if rawStderr := rp.Stderr(); len(rawStderr) > 0 {
			emitRedactedProgramStderr(opts.Events, "credential-helper", rawStderr)
		}
		if runCtx.Err() != nil && ctx.Err() == nil {
			return nil, idleTimeoutErr(cmp.Or(waitErr, inErr))
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if rErr != nil {
			return nil, rErr
		}
		if waitErr != nil || exitCode != 0 || inErr != nil {
			if waitErr == nil && exitCode == 0 && inErr != nil {
				return nil, inErr
			}
			return nil, fmt.Errorf("credential helper exited with status %d", exitCode)
		}
		return stdout, nil
	})

	return credential.NewHelperSource(specs, perm, runner, opts.Source)
}

func emitRedactedProgramStderr(events transport.EventSink, phase string, raw []byte) {
	if events == nil || len(raw) == 0 {
		return
	}
	if fn, ok := events.(transport.EventSinkFunc); ok && fn == nil {
		return
	}
	redacted := credential.RedactText(urlpolicy.RedactInlineURLs(string(raw)))
	events.OnEvent(transport.Event{
		Kind:    transport.EventProgramMessage,
		Carrier: phase,
		Phase:   phase,
		Message: []byte(redacted),
	})
}

type helperAuthorizerFailedError struct {
	cause error
}

func (e *helperAuthorizerFailedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.cause == nil {
		return credential.ErrSourceFailed.Error()
	}
	return credential.RedactText(e.cause.Error())
}

func (e *helperAuthorizerFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *helperAuthorizerFailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == credential.ErrSourceFailed
}

type dualProgramRefusedError struct {
	credErr *credential.ProgramRefusedError
	hostErr *hostpkg.ProgramRefusedError
	cause   error
}

func newDualProgramRefusedError(helperSpec string, req hostpkg.ProgramRequest) error {
	return newDualProgramRefusedErrorWithCause(helperSpec, req, nil)
}

func newDualProgramRefusedErrorWithCause(helperSpec string, req hostpkg.ProgramRequest, cause error) error {
	var hostRef *hostpkg.ProgramRefusedError
	if !errors.As(cause, &hostRef) || hostRef == nil {
		hostRef = &hostpkg.ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Origin:  req.Origin,
		}
	}
	reason := "credential helper execution denied by policy"
	if cause != nil {
		reason = credential.RedactText(cause.Error())
	}
	return &dualProgramRefusedError{
		credErr: &credential.ProgramRefusedError{
			Helper: credential.RedactText(helperSpec),
			Role:   string(hostpkg.RoleCredentialHelper),
			Reason: reason,
		},
		hostErr: hostRef,
		cause:   cause,
	}
}

func (e *dualProgramRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return e.credErr.Error()
}

func (e *dualProgramRefusedError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.cause != nil && e.cause != e.hostErr {
		return []error{e.credErr, e.hostErr, e.cause}
	}
	return []error{e.credErr, e.hostErr}
}

func (e *dualProgramRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return errors.Is(e.credErr, target) ||
		errors.Is(e.hostErr, target) ||
		target == transport.ErrProgramRefused
}

func (e *dualProgramRefusedError) As(target any) bool {
	if e == nil {
		return false
	}
	if p, ok := target.(**credential.ProgramRefusedError); ok && p != nil {
		*p = e.credErr
		return true
	}
	if p, ok := target.(**hostpkg.ProgramRefusedError); ok && p != nil {
		*p = e.hostErr
		return true
	}
	return false
}

func (e *dualProgramRefusedError) IsProgramRefusal() bool {
	return e != nil
}

// NewConfiguredHelperSource constructs a destination-aware [credential.Source]
// that resolves `credential.helper` and URL-matched `credential.<url>.helper`
// entries per request destination and executes them under `opts.Authorizer` and
// `opts.Streamer`.
func NewConfiguredHelperSource(view *config.View, opts HelperProcessOptions) (credential.Source, error) {
	if opts.Source.Limits.MaxBytes < 0 || opts.Source.Limits.MaxRecords < 0 || opts.Source.Limits.MaxCalls < 0 || opts.Source.Limits.IdleBound < 0 {
		return nil, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "Limits",
			Reason: "negative HelperLimits bound",
		}
	}
	return &configuredCredentialSource{
		view:   view,
		proc:   opts,
		events: opts.Events,
	}, nil
}

// ResolveCredentialStorePaths resolves the `.git-credentials` store file list
// from `explicitFile` when non-empty (replacing defaults), or from `e` as
// `~/.git-credentials` followed by `$XDG_CONFIG_HOME/git/credentials` (or
// `~/.config/git/credentials` when `XDG_CONFIG_HOME` is unset or empty).
func ResolveCredentialStorePaths(e hostpkg.Environment, explicitFile string) []string {
	if explicitFile != "" {
		return []string{filepath.Clean(explicitFile)}
	}
	var paths []string
	home, hasHome := e.HomeDir()
	if hasHome && home != "" {
		paths = append(paths, filepath.Join(home, ".git-credentials"))
	}
	if xdg := e.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		paths = append(paths, filepath.Join(xdg, "git", "credentials"))
	} else if hasHome && home != "" {
		paths = append(paths, filepath.Join(home, ".config", "git", "credentials"))
	}
	return paths
}

// TranslateCredentialStoreOptions resolves `credentialStore.lockTimeoutMS` from
// view (`1000` default, `0` no wait, `-1` unbounded wait, `< -1` invalid
// configuration) into [credfile.Options].
func TranslateCredentialStoreOptions(view *config.View) (credfile.Options, error) {
	opts := credfile.DefaultOptions()
	if view == nil {
		return opts, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("credentialStore", "", "lockTimeoutMS"), config.SelectAllValues())
	if err != nil {
		return credfile.Options{}, err
	}
	if !ok {
		return opts, nil
	}
	ms, mErr := entry.Int64()
	if mErr != nil {
		return credfile.Options{}, wrapConversionErr(entry.Key.String(), entry.Value, entry.Origin, mErr.Error(), mErr)
	}
	switch {
	case ms == -1:
		opts.LockTimeout = 0
		opts.UnboundedWait = true
	case ms == 0:
		opts.LockTimeout = 0
		opts.UnboundedWait = false
	case ms > 0:
		opts.LockTimeout = time.Duration(ms) * time.Millisecond
		opts.UnboundedWait = false
	default:
		return credfile.Options{}, &InvalidConfigError{
			Key:    entry.Key.String(),
			Value:  entry.Value,
			Origin: entry.Origin,
			Reason: fmt.Sprintf("invalid credentialStore.lockTimeoutMS %d (want -1 or >= 0)", ms),
		}
	}
	return opts, nil
}

// OpenCredentialFileStore resolves `.git-credentials` paths from `(e,
// explicitFile)` and `credentialStore.lockTimeoutMS` from `view`, opening a
// [*credfile.Store].
func OpenCredentialFileStore(view *config.View, e hostpkg.Environment, explicitFile string) (*credfile.Store, error) {
	storeOpts, err := TranslateCredentialStoreOptions(view)
	if err != nil {
		return nil, err
	}
	paths := ResolveCredentialStorePaths(e, explicitFile)
	if len(paths) == 0 {
		return nil, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "paths",
			Reason: "no home or XDG directory configured for credential store",
		}
	}
	return credfile.OpenAll(context.Background(), paths, storeOpts)
}

// LoadTLSClientCertificate loads a TLS client certificate and private key under
// the configured certificate/key encoding and passphrase rules:
//   - `certType`: `"PEM"` (default when empty), `"DER"`, or `"P12"` (fails as
//     [credential.ErrInvalidCredential] before contact because the Go TLS
//     implementation does not load PKCS#12 containers).
//   - `keyType`: `"PEM"` (default when empty), `"DER"`, or `"ENG"` (fails as
//     [credential.ErrInvalidCredential] before contact because OpenSSL engines
//     are unsupported).
//   - When the private key is encrypted: if `passwordProtected` is false, fails
//     immediately as [credential.ErrInvalidCredential] without prompting; if
//     `passwordProtected` is true, queries `passphraseSources` once with
//     `scheme="cert"`, empty host and username, and `path=certPath`.
func LoadTLSClientCertificate(
	ctx context.Context,
	certPath string,
	keyPath string,
	certType credential.CertEncoding,
	keyType credential.KeyEncoding,
	passwordProtected bool,
	passphraseSources []credential.Source,
	now time.Time,
) (tls.Certificate, credential.ClientCertificate, error) {
	return LoadTLSClientCertificateWithHostFiles(ctx, certPath, keyPath, certType, keyType, passwordProtected, passphraseSources, now, file.NewHostFileReader(file.AllowAnyPath()))
}

// LoadTLSClientCertificateWithHostFiles loads a TLS client certificate and
// private key via hostFiles (failing when hostFiles is nil).
func LoadTLSClientCertificateWithHostFiles(
	ctx context.Context,
	certPath string,
	keyPath string,
	certType credential.CertEncoding,
	keyType credential.KeyEncoding,
	passwordProtected bool,
	passphraseSources []credential.Source,
	now time.Time,
	hostFiles config.HostFileReader,
) (tls.Certificate, credential.ClientCertificate, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in LoadTLSClientCertificate is misuse")
	}
	if keyPath == "" {
		keyPath = certPath
	}
	effCertType := cmp.Or(certType, credential.CertPEM)
	effKeyType := cmp.Or(keyType, credential.KeyPEM)
	if !effCertType.Valid() {
		return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "sslCertType",
			Reason: fmt.Sprintf("unsupported TLS certificate type %q", effCertType),
		}
	}
	if !effKeyType.Valid() {
		return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "sslKeyType",
			Reason: fmt.Sprintf("unsupported TLS key type %q", effKeyType),
		}
	}
	if effCertType == credential.CertP12 {
		return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "sslCertType",
			Reason: "P12 client certificate encoding is not supported by the TLS implementation",
		}
	}
	if effKeyType == credential.KeyENG {
		return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "sslKeyType",
			Reason: "ENG private key encoding is not supported by the TLS implementation",
		}
	}
	if err := ctx.Err(); err != nil {
		return tls.Certificate{}, credential.ClientCertificate{}, err
	}

	certBytes, certFound, err := readRemoteHostFile(ctx, hostFiles, "LoadTLSClientCertificate", certPath)
	if err != nil || !certFound {
		return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "sslCert",
			Reason: fmt.Sprintf("failed reading TLS client certificate %q", certPath),
		}
	}
	keyBytes, keyFound, err := readRemoteHostFile(ctx, hostFiles, "LoadTLSClientCertificate", keyPath)
	if err != nil || !keyFound {
		return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "sslKey",
			Reason: fmt.Sprintf("failed reading TLS client private key %q", keyPath),
		}
	}

	var certChain [][]byte
	switch effCertType {
	case credential.CertPEM:
		rest := certBytes
		for {
			var blk *pem.Block
			blk, rest = pem.Decode(rest)
			if blk == nil {
				break
			}
			if blk.Type == "CERTIFICATE" {
				certChain = append(certChain, blk.Bytes)
			}
		}
		if len(certChain) == 0 {
			return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
				Phase:  credential.PhaseValidate,
				Field:  "sslCert",
				Reason: "no PEM CERTIFICATE block found in client certificate file",
			}
		}
	case credential.CertDER:
		parsed, pErr := x509.ParseCertificate(certBytes)
		if pErr != nil {
			return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
				Phase:  credential.PhaseValidate,
				Field:  "sslCert",
				Reason: "invalid DER client certificate",
			}
		}
		certChain = [][]byte{parsed.Raw}
	}

	var signer crypto.Signer
	switch effKeyType {
	case credential.KeyDER:
		k, pErr := parseDERPrivateKey(keyBytes)
		if pErr != nil {
			return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
				Phase:  credential.PhaseValidate,
				Field:  "sslKey",
				Reason: "invalid DER private key",
			}
		}
		signer = k

	case credential.KeyPEM:
		encrypted := isEncryptedPEMKey(keyBytes)
		if encrypted {
			if !passwordProtected {
				return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
					Phase:  credential.PhaseValidate,
					Field:  "sslKey",
					Reason: "encrypted TLS private key requires sslCertPasswordProtected",
				}
			}
			pass, pErr := lookupCertPassphrase(ctx, certPath, passphraseSources, now)
			if pErr != nil {
				return tls.Certificate{}, credential.ClientCertificate{}, pErr
			}
			rawKey, kErr := gossh.ParseRawPrivateKeyWithPassphrase(keyBytes, []byte(pass))
			if kErr != nil {
				return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
					Phase:  credential.PhaseGet,
					Field:  "sslKey",
					Reason: "failed to decrypt TLS private key with supplied passphrase",
				}
			}
			cs, ok := rawKey.(crypto.Signer)
			if !ok {
				return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
					Phase:  credential.PhaseGet,
					Field:  "sslKey",
					Reason: "decrypted TLS private key does not implement crypto.Signer",
				}
			}
			signer = cs
		} else {
			pair, kErr := tls.X509KeyPair(encodePEMCerts(certChain), keyBytes)
			if kErr != nil {
				return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
					Phase:  credential.PhaseValidate,
					Field:  "sslKey",
					Reason: "invalid PEM client certificate or private key",
				}
			}
			cs, ok := pair.PrivateKey.(crypto.Signer)
			if !ok {
				return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
					Phase:  credential.PhaseValidate,
					Field:  "sslKey",
					Reason: "TLS private key does not implement crypto.Signer",
				}
			}
			return pair, credential.ClientCertificate{
				CertificateChain: certChain,
				PrivateKey:       cs,
				CertEncoding:     effCertType,
				KeyEncoding:      effKeyType,
			}, nil
		}
	}

	leaf, lErr := x509.ParseCertificate(certChain[0])
	if lErr != nil {
		return tls.Certificate{}, credential.ClientCertificate{}, &credential.InvalidCredentialError{
			Phase:  credential.PhaseValidate,
			Field:  "sslCert",
			Reason: "invalid leaf X.509 certificate",
		}
	}
	tlsCert := tls.Certificate{
		Certificate: certChain,
		PrivateKey:  signer,
		Leaf:        leaf,
	}
	credCert := credential.ClientCertificate{
		CertificateChain: certChain,
		PrivateKey:       signer,
		CertEncoding:     effCertType,
		KeyEncoding:      effKeyType,
	}
	return tlsCert, credCert, nil
}

func encodePEMCerts(derChain [][]byte) []byte {
	var buf bytes.Buffer
	for _, der := range derChain {
		_ = pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	return buf.Bytes()
}

func parseDERPrivateKey(der []byte) (crypto.Signer, error) {
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if cs, ok := k.(crypto.Signer); ok {
			return cs, nil
		}
	}
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	if k, err := x509.ParseECPrivateKey(der); err == nil {
		return k, nil
	}
	return nil, errors.New("unrecognized DER private key")
}

func isEncryptedPEMKey(pemBytes []byte) bool {
	rest := pemBytes
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if blk.Type == "ENCRYPTED PRIVATE KEY" {
			return true
		}
		if strings.Contains(blk.Headers["Proc-Type"], "ENCRYPTED") || blk.Headers["DEK-Info"] != "" {
			return true
		}
		if blk.Type == "OPENSSH PRIVATE KEY" {
			_, err := gossh.ParseRawPrivateKey(pem.EncodeToMemory(blk))
			var pmErr *gossh.PassphraseMissingError
			if errors.As(err, &pmErr) {
				return true
			}
		}
	}
	return false
}

func lookupCertPassphrase(
	ctx context.Context,
	certPath string,
	sources []credential.Source,
	now time.Time,
) (string, error) {
	cleanPath := strings.TrimLeft(filepath.ToSlash(certPath), "/")
	if cleanPath == "" {
		cleanPath = "cert"
	}
	dest, err := credential.NewDestination("cert", "", cleanPath)
	if err != nil {
		return "", err
	}
	req := credential.Request{
		Destination: dest,
		UseHTTPPath: true,
		Now:         now,
	}
	for _, src := range sources {
		if src == nil {
			continue
		}
		cred, ok, gErr := src.Get(ctx, req)
		if gErr != nil {
			return "", gErr
		}
		if !ok {
			continue
		}
		if cred.Password() != "" {
			return cred.Password(), nil
		}
	}
	return "", &credential.NoCredentialError{
		Destination: dest,
		Phase:       credential.PhaseGet,
		Reason:      "no passphrase supplied for encrypted TLS client certificate key",
	}
}

func sshAuthDestination(req tssh.AuthRequest) credential.Destination {
	port := req.Port
	if port <= 0 {
		if req.Address.HasPort() {
			port = req.Address.Port()
		} else {
			port = tssh.DefaultPort
		}
	}
	if req.Host != "" {
		if d, dErr := credential.NewDestination("ssh", net.JoinHostPort(req.Host, strconv.Itoa(port)), req.Address.Path()); dErr == nil {
			return d
		}
	}
	return credential.Destination{}
}

func lookupSSHKeyPassphrase(
	ctx context.Context,
	keyPath string,
	sshDest credential.Destination,
	source credential.Source,
	now time.Time,
) (string, error) {
	cleanPath := strings.TrimLeft(filepath.ToSlash(keyPath), "/")
	if cleanPath == "" {
		cleanPath = "cert"
	}
	certDest, err := credential.NewDestination("cert", "", cleanPath)
	if err != nil {
		return "", &credential.InvalidCredentialError{
			Destination: sshDest,
			Phase:       credential.PhaseGet,
			Source:      "ssh-keyfile",
			Field:       "sshKey",
			Reason:      fmt.Sprintf("invalid SSH key file path %q", filepath.Base(keyPath)),
		}
	}
	if source != nil {
		cred, ok, gErr := source.Get(ctx, credential.Request{
			Destination: certDest,
			UseHTTPPath: true,
			Now:         now,
		})
		if gErr != nil {
			return "", gErr
		}
		if ok && cred.Password() != "" {
			return cred.Password(), nil
		}
	}
	return "", &credential.NoCredentialError{
		Destination: sshDest,
		Phase:       credential.PhaseGet,
		Source:      "ssh-keyfile",
		Reason:      fmt.Sprintf("no passphrase supplied for encrypted SSH private key %q", filepath.Base(keyPath)),
	}
}

// SSHKeyFileOptions configures [NewSSHKeyFilesAuthProvider] over explicit key
// file paths, an optional passphrase [credential.Source], and optional SSH
// agent chaining using plain scalar fields paired with
// [DefaultSSHKeyFileOptions] without exposing raw private-key bytes in results,
// diagnostics, or events.
type SSHKeyFileOptions struct {
	KeyFiles         []string
	PassphraseSource credential.Source
	HostFiles        config.HostFileReader
	UseAgent         bool
	AgentOptions     tssh.AgentAuthOptions
	Now              time.Time
}

// DefaultSSHKeyFileOptions returns standard [SSHKeyFileOptions] with host-file
// reading enabled via [file.AllowAnyPath].
func DefaultSSHKeyFileOptions() SSHKeyFileOptions {
	return SSHKeyFileOptions{
		HostFiles: file.NewHostFileReader(file.AllowAnyPath()),
	}
}

// NewSSHKeyFilesAuthProvider returns a [tssh.AuthProvider] loading signers from
// `opts.KeyFiles` (using `opts.PassphraseSource` when a key file is encrypted)
// and optionally merging `opts.AgentOptions` signers into one deduplicated
// `publickey` authentication method when `opts.UseAgent` is true.
func NewSSHKeyFilesAuthProvider(opts SSHKeyFileOptions) tssh.AuthProvider {
	keyPaths := slices.Clone(opts.KeyFiles)
	hostFiles := opts.HostFiles
	return tssh.AuthProviderFunc(func(ctx context.Context, req tssh.AuthRequest) ([]gossh.AuthMethod, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dest := sshAuthDestination(req)
		var signers []gossh.Signer
		seenKeys := make(map[string]struct{}, len(keyPaths))
		appendSigner := func(sg gossh.Signer) {
			if sg == nil || sg.PublicKey() == nil {
				return
			}
			enc := string(sg.PublicKey().Marshal())
			if _, exists := seenKeys[enc]; exists {
				return
			}
			seenKeys[enc] = struct{}{}
			signers = append(signers, sg)
		}

		for _, kp := range keyPaths {
			rawSrc, found, rErr := readRemoteHostFile(ctx, hostFiles, "NewSSHKeyFilesAuthProvider", kp)
			if rErr != nil || !found {
				clear(rawSrc)
				if rErr != nil && ctx.Err() != nil && (errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded)) {
					return nil, ctx.Err()
				}
				return nil, &credential.SourceFailedError{
					Destination: dest,
					Phase:       credential.PhaseGet,
					Source:      "ssh-keyfile",
					Reason:      fmt.Sprintf("failed reading SSH key file %q", filepath.Base(kp)),
				}
			}
			sg, pErr := gossh.ParsePrivateKey(rawSrc)
			if pErr != nil {
				var pmErr *gossh.PassphraseMissingError
				if errors.As(pErr, &pmErr) {
					if opts.PassphraseSource == nil {
						clear(rawSrc)
						return nil, &credential.InvalidCredentialError{
							Destination: dest,
							Phase:       credential.PhaseGet,
							Source:      "ssh-keyfile",
							Field:       "sshKey",
							Reason:      fmt.Sprintf("encrypted SSH private key %q requires a passphrase source", filepath.Base(kp)),
						}
					}
					pass, lErr := lookupSSHKeyPassphrase(ctx, kp, dest, opts.PassphraseSource, opts.Now)
					if lErr != nil {
						clear(rawSrc)
						return nil, lErr
					}
					passBytes := []byte(pass)
					sg, pErr = gossh.ParsePrivateKeyWithPassphrase(rawSrc, passBytes)
					clear(passBytes)
				}
			}
			// Zero raw key buffer immediately after parsing so private key bytes do not linger.
			clear(rawSrc)
			if pErr != nil {
				return nil, &credential.InvalidCredentialError{
					Destination: dest,
					Phase:       credential.PhaseGet,
					Source:      "ssh-keyfile",
					Field:       "sshKey",
					Reason:      fmt.Sprintf("invalid SSH private key %q or passphrase", filepath.Base(kp)),
				}
			}
			appendSigner(sg)
		}

		if opts.UseAgent {
			agSigners, aErr := tssh.AgentSigners(ctx, opts.AgentOptions)
			if aErr != nil {
				if ctx.Err() != nil && (errors.Is(aErr, context.Canceled) || errors.Is(aErr, context.DeadlineExceeded)) {
					return nil, ctx.Err()
				}
				if len(signers) == 0 {
					return nil, aErr
				}
			} else {
				for _, sg := range agSigners {
					appendSigner(sg)
				}
				if len(signers) == 0 {
					return nil, &tssh.AgentError{Op: "list", Reason: "ssh agent holds no identities"}
				}
			}
		}
		if len(signers) == 0 {
			return nil, &credential.NoCredentialError{
				Destination: dest,
				Phase:       credential.PhaseGet,
				Source:      "ssh-keyfile",
				Reason:      "no SSH private keys or agent identities configured",
			}
		}
		return tssh.PublicKeyAuth(signers...).AuthMethods(ctx, req)
	})
}

// DefaultWindowsOpenSSHAgentPipe is the standard Windows named-pipe endpoint
// used by the native Windows OpenSSH authentication agent when `SSH_AUTH_SOCK`
// is unset.
const DefaultWindowsOpenSSHAgentPipe = `\\.\pipe\openssh-ssh-agent`

func isNetTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

type windowsPipeDialer struct {
	normPath  string
	syntaxErr error
	opener    func(ctx context.Context, path string) (io.ReadWriteCloser, error)
}

func (d *windowsPipeDialer) OpenAgent(ctx context.Context) (io.ReadWriteCloser, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in WindowsPipeAgentDialer.OpenAgent is misuse")
	}
	if d.syntaxErr != nil {
		return nil, &tssh.AgentError{
			Op:     "open",
			Reason: d.syntaxErr.Error(),
			Cause:  d.syntaxErr,
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rwc, err := d.opener(ctx, d.normPath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if dl, hasDL := ctx.Deadline(); hasDL && isNetTimeoutErr(err) && !dl.After(time.Now()) {
			return nil, context.DeadlineExceeded
		}
		return nil, &tssh.AgentError{
			Op:     "open",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = rwc.Close()
		return nil, ctxErr
	}
	return rwc, nil
}

func windowsPipeAgentDialerWithOpener(
	pipePath string,
	opener func(ctx context.Context, path string) (io.ReadWriteCloser, error),
) tssh.AgentDialer {
	normPath, syntaxErr := hostpkg.ValidateWindowsPipePath(pipePath)
	return &windowsPipeDialer{
		normPath:  normPath,
		syntaxErr: syntaxErr,
		opener:    opener,
	}
}

// WindowsPipeAgentDialer returns a [tssh.AgentDialer] that validates strict
// `\\.\pipe\<segment>...` syntax upfront and opens overlapped Windows named
// pipes via [hostpkg.OpenWindowsNamedPipe].
func WindowsPipeAgentDialer(pipePath string) tssh.AgentDialer {
	return windowsPipeAgentDialerWithOpener(pipePath, hostpkg.OpenWindowsNamedPipe)
}

func hostSSHAgentDialer(e hostpkg.Environment) (dialer tssh.AgentDialer, opportunisticDefaultPipe bool) {
	sock, isSet := e.LookupEnv("SSH_AUTH_SOCK")
	if isSet {
		if sock == "" {
			return nil, false
		}
		if hostpkg.HasWindowsPipePrefix(sock) {
			return windowsPipeAgentDialerWithOpener(sock, e.OpenWindowsNamedPipe), false
		}
		return tssh.UnixAgentDialer(sock), false
	}
	if e.GOOS() == "windows" {
		return windowsPipeAgentDialerWithOpener(DefaultWindowsOpenSSHAgentPipe, e.OpenWindowsNamedPipe), true
	}
	return nil, false
}

// NewHostSSHAgentDialer returns a [tssh.AgentDialer] resolved from `e`
// (`SSH_AUTH_SOCK` when set and non-empty, `nil` when `SSH_AUTH_SOCK=""` on all
// platforms, [DefaultWindowsOpenSSHAgentPipe] when `SSH_AUTH_SOCK` is unset on
// Windows, and `nil` when unset on non-Windows platforms).
func NewHostSSHAgentDialer(e hostpkg.Environment) tssh.AgentDialer {
	dialer, _ := hostSSHAgentDialer(e)
	return dialer
}

var defaultSSHKeyFileNames = []string{
	"id_ed25519",
	"id_ecdsa",
	"id_rsa",
}

// NewDefaultSSHAuthProvider returns a [tssh.AuthProvider] combining signers
// from [NewHostSSHAgentDialer] and readable unencrypted
// `~/.ssh/{id_ed25519,id_ecdsa,id_rsa}` key files (deduplicated in precedence
// order with raw PEM/key buffers zeroed immediately after parsing) into a
// single `publickey` authentication method.
func NewDefaultSSHAuthProvider(e hostpkg.Environment, hostFiles config.HostFileReader) tssh.AuthProvider {
	dialer, opportunisticDefaultPipe := hostSSHAgentDialer(e)
	return tssh.AuthProviderFunc(func(ctx context.Context, req tssh.AuthRequest) ([]gossh.AuthMethod, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dest := sshAuthDestination(req)

		var (
			signers  []gossh.Signer
			seenKeys = make(map[string]struct{}, 4)
			agentErr error
		)
		appendSigner := func(sg gossh.Signer) {
			if sg == nil || sg.PublicKey() == nil {
				return
			}
			enc := string(sg.PublicKey().Marshal())
			if _, exists := seenKeys[enc]; exists {
				return
			}
			seenKeys[enc] = struct{}{}
			signers = append(signers, sg)
		}

		if dialer != nil {
			agOpts := tssh.DefaultAgentAuthOptions()
			agOpts.Dialer = dialer
			agSigners, aErr := tssh.AgentSigners(ctx, agOpts)
			if aErr != nil {
				if ctx.Err() != nil && (errors.Is(aErr, context.Canceled) || errors.Is(aErr, context.DeadlineExceeded)) {
					return nil, ctx.Err()
				}
				if !(opportunisticDefaultPipe && errors.Is(aErr, fs.ErrNotExist)) {
					agentErr = aErr
				}
			} else {
				for _, sg := range agSigners {
					appendSigner(sg)
				}
			}
		}

		var (
			invalidKeyErr  error
			readFailureErr error
		)
		if home, hasHome := e.HomeDir(); hasHome && home != "" && hostFiles != nil {
			for _, keyName := range defaultSSHKeyFileNames {
				kp := filepath.Join(home, ".ssh", keyName)
				rawSrc, found, rErr := hostFiles.ReadHostFile(ctx, kp)
				if rErr != nil {
					if ctx.Err() != nil && (errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded)) {
						return nil, ctx.Err()
					}
					if errors.Is(rErr, fs.ErrNotExist) || errors.Is(rErr, filetree.ErrOutsideRoot) {
						continue
					}
					if readFailureErr == nil {
						readFailureErr = &credential.SourceFailedError{
							Destination: dest,
							Phase:       credential.PhaseGet,
							Source:      "ssh-default-keyfile",
							Reason:      fmt.Sprintf("failed reading SSH key file %q", filepath.Base(kp)),
						}
					}
					continue
				}
				if !found {
					clear(rawSrc)
					continue
				}
				sg, pErr := gossh.ParsePrivateKey(rawSrc)
				clear(rawSrc)
				if pErr != nil {
					if invalidKeyErr == nil {
						reason := fmt.Sprintf("invalid SSH private key %q", filepath.Base(kp))
						var pmErr *gossh.PassphraseMissingError
						if errors.As(pErr, &pmErr) {
							reason = fmt.Sprintf("encrypted SSH private key %q requires a passphrase source", filepath.Base(kp))
						}
						invalidKeyErr = &credential.InvalidCredentialError{
							Destination: dest,
							Phase:       credential.PhaseGet,
							Source:      "ssh-default-keyfile",
							Field:       "sshKey",
							Reason:      reason,
						}
					}
					continue
				}
				appendSigner(sg)
			}
		}

		if len(signers) > 0 {
			return tssh.PublicKeyAuth(signers...).AuthMethods(ctx, req)
		}
		if invalidKeyErr != nil {
			return nil, invalidKeyErr
		}
		if readFailureErr != nil {
			return nil, readFailureErr
		}
		if agentErr != nil {
			return nil, agentErr
		}
		return nil, &credential.NoCredentialError{
			Destination: dest,
			Phase:       credential.PhaseGet,
			Source:      "ssh-default",
			Reason:      "no SSH agent identities or default SSH private keys available",
		}
	})
}
