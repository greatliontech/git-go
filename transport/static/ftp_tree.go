package static

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// FTPDialer opens raw TCP connections for FTP control and passive data streams.
type FTPDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// FTPDialerFunc adapts a plain function to [FTPDialer].
type FTPDialerFunc func(ctx context.Context, network, address string) (net.Conn, error)

// DialContext invokes f(ctx, network, address), returning [*CarrierFailureError]
// when f is nil.
func (f FTPDialerFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in FTPDialerFunc.DialContext is misuse")
	}
	if f == nil {
		return nil, &CarrierFailureError{Operation: "ftp", Phase: "dial", Reason: "nil FTPDialerFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, network, address)
}

// FTPPathTreeOptions configures [NewFTPPathTree] using plain scalar fields
// paired with [DefaultFTPPathTreeOptions].
type FTPPathTreeOptions struct {
	BaseURL                   string
	Origin                    urlpolicy.Origin
	Capabilities              PathCapabilities
	Dialer                    FTPDialer
	Network                   string
	TLSConfig                 *tls.Config
	TLSPeerVerifier           credential.TLSPeerVerifier
	TryExplicitTLS            bool
	DisableEPSV               bool
	URLPolicy                 urlpolicy.Policy
	AllowedSchemes            AllowedSchemes
	Credentials               []credential.Source
	AllowCleartextCredentials bool
	Bounds                    Bounds
	Budget                    *BudgetTracker
	MaxControlLineBytes       int
	MaxReplyLines             int
	Clock                     object.Clock
	Events                    EventSink
}

// DefaultFTPPathTreeOptions returns standard [FTPPathTreeOptions] using
// passive `EPSV` (falling back to IPv4 `PASV`), finite control/data bounds,
// and standard `net.Dialer`.
func DefaultFTPPathTreeOptions() FTPPathTreeOptions {
	var d net.Dialer
	return FTPPathTreeOptions{
		Capabilities:        DefaultPathCapabilities(),
		Dialer:              &d,
		Network:             "tcp",
		AllowedSchemes:      DefaultAllowedSchemes(),
		Bounds:              DefaultBounds(),
		MaxControlLineBytes: 8192,
		MaxReplyLines:       256,
	}
}

// RefuseFTPPush fails immediately as [*CarrierFailureError] for an unsupported
// push operation on a read-only FTP(S) remote without opening connections or
// sending FTP/DAV commands.
func RefuseFTPPush(dest string) error {
	return &CarrierFailureError{
		Operation:   "push",
		Phase:       "preflight",
		Destination: urlpolicy.RedactURL(dest),
		Reason:      "push is unsupported on read-only static FTP(S) remote",
	}
}

// FTPPathTree is a read-by-path remote FTP/FTPS file tree satisfying
// [PathReader] and [RangeReader].
type FTPPathTree struct {
	scheme       string
	hostName     string
	dialAddr     string
	baseSegments []string
	hasAbsRoot   bool
	baseClean    string
	redactedURL  string
	inlineUser   string
	inlinePass   string
	hasInline    bool
	hasInlinePw  bool
	opts         FTPPathTreeOptions
	budget       *BudgetTracker
}

var (
	_ PathReader  = (*FTPPathTree)(nil)
	_ RangeReader = (*FTPPathTree)(nil)
)

// NewFTPPathTree validates opts and constructs an [*FTPPathTree].
func NewFTPPathTree(opts FTPPathTreeOptions) (*FTPPathTree, error) {
	if !opts.Capabilities.ReadByPath {
		return nil, &InvalidOptionsError{
			Field:  "Capabilities.ReadByPath",
			Value:  "false",
			Reason: "FTPPathTree requires ReadByPath capability",
		}
	}
	if opts.MaxControlLineBytes < 0 {
		return nil, &InvalidOptionsError{
			Field:  "MaxControlLineBytes",
			Value:  strconv.Itoa(opts.MaxControlLineBytes),
			Reason: "must be non-negative",
		}
	}
	if opts.MaxReplyLines < 0 {
		return nil, &InvalidOptionsError{
			Field:  "MaxReplyLines",
			Value:  strconv.Itoa(opts.MaxReplyLines),
			Reason: "must be non-negative",
		}
	}
	if err := ValidateBounds(opts.Bounds); err != nil {
		return nil, err
	}
	budget := opts.Budget
	if budget == nil {
		b, err := NewBudgetTracker(opts.Bounds.MaxConcurrent)
		if err != nil {
			return nil, err
		}
		budget = b
	}
	switch opts.Network {
	case "":
		opts.Network = "tcp"
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, &InvalidOptionsError{
			Field:  "Network",
			Value:  opts.Network,
			Reason: "Network must be empty, tcp, tcp4, or tcp6",
		}
	}
	if opts.Dialer == nil {
		return nil, &InvalidOptionsError{Field: "Dialer", Reason: "nil FTPDialer"}
	}
	if fn, ok := opts.Dialer.(FTPDialerFunc); ok && fn == nil {
		return nil, &InvalidOptionsError{Field: "Dialer", Reason: "nil FTPDialerFunc"}
	}
	if fn, ok := opts.Clock.(object.ClockFunc); ok && fn == nil {
		return nil, &InvalidOptionsError{Field: "Clock", Reason: "nil object.ClockFunc"}
	}
	opts.Credentials = slices.Clone(opts.Credentials)

	if opts.BaseURL == "" || strings.IndexByte(opts.BaseURL, 0) >= 0 {
		return nil, &InvalidOptionsError{Field: "BaseURL", Reason: "empty or NUL-containing BaseURL"}
	}
	u, err := url.Parse(opts.BaseURL)
	if err != nil || u.Host == "" {
		return nil, &InvalidOptionsError{Field: "BaseURL", Value: urlpolicy.RedactURL(opts.BaseURL), Reason: "invalid FTP(S) URL"}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "ftp" && scheme != "ftps" {
		return nil, &InvalidOptionsError{Field: "BaseURL", Value: scheme, Reason: "scheme must be ftp or ftps"}
	}
	if !opts.AllowedSchemes.Allows(scheme, opts.Origin.Kind != "") {
		return nil, &CarrierFailureError{
			Operation:   "open",
			Phase:       "scheme",
			Destination: urlpolicy.RedactURL(opts.BaseURL),
			Reason:      fmt.Sprintf("scheme %q is disabled", scheme),
		}
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, &InvalidOptionsError{Field: "BaseURL", Value: urlpolicy.RedactURL(opts.BaseURL), Reason: "FTP base URL must not carry query or fragment"}
	}

	hostName := u.Hostname()
	portStr := u.Port()
	if portStr == "" {
		if scheme == "ftps" {
			portStr = "990"
		} else {
			portStr = "21"
		}
	}
	dialAddr := net.JoinHostPort(hostName, portStr)

	// Percent-decode the URL path ONCE after the authority separator slash and
	// split into segments at every slash (including decoded slashes). A leading
	// empty segment (as in `ftp://h//abs/repo` or `ftp://h/%2Fabs/repo`) selects
	// `/`.
	rawEscaped := u.EscapedPath()
	afterAuthSlash := strings.TrimPrefix(rawEscaped, "/")
	decodedPath, decErr := percentDecodeOnce(afterAuthSlash)
	if decErr != nil {
		return nil, &CarrierFailureError{
			Operation:   "open",
			Phase:       "path",
			Destination: urlpolicy.RedactURL(opts.BaseURL),
			Reason:      decErr.Error(),
		}
	}
	if containsForbiddenFTPControl(decodedPath) {
		return nil, &CarrierFailureError{
			Operation:   "open",
			Phase:       "path",
			Destination: urlpolicy.RedactURL(opts.BaseURL),
			Reason:      "decoded FTP base path contains CR, LF, or NUL",
		}
	}

	var hasAbsRoot bool
	var baseSegments []string
	trimmedDecoded := strings.TrimRight(decodedPath, "/")
	if strings.HasPrefix(decodedPath, "/") {
		hasAbsRoot = true
		rest := strings.TrimPrefix(trimmedDecoded, "/")
		if rest != "" {
			for _, seg := range strings.Split(rest, "/") {
				if seg != "" {
					baseSegments = append(baseSegments, seg)
				}
			}
		}
	} else if trimmedDecoded != "" {
		for _, seg := range strings.Split(trimmedDecoded, "/") {
			if seg != "" {
				baseSegments = append(baseSegments, seg)
			}
		}
	}

	var inlineUser, inlinePass string
	var hasInline, hasInlinePw bool
	if u.User != nil {
		hasInline = true
		inlineUser = u.User.Username()
		inlinePass, hasInlinePw = u.User.Password()
		if containsForbiddenFTPControl(inlineUser) || containsForbiddenFTPControl(inlinePass) {
			return nil, &CarrierFailureError{
				Operation:   "open",
				Phase:       "credentials",
				Destination: urlpolicy.RedactURL(opts.BaseURL),
				Reason:      "FTP URL userinfo contains CR, LF, or NUL",
			}
		}
	}

	clean := *u
	clean.Scheme = scheme
	clean.User = nil
	clean.RawQuery = ""
	clean.Fragment = ""
	baseClean := strings.TrimRight(clean.String(), "/")

	return &FTPPathTree{
		scheme:       scheme,
		hostName:     hostName,
		dialAddr:     dialAddr,
		baseSegments: baseSegments,
		hasAbsRoot:   hasAbsRoot,
		baseClean:    baseClean,
		redactedURL:  urlpolicy.RedactURL(baseClean),
		inlineUser:   inlineUser,
		inlinePass:   inlinePass,
		hasInline:    hasInline,
		hasInlinePw:  hasInlinePw,
		opts:         opts,
		budget:       budget,
	}, nil
}

func percentDecodeOnce(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+2 >= len(s) {
				return "", errors.New("incomplete percent-escape in FTP URL path")
			}
			hi, ok1 := fromHexNibble(s[i+1])
			lo, ok2 := fromHexNibble(s[i+2])
			if !ok1 || !ok2 {
				return "", errors.New("invalid percent-escape in FTP URL path")
			}
			b.WriteByte((hi << 4) | lo)
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String(), nil
}

func fromHexNibble(c byte) (byte, bool) {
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

func containsForbiddenFTPControl(s string) bool {
	return strings.IndexByte(s, 0) >= 0 || strings.IndexByte(s, '\r') >= 0 || strings.IndexByte(s, '\n') >= 0
}

// Capabilities returns the explicit [PathCapabilities] of t.
func (t *FTPPathTree) Capabilities() PathCapabilities {
	if t == nil {
		return PathCapabilities{}
	}
	return t.opts.Capabilities
}

// Bounds returns the [Bounds] enforced by t.
func (t *FTPPathTree) Bounds() Bounds {
	if t == nil {
		return Bounds{}
	}
	return t.opts.Bounds
}

// BaseURL returns the secret-free normalized repository base URL of t.
func (t *FTPPathTree) BaseURL() string {
	if t == nil {
		return ""
	}
	return t.baseClean
}

// Budget returns the [*BudgetTracker] charging t's requests and bytes.
func (t *FTPPathTree) Budget() *BudgetTracker {
	if t == nil {
		return nil
	}
	return t.budget
}

// ReadRange delivers the inclusive byte range `[start, end]` of relPath from a
// complete bounded `RETR` response without sending `REST` or requiring server
// partial-download state.
func (t *FTPPathTree) ReadRange(ctx context.Context, relPath string, start, end int64) ([]byte, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in FTPPathTree.ReadRange is misuse")
	}
	if t == nil {
		return nil, &CarrierFailureError{Operation: "range", Path: relPath, Reason: "nil FTPPathTree"}
	}
	if _, err := NormalizeAndValidateRelPath(relPath, t.opts.Capabilities, t.redactedURL); err != nil {
		return nil, err
	}
	if start < 0 || end < start {
		return nil, &InvalidOptionsError{
			Field:  "Range",
			Value:  fmt.Sprintf("%d-%d", start, end),
			Reason: "range requires 0 <= start <= end",
		}
	}
	full, err := t.ReadPath(ctx, relPath)
	if err != nil {
		return nil, err
	}
	if int64(len(full)) <= end {
		return nil, &CarrierFailureError{
			Operation:   "range",
			Phase:       "retr",
			Destination: t.redactedURL,
			Path:        relPath,
			Reason:      fmt.Sprintf("FTP RETR length %d shorter than requested range end %d", len(full), end),
		}
	}
	return bytes.Clone(full[start : end+1]), nil
}

// ReadPath reads the complete regular-file bytes at relPath over FTP or FTPS.
func (t *FTPPathTree) ReadPath(ctx context.Context, relPath string) ([]byte, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in FTPPathTree.ReadPath is misuse")
	}
	if t == nil {
		return nil, &CarrierFailureError{Operation: "read", Path: relPath, Reason: "nil FTPPathTree"}
	}
	// Check decoded CR/LF/NUL BEFORE outside-root or sending commands!
	if containsForbiddenFTPControl(relPath) {
		return nil, &CarrierFailureError{
			Operation:   "read",
			Phase:       "path",
			Destination: t.redactedURL,
			Path:        relPath,
			Reason:      "FTP relative path contains CR, LF, or NUL",
		}
	}
	relSegments, err := NormalizeAndValidateRelPath(relPath, t.opts.Capabilities, t.redactedURL)
	if err != nil {
		return nil, err
	}
	for _, seg := range relSegments {
		if containsForbiddenFTPControl(seg) {
			return nil, &CarrierFailureError{
				Operation:   "read",
				Phase:       "path",
				Destination: t.redactedURL,
				Path:        relPath,
				Reason:      "FTP path segment contains CR, LF, or NUL",
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	idle := t.opts.Bounds.IdleTimeout
	if idle <= 0 {
		return nil, &CarrierFailureError{
			Operation:   "read",
			Phase:       "ftp",
			Destination: t.redactedURL,
			Path:        relPath,
			Bound:       "IdleTimeout",
			Limit:       int64(idle),
			Reason:      "zero idle duration permits no waiting",
		}
	}

	release, err := t.budget.AcquireSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if t.opts.Origin.Kind != "" || t.opts.URLPolicy != nil {
		if err := urlpolicy.Check(ctx, t.opts.URLPolicy, urlpolicy.URLCheckRequest{
			Target: t.baseClean,
			Origin: t.opts.Origin,
		}); err != nil {
			return nil, err
		}
	}

	if err := t.budget.ChargeRequest(t.opts.Bounds, "read", "ftp", t.baseClean, relPath); err != nil {
		return nil, err
	}

	dialCtx, cancelDial := context.WithTimeout(ctx, idle)
	rawConn, dErr := t.opts.Dialer.DialContext(dialCtx, t.opts.Network, t.dialAddr)
	dialTimedOut := dialCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
	cancelDial()
	if dErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if dialTimedOut {
			return nil, &CarrierFailureError{
				Operation:   "read",
				Phase:       "dial",
				Destination: t.redactedURL,
				Path:        relPath,
				Bound:       "IdleTimeout",
				Limit:       int64(idle),
				Reason:      "FTP control dial timed out",
			}
		}
		return nil, &CarrierFailureError{
			Operation:   "read",
			Phase:       "dial",
			Destination: t.redactedURL,
			Path:        relPath,
			Reason:      "failed to dial FTP control connection",
			Cause:       credential.RedactError(dErr),
		}
	}

	sess := &ftpSession{
		tree:    t,
		relPath: relPath,
		rawConn: rawConn,
		conn:    rawConn,
		br:      bufio.NewReaderSize(rawConn, max(16, t.opts.MaxControlLineBytes+16)),
	}
	defer sess.close()

	stopCancelWatch := context.AfterFunc(ctx, func() {
		_ = rawConn.SetDeadline(time.Now())
	})
	defer stopCancelWatch()

	dest, _ := credential.NewDestination(t.scheme, t.dialAddr, "")

	// 1. Implicit FTPS upgrades control connection BEFORE greeting or credentials!
	tlsProtected := false
	if t.scheme == "ftps" {
		if err := sess.upgradeControlTLS(ctx, dest); err != nil {
			return nil, err
		}
		tlsProtected = true
	}

	// 2. Read 220 server greeting.
	code, msg, err := sess.readReply(ctx, "greeting")
	if err != nil {
		return nil, err
	}
	if code/100 != 2 {
		return nil, sess.replyFailure("greeting", code, msg)
	}

	// 3. Explicit FTP TLS (`TryExplicitTLS`): try `AUTH SSL` first, then `AUTH TLS`
	// BEFORE login!
	if t.scheme == "ftp" && t.opts.TryExplicitTLS {
		authCode, _, aErr := sess.cmd(ctx, "auth-tls", "AUTH SSL")
		if aErr != nil {
			return nil, aErr
		}
		if authCode/100 != 2 {
			authCode, _, aErr = sess.cmd(ctx, "auth-tls", "AUTH TLS")
			if aErr != nil {
				return nil, aErr
			}
		}
		if authCode/100 == 2 {
			if err := sess.upgradeControlTLS(ctx, dest); err != nil {
				return nil, err
			}
			tlsProtected = true
		}
	}

	// 4. Resolve login credentials & enforce cleartext rule!
	credSources := transport.WrapCredentialRetrySources(t.opts.Credentials)
	const maxLoginAttempts = 4
	var outcomeErrs []error
	for loginAttempt := 0; ; loginAttempt++ {
		user := "anonymous"
		pass := "anonymous@"
		isAnonymous := true
		var credAns *credential.Answer

		if t.hasInline && (t.hasInlinePw || len(credSources) == 0) {
			user = t.inlineUser
			pass = t.inlinePass
			isAnonymous = (user == "" || strings.EqualFold(user, "anonymous")) && !t.hasInlinePw
			if user == "" {
				user = "anonymous"
			}
		} else if len(credSources) > 0 {
			ans, found, cErr := credential.Select(ctx, credential.Request{
				Destination: dest,
				Username:    t.inlineUser,
				Now:         t.currentTime(),
			}, false, credSources...)
			if cErr != nil {
				return nil, errors.Join(append([]error{cErr}, outcomeErrs...)...)
			}
			if found {
				c := ans.Credential()
				if c.Kind() != credential.KindBasic {
					return nil, &credential.InvalidCredentialError{
						Destination: dest,
						Phase:       credential.PhaseSend,
						Field:       "kind",
						Reason:      "FTP requires Basic username/password credential",
					}
				}
				if sErr := c.CheckSendScope(dest, tlsProtected || t.opts.AllowCleartextCredentials); sErr != nil {
					return nil, sErr
				}
				credAns = ans
				user = cmp.Or(c.Username(), t.inlineUser, "anonymous")
				pass = c.Password()
				isAnonymous = strings.EqualFold(user, "anonymous") && pass == ""
			} else if loginAttempt > 0 {
				return nil, &CarrierFailureError{
					Operation:   "read",
					Phase:       "login",
					Destination: t.redactedURL,
					Path:        relPath,
					Reason:      "FTP authentication refused",
					Cause:       errors.Join(append([]error{credential.ErrCredentialRefused}, outcomeErrs...)...),
				}
			} else if t.hasInline && t.inlineUser != "" {
				user = t.inlineUser
				isAnonymous = strings.EqualFold(user, "anonymous")
			}
		}

		if containsForbiddenFTPControl(user) || containsForbiddenFTPControl(pass) {
			return nil, &CarrierFailureError{
				Operation:   "read",
				Phase:       "login",
				Destination: t.redactedURL,
				Path:        relPath,
				Reason:      "FTP credentials contain CR, LF, or NUL",
			}
		}
		if !tlsProtected && !isAnonymous && !t.opts.AllowCleartextCredentials {
			return nil, &credential.CleartextRefusedError{
				Destination: dest,
				Phase:       credential.PhaseSend,
				Reason:      "cleartext FTP password refused without TLS or explicit permission",
			}
		}

		uCode, uMsg, err := sess.cmd(ctx, "login", "USER "+user)
		if err != nil {
			return nil, err
		}
		if uCode == 331 {
			uCode, uMsg, err = sess.cmd(ctx, "login", "PASS "+pass)
			if err != nil {
				return nil, err
			}
		}
		if uCode/100 != 2 {
			if credAns != nil {
				if rErr := credAns.Reject(ctx, false, t.currentTime()); rErr != nil {
					outcomeErrs = append(outcomeErrs, rErr)
				}
				if loginAttempt+1 < maxLoginAttempts {
					continue
				}
			}
			authCause := error(credential.ErrNoCredential)
			if !isAnonymous || credAns != nil || loginAttempt > 0 {
				authCause = credential.ErrCredentialRefused
			}
			return nil, &CarrierFailureError{
				Operation:       "read",
				Phase:           "login",
				Destination:     t.redactedURL,
				Path:            relPath,
				FTPReplyCode:    uCode,
				HasFTPReplyCode: true,
				Reason:          fmt.Sprintf("FTP %d during login: %s", uCode, urlpolicy.RedactInlineURLs(uMsg)),
				Cause:           errors.Join(append([]error{authCause}, outcomeErrs...)...),
			}
		}
		if credAns != nil {
			if oErr := credAns.ApproveOnce(ctx, false, t.currentTime()); oErr != nil {
				return nil, oErr
			}
		}
		break
	}

	// 5. Protect data connections with `PBSZ 0` and `PROT P` when TLS is active!
	if tlsProtected {
		if pCode, pMsg, pErr := sess.cmd(ctx, "pbsz", "PBSZ 0"); pErr != nil {
			return nil, pErr
		} else if pCode/100 != 2 {
			return nil, sess.replyFailure("pbsz", pCode, pMsg)
		}
		if prCode, prMsg, prErr := sess.cmd(ctx, "prot", "PROT P"); prErr != nil {
			return nil, prErr
		} else if prCode/100 != 2 {
			return nil, sess.replyFailure("prot", prCode, prMsg)
		}
	}

	// 6. Select binary `TYPE I`!
	if tyCode, tyMsg, tyErr := sess.cmd(ctx, "type", "TYPE I"); tyErr != nil {
		return nil, tyErr
	} else if tyCode/100 != 2 {
		return nil, sess.replyFailure("type", tyCode, tyMsg)
	}

	// 7. Navigate directory segments via per-segment `CWD`!
	if t.hasAbsRoot {
		if cCode, cMsg, cErr := sess.cmd(ctx, "cwd", "CWD /"); cErr != nil {
			return nil, cErr
		} else if cCode/100 != 2 {
			return nil, sess.replyFailure("cwd", cCode, cMsg)
		}
	}
	dirSegs := append([]string(nil), t.baseSegments...)
	if len(relSegments) > 1 {
		dirSegs = append(dirSegs, relSegments[:len(relSegments)-1]...)
	}
	fileSeg := relSegments[len(relSegments)-1]

	for _, dSeg := range dirSegs {
		cCode, cMsg, cErr := sess.cmd(ctx, "cwd", "CWD "+dSeg)
		if cErr != nil {
			return nil, cErr
		}
		if cCode/100 != 2 {
			return nil, sess.replyFailure("cwd", cCode, cMsg)
		}
	}

	// 8. Negotiate passive data port (`EPSV` then IPv4 `PASV`, connecting ONLY to
	// control peer IP!)!
	dataPort, pErr := sess.negotiatePassivePort(ctx)
	if pErr != nil {
		return nil, pErr
	}
	peerHost := sess.controlPeerHost()
	dataAddr := net.JoinHostPort(peerHost, strconv.Itoa(dataPort))

	dataDialCtx, cancelDataDial := context.WithTimeout(ctx, idle)
	rawDataConn, dConnErr := t.opts.Dialer.DialContext(dataDialCtx, t.opts.Network, dataAddr)
	dataDialTimedOut := dataDialCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
	cancelDataDial()
	if dConnErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if dataDialTimedOut {
			return nil, &CarrierFailureError{
				Operation:   "read",
				Phase:       "passive-dial",
				Destination: t.redactedURL,
				Path:        relPath,
				Bound:       "IdleTimeout",
				Limit:       int64(idle),
				Reason:      "FTP passive data dial timed out",
			}
		}
		return nil, &CarrierFailureError{
			Operation:   "read",
			Phase:       "passive-dial",
			Destination: t.redactedURL,
			Path:        relPath,
			Reason:      "failed to dial passive FTP data connection",
			Cause:       credential.RedactError(dConnErr),
		}
	}
	dataConn := rawDataConn
	defer func() { _ = dataConn.Close() }()

	// 9. Send `RETR <fileSeg>`, accept 1xx (`125`/`150`), map 550 on established file to NoEntry!
	rCode, rMsg, rErr := sess.cmd(ctx, "retr", "RETR "+fileSeg)
	if rErr != nil {
		return nil, rErr
	}
	if rCode == 550 {
		return nil, &NoEntryError{Path: relPath}
	}
	if rCode/100 != 1 && rCode/100 != 2 {
		return nil, sess.replyFailure("retr", rCode, rMsg)
	}

	if tlsProtected {
		tlsData := tls.Client(rawDataConn, sess.buildTLSConfig())
		if err := sess.applyIdleDeadline(rawDataConn); err != nil {
			return nil, err
		}
		if hErr := tlsData.HandshakeContext(ctx); hErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &credential.ServerUnverifiedError{
				Destination: dest,
				Phase:       credential.PhaseVerify,
				Mechanism:   "tls",
				Reason:      "FTPS data TLS handshake failed",
				Cause:       credential.RedactError(hErr),
			}
		}
		if t.opts.TLSPeerVerifier != nil {
			state := tlsData.ConnectionState()
			rawCerts := make([][]byte, len(state.PeerCertificates))
			for i, cert := range state.PeerCertificates {
				rawCerts[i] = cert.Raw
			}
			if vErr := t.opts.TLSPeerVerifier.VerifyPeerCertificates(ctx, dest, rawCerts); vErr != nil {
				return nil, vErr
			}
		}
		dataConn = tlsData
	}

	// 10. Read complete bounded data stream to EOF, then require final 2xx reply!
	itemBound, itemLimit := itemLimitForPath(relPath, t.opts.Bounds)
	payload, dataErr := sess.readDataToEOF(ctx, dataConn, itemBound, itemLimit)
	_ = dataConn.Close()
	if dataErr != nil {
		return nil, dataErr
	}

	if rCode/100 == 1 {
		finalCode, finalMsg, fErr := sess.readReply(ctx, "retr-complete")
		if fErr != nil {
			return nil, fErr
		}
		if finalCode/100 != 2 {
			return nil, sess.replyFailure("retr-complete", finalCode, finalMsg)
		}
	}

	// Politely send QUIT before closing control connection.
	_ = sess.rawConn.SetDeadline(time.Now().Add(250 * time.Millisecond))
	_, _ = io.WriteString(sess.conn, "QUIT\r\n")
	return payload, nil
}

type ftpSession struct {
	tree        *FTPPathTree
	relPath     string
	rawConn     net.Conn
	conn        net.Conn
	upgradedTLS bool
	br          *bufio.Reader
	closed      bool
}

func (s *ftpSession) close() {
	if s.closed {
		return
	}
	s.closed = true
	if s.upgradedTLS && s.conn != nil {
		_ = s.conn.Close()
	}
	if s.rawConn != nil {
		_ = s.rawConn.Close()
	}
}

func (s *ftpSession) applyIdleDeadline(c net.Conn) error {
	idle := s.tree.opts.Bounds.IdleTimeout
	if idle <= 0 {
		return &CarrierFailureError{
			Operation:   "read",
			Phase:       "ftp",
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Bound:       "IdleTimeout",
			Limit:       int64(idle),
			Reason:      "zero idle duration permits no waiting",
		}
	}
	return c.SetDeadline(time.Now().Add(idle))
}

func (s *ftpSession) buildTLSConfig() *tls.Config {
	var cfg *tls.Config
	if s.tree.opts.TLSConfig != nil {
		cfg = s.tree.opts.TLSConfig.Clone()
	} else {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if cfg.ServerName == "" {
		cfg.ServerName = s.tree.hostName
	}
	return cfg
}

func (s *ftpSession) upgradeControlTLS(ctx context.Context, dest credential.Destination) error {
	if err := s.applyIdleDeadline(s.rawConn); err != nil {
		return &CarrierFailureError{
			Operation:   "read",
			Phase:       "tls",
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Cause:       err,
		}
	}
	tlsConn := tls.Client(s.rawConn, s.buildTLSConfig())
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &credential.ServerUnverifiedError{
			Destination: dest,
			Phase:       credential.PhaseVerify,
			Mechanism:   "tls",
			Reason:      "FTP control TLS handshake failed",
			Cause:       credential.RedactError(err),
		}
	}
	if s.tree.opts.TLSPeerVerifier != nil {
		state := tlsConn.ConnectionState()
		rawCerts := make([][]byte, len(state.PeerCertificates))
		for i, cert := range state.PeerCertificates {
			rawCerts[i] = cert.Raw
		}
		if err := s.tree.opts.TLSPeerVerifier.VerifyPeerCertificates(ctx, dest, rawCerts); err != nil {
			return err
		}
	}
	s.conn = tlsConn
	s.upgradedTLS = true
	s.br = bufio.NewReaderSize(tlsConn, max(16, s.tree.opts.MaxControlLineBytes+16))
	return nil
}

func (s *ftpSession) cmd(ctx context.Context, phase, line string) (int, string, error) {
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	if containsForbiddenFTPControl(line) {
		return 0, "", &CarrierFailureError{
			Operation:   "read",
			Phase:       phase,
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Reason:      "refused FTP command containing CR, LF, or NUL",
		}
	}
	if err := s.applyIdleDeadline(s.rawConn); err != nil {
		return 0, "", &CarrierFailureError{
			Operation:   "read",
			Phase:       phase,
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Cause:       err,
		}
	}
	if _, err := io.WriteString(s.conn, line+"\r\n"); err != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		cfe := &CarrierFailureError{
			Operation:   "read",
			Phase:       phase,
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Reason:      "failed writing FTP command",
			Cause:       credential.RedactError(err),
		}
		if isTimeoutErr(err) {
			cfe.Bound = "IdleTimeout"
			cfe.Limit = int64(s.tree.opts.Bounds.IdleTimeout)
		}
		return 0, "", cfe
	}
	return s.readReply(ctx, phase)
}

func (s *ftpSession) readReply(ctx context.Context, phase string) (int, string, error) {
	if s.tree.opts.MaxReplyLines <= 0 {
		return 0, "", &CarrierFailureError{
			Operation:   "read",
			Phase:       phase,
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Bound:       "MaxReplyLines",
			Limit:       int64(s.tree.opts.MaxReplyLines),
			Observed:    1,
		}
	}
	firstLine, err := s.readControlLine(ctx, phase)
	if err != nil {
		return 0, "", err
	}
	if len(firstLine) < 3 {
		return 0, "", &CarrierFailureError{
			Operation:   "read",
			Phase:       phase,
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Reason:      "malformed short FTP numeric reply",
		}
	}
	code, cErr := strconv.Atoi(firstLine[:3])
	if cErr != nil || code < 100 || code > 599 {
		return 0, "", &CarrierFailureError{
			Operation:   "read",
			Phase:       phase,
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Reason:      "invalid FTP reply status code",
		}
	}
	if len(firstLine) == 3 || firstLine[3] == ' ' {
		msg := strings.TrimSpace(firstLine[min(4, len(firstLine)):])
		return code, msg, nil
	}
	if firstLine[3] != '-' {
		return 0, "", &CarrierFailureError{
			Operation:   "read",
			Phase:       phase,
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Reason:      "malformed FTP reply separator after status code",
		}
	}

	wantEndPrefix := firstLine[:3] + " "
	var msgBuf strings.Builder
	msgBuf.WriteString(strings.TrimSpace(firstLine[4:]))
	lines := 1
	for {
		lines++
		if lines > s.tree.opts.MaxReplyLines {
			return 0, "", &CarrierFailureError{
				Operation:   "read",
				Phase:       phase,
				Destination: s.tree.redactedURL,
				Path:        s.relPath,
				Bound:       "MaxReplyLines",
				Limit:       int64(s.tree.opts.MaxReplyLines),
				Observed:    int64(lines),
			}
		}
		nextLine, lErr := s.readControlLine(ctx, phase)
		if lErr != nil {
			return 0, "", lErr
		}
		if strings.HasPrefix(nextLine, wantEndPrefix) || nextLine == firstLine[:3] {
			if len(nextLine) > 4 {
				if msgBuf.Len() > 0 {
					msgBuf.WriteByte('\n')
				}
				msgBuf.WriteString(strings.TrimSpace(nextLine[4:]))
			}
			return code, msgBuf.String(), nil
		}
		if msgBuf.Len() > 0 {
			msgBuf.WriteByte('\n')
		}
		msgBuf.WriteString(nextLine)
	}
}

func (s *ftpSession) readControlLine(ctx context.Context, phase string) (string, error) {
	if err := s.applyIdleDeadline(s.rawConn); err != nil {
		return "", &CarrierFailureError{
			Operation:   "read",
			Phase:       phase,
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Cause:       err,
		}
	}
	var lineBuf bytes.Buffer
	maxLen := s.tree.opts.MaxControlLineBytes
	for {
		frag, isPrefix, err := s.br.ReadLine()
		if len(frag) > 0 {
			if lineBuf.Len()+len(frag) > maxLen {
				return "", &CarrierFailureError{
					Operation:   "read",
					Phase:       phase,
					Destination: s.tree.redactedURL,
					Path:        s.relPath,
					Bound:       "MaxControlLineBytes",
					Limit:       int64(maxLen),
					Observed:    int64(lineBuf.Len() + len(frag)),
				}
			}
			lineBuf.Write(frag)
		}
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			cfe := &CarrierFailureError{
				Operation:   "read",
				Phase:       phase,
				Destination: s.tree.redactedURL,
				Path:        s.relPath,
				Reason:      "error reading FTP control reply",
				Cause:       credential.RedactError(err),
			}
			if isTimeoutErr(err) {
				cfe.Bound = "IdleTimeout"
				cfe.Limit = int64(s.tree.opts.Bounds.IdleTimeout)
			}
			return "", cfe
		}
		if !isPrefix {
			sLine := lineBuf.String()
			if strings.IndexByte(sLine, 0) >= 0 {
				return "", &CarrierFailureError{
					Operation:   "read",
					Phase:       phase,
					Destination: s.tree.redactedURL,
					Path:        s.relPath,
					Reason:      "FTP control reply contains NUL byte",
				}
			}
			return sLine, nil
		}
	}
}

func (s *ftpSession) replyFailure(phase string, code int, msg string) error {
	return &CarrierFailureError{
		Operation:       "read",
		Phase:           phase,
		Destination:     s.tree.redactedURL,
		Path:            s.relPath,
		FTPReplyCode:    code,
		HasFTPReplyCode: true,
		Reason:          fmt.Sprintf("FTP %d during %s: %s", code, phase, urlpolicy.RedactInlineURLs(msg)),
	}
}

func (s *ftpSession) controlPeerHost() string {
	if s.rawConn != nil && s.rawConn.RemoteAddr() != nil {
		if tcpAddr, ok := s.rawConn.RemoteAddr().(*net.TCPAddr); ok && len(tcpAddr.IP) > 0 {
			return tcpAddr.IP.String()
		}
		if h, _, err := net.SplitHostPort(s.rawConn.RemoteAddr().String()); err == nil && h != "" {
			return h
		}
	}
	return s.tree.hostName
}

func (s *ftpSession) isControlIPv6() bool {
	h := s.controlPeerHost()
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.Is6() && !addr.Is4In6()
	}
	return false
}

func (s *ftpSession) negotiatePassivePort(ctx context.Context) (int, error) {
	if !s.tree.opts.DisableEPSV {
		code, msg, err := s.cmd(ctx, "epsv", "EPSV")
		if err != nil {
			return 0, err
		}
		if code == 229 {
			port, pErr := parseEPSVPort(msg)
			if pErr != nil {
				return 0, &CarrierFailureError{
					Operation:       "read",
					Phase:           "epsv",
					Destination:     s.tree.redactedURL,
					Path:            s.relPath,
					FTPReplyCode:    code,
					HasFTPReplyCode: true,
					Reason:          pErr.Error(),
				}
			}
			return port, nil
		}
		// PASV fallback is permitted ONLY on IPv4!
		if s.isControlIPv6() {
			return 0, s.replyFailure("epsv", code, msg)
		}
	} else if s.isControlIPv6() {
		return 0, &CarrierFailureError{
			Operation:   "read",
			Phase:       "pasv",
			Destination: s.tree.redactedURL,
			Path:        s.relPath,
			Reason:      "EPSV is disabled and IPv4 PASV cannot be used over IPv6 control connection",
		}
	}

	code, msg, err := s.cmd(ctx, "pasv", "PASV")
	if err != nil {
		return 0, err
	}
	if code != 227 {
		return 0, s.replyFailure("pasv", code, msg)
	}
	port, pErr := parsePASVPortIgnoringHost(msg)
	if pErr != nil {
		return 0, &CarrierFailureError{
			Operation:       "read",
			Phase:           "pasv",
			Destination:     s.tree.redactedURL,
			Path:            s.relPath,
			FTPReplyCode:    code,
			HasFTPReplyCode: true,
			Reason:          pErr.Error(),
		}
	}
	return port, nil
}

func parseEPSVPort(msg string) (int, error) {
	openIdx := strings.LastIndexByte(msg, '(')
	closeIdx := strings.LastIndexByte(msg, ')')
	if openIdx < 0 || closeIdx <= openIdx+4 {
		return 0, errors.New("missing EPSV parenthesized port tuple")
	}
	inner := msg[openIdx+1 : closeIdx]
	d := inner[0]
	if len(inner) < 5 || inner[1] != d || inner[2] != d || inner[len(inner)-1] != d {
		return 0, errors.New("malformed EPSV delimiter tuple")
	}
	portStr := inner[3 : len(inner)-1]
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return 0, errors.New("invalid EPSV TCP port")
	}
	return port, nil
}

func parsePASVPortIgnoringHost(msg string) (int, error) {
	openIdx := strings.LastIndexByte(msg, '(')
	closeIdx := strings.LastIndexByte(msg, ')')
	var tuple string
	if openIdx >= 0 && closeIdx > openIdx {
		tuple = msg[openIdx+1 : closeIdx]
	} else {
		tuple = msg
	}
	parts := strings.Split(tuple, ",")
	if len(parts) != 6 {
		return 0, errors.New("malformed PASV 6-integer tuple")
	}
	for i := range 4 {
		v, err := strconv.Atoi(strings.TrimSpace(parts[i]))
		if err != nil || v < 0 || v > 255 {
			return 0, errors.New("invalid PASV address octet")
		}
	}
	p1, err1 := strconv.Atoi(strings.TrimSpace(parts[4]))
	p2, err2 := strconv.Atoi(strings.TrimSpace(parts[5]))
	if err1 != nil || err2 != nil || p1 < 0 || p1 > 255 || p2 < 0 || p2 > 255 {
		return 0, errors.New("invalid PASV port octets")
	}
	port := (p1 << 8) | p2
	if port <= 0 || port > 65535 {
		return 0, errors.New("PASV port out of range")
	}
	return port, nil
}

func (s *ftpSession) readDataToEOF(ctx context.Context, dataConn net.Conn, itemBound string, itemLimit int64) ([]byte, error) {
	var out bytes.Buffer
	buf := make([]byte, 32*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.applyIdleDeadline(dataConn); err != nil {
			return nil, &CarrierFailureError{
				Operation:   "read",
				Phase:       "data",
				Destination: s.tree.redactedURL,
				Path:        s.relPath,
				Cause:       err,
			}
		}
		n, err := dataConn.Read(buf)
		if n > 0 {
			total += int64(n)
			if cErr := s.tree.budget.ChargeCompressed(s.tree.opts.Bounds, int64(n), itemBound, itemLimit, total, "read", "data", s.tree.baseClean, s.relPath); cErr != nil {
				return nil, cErr
			}
			if dErr := s.tree.budget.ChargeDecoded(s.tree.opts.Bounds, int64(n), itemBound, itemLimit, total, "read", "data", s.tree.baseClean, s.relPath); dErr != nil {
				return nil, dErr
			}
			_, _ = out.Write(buf[:n])
		}
		if err == io.EOF {
			return out.Bytes(), nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			cfe := &CarrierFailureError{
				Operation:     "read",
				Phase:         "data",
				Destination:   s.tree.redactedURL,
				Path:          s.relPath,
				ReceivedBytes: total,
				Reason:        "error reading FTP data stream",
				Cause:         credential.RedactError(err),
			}
			if isTimeoutErr(err) {
				cfe.Bound = "IdleTimeout"
				cfe.Limit = int64(s.tree.opts.Bounds.IdleTimeout)
			}
			return nil, cfe
		}
	}
}

func (t *FTPPathTree) currentTime() time.Time {
	if t != nil && t.opts.Clock != nil {
		return t.opts.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

func isTimeoutErr(err error) bool {
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}
