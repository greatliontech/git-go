package static

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

const (
	davNamespace                 = "DAV:"
	defaultDAVLockTimeoutSeconds = 600
	defaultDAVLockRefreshSeconds = 30
	davCleanupTimeout            = 10 * time.Second
	maxSymbolicHeadChainDepth    = 5
	propfindSupportedLockXMLBody = "<?xml version=\"1.0\" encoding=\"utf-8\" ?>\n<D:propfind xmlns:D=\"DAV:\">\n<D:prop>\n<D:supportedlock/>\n</D:prop>\n</D:propfind>"
	propfindAllPropXMLBody       = "<?xml version=\"1.0\" encoding=\"utf-8\" ?>\n<D:propfind xmlns:D=\"DAV:\">\n<D:allprop/>\n</D:propfind>"
)

// WebDAVEntry represents one child entry returned by
// [WebDAVTree.ListDirectory].
type WebDAVEntry struct {
	Path         string
	Name         string
	IsCollection bool
}

// WebDAVLock tracks an active leased exclusive write lock on a WebDAV resource
// without exposing the raw lock token in error strings or events.
type WebDAVLock struct {
	Path           string
	token          string
	CreatedByLock  bool
	PutAttempted   bool
	Deleted        bool
	Lost           bool
	GrantedTimeout time.Duration
	AcquiredAt     time.Time
	ExpiresAt      time.Time
}

// RemainingLifetime returns the remaining lease lifetime as of now.
func (l *WebDAVLock) RemainingLifetime(now time.Time) time.Duration {
	if l == nil || l.ExpiresAt.IsZero() {
		return 0
	}
	rem := l.ExpiresAt.Sub(now)
	if rem < 0 {
		return 0
	}
	return rem
}

// WebDAVTreeOptions configures [NewWebDAVTree] using plain scalar fields paired
// with [DefaultWebDAVTreeOptions].
type WebDAVTreeOptions struct {
	HTTP HTTPPathTreeOptions
}

// DefaultWebDAVTreeOptions returns standard [WebDAVTreeOptions] with
// [DefaultWebDAVCapabilities].
func DefaultWebDAVTreeOptions() WebDAVTreeOptions {
	h := DefaultHTTPPathTreeOptions()
	h.Capabilities = DefaultWebDAVCapabilities()
	return WebDAVTreeOptions{HTTP: h}
}

// WebDAVTree is an HTTP(S) remote path tree that additionally supports bounded
// DAV `PROPFIND` directory listings, leased exclusive write locks, `MKCOL`,
// `PUT`, `MOVE`, and `DELETE` without claiming local filesystem fsync,
// executable-bit, or advisory process-lock semantics.
type WebDAVTree struct {
	httpTree    *HTTPPathTree
	knownColsMu sync.Mutex
	knownCols   map[string]bool
}

var (
	_ PathReader  = (*WebDAVTree)(nil)
	_ RangeReader = (*WebDAVTree)(nil)
)

// NewWebDAVTree validates opts and constructs a [*WebDAVTree].
func NewWebDAVTree(opts WebDAVTreeOptions) (*WebDAVTree, error) {
	if !opts.HTTP.Capabilities.ReadByPath || !opts.HTTP.Capabilities.ListDirectory {
		return nil, &InvalidOptionsError{
			Field:  "HTTP.Capabilities",
			Reason: "WebDAVTree requires both ReadByPath and ListDirectory capabilities",
		}
	}
	ht, err := NewHTTPPathTree(opts.HTTP)
	if err != nil {
		return nil, err
	}
	return &WebDAVTree{
		httpTree:  ht,
		knownCols: make(map[string]bool),
	}, nil
}

// Capabilities returns the explicit [PathCapabilities] of t.
func (t *WebDAVTree) Capabilities() PathCapabilities {
	if t == nil || t.httpTree == nil {
		return PathCapabilities{}
	}
	return t.httpTree.Capabilities()
}

// Bounds returns the [Bounds] enforced by t.
func (t *WebDAVTree) Bounds() Bounds {
	if t == nil || t.httpTree == nil {
		return Bounds{}
	}
	return t.httpTree.Bounds()
}

// BaseURL returns the secret-free normalized repository base URL of t.
func (t *WebDAVTree) BaseURL() string {
	if t == nil || t.httpTree == nil {
		return ""
	}
	return t.httpTree.BaseURL()
}

// Budget returns the [*BudgetTracker] charging t's requests and bytes.
func (t *WebDAVTree) Budget() *BudgetTracker {
	if t == nil || t.httpTree == nil {
		return nil
	}
	return t.httpTree.Budget()
}

// ReadPath delegates regular-file GET reads to t's underlying [*HTTPPathTree].
func (t *WebDAVTree) ReadPath(ctx context.Context, relPath string) ([]byte, error) {
	if t == nil || t.httpTree == nil {
		return nil, &CarrierFailureError{Operation: "read", Path: relPath, Reason: "nil WebDAVTree"}
	}
	return t.httpTree.ReadPath(ctx, relPath)
}

// ReadRange delegates byte-range GET reads to t's underlying [*HTTPPathTree].
func (t *WebDAVTree) ReadRange(ctx context.Context, relPath string, start, end int64) ([]byte, error) {
	if t == nil || t.httpTree == nil {
		return nil, &CarrierFailureError{Operation: "range", Path: relPath, Reason: "nil WebDAVTree"}
	}
	return t.httpTree.ReadRange(ctx, relPath, start, end)
}

func (t *WebDAVTree) buildTargetURL(relPath string, trailingSlash bool) (string, error) {
	baseU, _, redacted := t.httpTree.currentBase()
	if relPath == "" {
		u := *baseU
		if trailingSlash && !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
			if u.RawPath != "" {
				u.RawPath += "/"
			}
		}
		return u.String(), nil
	}
	segs, err := NormalizeAndValidateRelPath(relPath, t.httpTree.opts.Capabilities, redacted)
	if err != nil {
		return "", err
	}
	built := t.httpTree.buildConfinedPathURL(segs)
	if trailingSlash && !strings.HasSuffix(built, "/") {
		built += "/"
	}
	return built, nil
}

// CheckExclusiveWriteLockSupport queries `DAV:supportedlock` at the repository
// base via `PROPFIND` (`Depth: 0`) and requires an exclusive write lock entry,
// failing with [*CapabilityMissingError] when absent.
func (t *WebDAVTree) CheckExclusiveWriteLockSupport(ctx context.Context) error {
	if ctx == nil {
		panic("transport/static: nil context.Context in CheckExclusiveWriteLockSupport is misuse")
	}
	if t == nil || t.httpTree == nil {
		return &CarrierFailureError{Operation: "push", Phase: "supportedlock", Reason: "nil WebDAVTree"}
	}
	targetURL, err := t.buildTargetURL("", true)
	if err != nil {
		return err
	}
	hdrs := make(http.Header)
	hdrs.Set("Depth", "0")
	hdrs.Set("Content-Type", "text/xml")

	b := t.Bounds()
	resp, body, err := t.httpTree.executeHTTP(ctx, "push", "", "PROPFIND", targetURL, hdrs, []byte(propfindSupportedLockXMLBody), true, "MaxXMLBytes", b.MaxXMLBytes)
	if err != nil {
		return err
	}
	redacted := t.httpTree.redactedBase()
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		return &CapabilityMissingError{
			Operation:   "push",
			Destination: redacted,
			Feature:     "dav-exclusive-write-lock",
			Reason:      fmt.Sprintf("server rejected PROPFIND supportedlock with HTTP %d", resp.StatusCode),
		}
	}
	if resp.StatusCode != http.StatusMultiStatus {
		return &CarrierFailureError{
			Operation:     "push",
			Phase:         "supportedlock",
			Destination:   redacted,
			Method:        "PROPFIND",
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("expected 207 Multi-Status from PROPFIND supportedlock, got %d", resp.StatusCode),
		}
	}
	ms, err := parseDAVMultiStatus(body, b.MaxXMLBytes, b.MaxXMLDepth, b.MaxXMLResponses, redacted, "")
	if err != nil {
		return err
	}
	for _, r := range ms.responses {
		for _, ps := range r.propstats {
			if ps.statusOK() && ps.hasExclusiveWriteLock {
				return nil
			}
		}
	}
	return &CapabilityMissingError{
		Operation:   "push",
		Destination: redacted,
		Feature:     "dav-exclusive-write-lock",
		Reason:      "DAV server does not advertise exclusive write locking in supportedlock",
	}
}

// ListDirectory lists immediate child entries of relDir using `PROPFIND` with
// `Depth: 1`, `Content-Type: text/xml`, and a `DAV:allprop` body, excluding the
// collection itself and refusing out-of-root `href`s with [*OutsideRootError].
func (t *WebDAVTree) ListDirectory(ctx context.Context, relDir string) ([]WebDAVEntry, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in WebDAVTree.ListDirectory is misuse")
	}
	if t == nil || t.httpTree == nil {
		return nil, &CarrierFailureError{Operation: "list", Path: relDir, Reason: "nil WebDAVTree"}
	}
	targetURL, err := t.buildTargetURL(relDir, true)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	hdrs := make(http.Header)
	hdrs.Set("Depth", "1")
	hdrs.Set("Content-Type", "text/xml")

	b := t.Bounds()
	resp, body, err := t.httpTree.executeHTTP(ctx, "list", relDir, "PROPFIND", targetURL, hdrs, []byte(propfindAllPropXMLBody), true, "MaxXMLBytes", b.MaxXMLBytes)
	if err != nil {
		return nil, err
	}
	redacted := t.httpTree.redactedBase()
	if resp.StatusCode == http.StatusNotFound {
		return nil, &NoEntryError{Path: relDir}
	}
	if resp.StatusCode != http.StatusMultiStatus {
		return nil, &CarrierFailureError{
			Operation:     "list",
			Phase:         "propfind",
			Destination:   redacted,
			Method:        "PROPFIND",
			Path:          relDir,
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("PROPFIND %q returned HTTP %d", relDir, resp.StatusCode),
		}
	}

	ms, err := parseDAVMultiStatus(body, b.MaxXMLBytes, b.MaxXMLDepth, b.MaxXMLResponses, redacted, relDir)
	if err != nil {
		return nil, err
	}

	selfPrefix := strings.Trim(relDir, "/")
	var entries []WebDAVEntry
	seen := make(map[string]bool)

	for _, r := range ms.responses {
		if r.href == "" {
			return nil, &CarrierFailureError{
				Operation:   "list",
				Phase:       "propfind",
				Destination: redacted,
				Method:      "PROPFIND",
				Path:        relDir,
				Reason:      "DAV response missing href element",
			}
		}
		entryRel, isSelfRoot, outErr := t.resolveConfinedHref(r.href, selfPrefix)
		if outErr != nil {
			return nil, outErr
		}
		if isSelfRoot || entryRel == selfPrefix {
			continue
		}

		// Require immediate child of selfPrefix.
		var childName string
		if selfPrefix == "" {
			childName = entryRel
		} else {
			if !strings.HasPrefix(entryRel, selfPrefix+"/") {
				return nil, &OutsideRootError{
					Destination: redacted,
					Path:        entryRel,
					Reason:      fmt.Sprintf("DAV href %q lies outside listed collection %q", entryRel, selfPrefix),
				}
			}
			childName = strings.TrimPrefix(entryRel, selfPrefix+"/")
		}
		if strings.IndexByte(childName, '/') >= 0 || childName == "" {
			continue
		}

		// Classify entry from successful propstat; preserve failed response/propstat status as CarrierFailure!
		isCol, classified, statusCode := r.classifyResourceType()
		if !classified {
			return nil, &CarrierFailureError{
				Operation:     "list",
				Phase:         "propfind",
				Destination:   redacted,
				Method:        "PROPFIND",
				Path:          entryRel,
				HTTPStatus:    statusCode,
				HasHTTPStatus: statusCode > 0,
				Reason:        fmt.Sprintf("DAV response for %q failed status (%d) without resourcetype", entryRel, statusCode),
			}
		}
		if !seen[entryRel] {
			seen[entryRel] = true
			if isCol {
				t.markKnownCollection(entryRel)
			}
			entries = append(entries, WebDAVEntry{
				Path:         entryRel,
				Name:         childName,
				IsCollection: isCol,
			})
		}
	}

	slices.SortFunc(entries, func(a, b WebDAVEntry) int {
		return strings.Compare(a.Path, b.Path)
	})
	return entries, nil
}

// ListRecursive recursively enumerates regular-file paths beneath relDir via
// bounded `Depth: 1` `PROPFIND` requests, returning empty when relDir is
// absent.
func (t *WebDAVTree) ListRecursive(ctx context.Context, relDir string) ([]string, error) {
	var filesOut []string
	queue := []string{relDir}
	visitedDirs := make(map[string]bool)

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := queue[0]
		queue = queue[1:]
		if visitedDirs[cur] {
			continue
		}
		visitedDirs[cur] = true

		children, err := t.ListDirectory(ctx, cur)
		if err != nil {
			if errors.Is(err, ErrNoEntry) && cur == relDir {
				return nil, nil
			}
			return nil, err
		}
		for _, ch := range children {
			if ch.IsCollection {
				queue = append(queue, ch.Path)
			} else {
				filesOut = append(filesOut, ch.Path)
			}
		}
	}
	slices.Sort(filesOut)
	return filesOut, nil
}

func sameHTTPOrigin(u *url.URL, base *url.URL) bool {
	scheme := u.Scheme
	if scheme == "" {
		scheme = base.Scheme
	}
	if !strings.EqualFold(scheme, base.Scheme) {
		return false
	}
	if u.Host == "" {
		return true
	}
	if !strings.EqualFold(u.Hostname(), base.Hostname()) {
		return false
	}
	defaultPort := func(sc string) string {
		switch strings.ToLower(sc) {
		case "http":
			return "80"
		case "https":
			return "443"
		default:
			return ""
		}
	}
	uPort := cmp.Or(u.Port(), defaultPort(scheme))
	bPort := cmp.Or(base.Port(), defaultPort(base.Scheme))
	return uPort == bPort
}

func (t *WebDAVTree) resolveConfinedHref(rawHref, selfPrefix string) (relPath string, isRoot bool, err error) {
	baseU, _, redacted := t.httpTree.currentBase()
	u, pErr := url.Parse(rawHref)
	if pErr != nil {
		return "", false, &CarrierFailureError{
			Operation:   "list",
			Phase:       "href",
			Destination: redacted,
			Reason:      "malformed DAV href URL",
		}
	}
	if u.Scheme != "" || u.Host != "" {
		if !sameHTTPOrigin(u, baseU) {
			return "", false, &OutsideRootError{
				Destination: redacted,
				Path:        urlpolicy.RedactURL(rawHref),
				Reason:      "DAV href points to a different origin",
			}
		}
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", false, &OutsideRootError{
			Destination: redacted,
			Path:        urlpolicy.RedactURL(rawHref),
			Reason:      "DAV href carries unexpected query or fragment",
		}
	}

	basePath := strings.TrimRight(baseU.Path, "/")
	hrefPath := u.Path
	if !strings.HasPrefix(hrefPath, "/") {
		// Relative href resolved against listed collection path.
		if selfPrefix != "" {
			hrefPath = basePath + "/" + selfPrefix + "/" + hrefPath
		} else {
			hrefPath = basePath + "/" + hrefPath
		}
	}
	trimmedHref := strings.TrimRight(hrefPath, "/")
	if trimmedHref == basePath {
		return "", true, nil
	}
	wantPrefix := basePath + "/"
	if basePath == "" {
		wantPrefix = "/"
	}
	if !strings.HasPrefix(trimmedHref, wantPrefix) {
		return "", false, &OutsideRootError{
			Destination: redacted,
			Path:        trimmedHref,
			Reason:      "DAV href lies outside repository base path",
		}
	}
	rel := strings.TrimPrefix(trimmedHref, wantPrefix)
	segs, vErr := NormalizeAndValidateRelPath(rel, t.httpTree.opts.Capabilities, redacted)
	if vErr != nil {
		return "", false, vErr
	}
	return strings.Join(segs, "/"), false, nil
}

func (t *WebDAVTree) markKnownCollection(relDir string) {
	t.knownColsMu.Lock()
	t.knownCols[relDir] = true
	t.knownColsMu.Unlock()
}

func (t *WebDAVTree) isKnownCollection(relDir string) bool {
	t.knownColsMu.Lock()
	ok := t.knownCols[relDir]
	t.knownColsMu.Unlock()
	return ok
}

// AcquireLock acquires an exclusive write lock on relPath with XML-escaped
// owner and `Timeout: Second-N`, retaining the token, positive granted timeout,
// and whether `201 Created` created a new empty resource.
func (t *WebDAVTree) AcquireLock(ctx context.Context, relPath string, owner string, ownerIsEmail bool, timeoutSeconds int) (*WebDAVLock, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in WebDAVTree.AcquireLock is misuse")
	}
	if t == nil || t.httpTree == nil {
		return nil, &CarrierFailureError{Operation: "push", Phase: "lock", Path: relPath, Reason: "nil WebDAVTree"}
	}
	if timeoutSeconds <= 0 {
		return nil, &InvalidOptionsError{
			Field:  "LockTimeout",
			Value:  strconv.Itoa(timeoutSeconds),
			Reason: "lock timeout must be positive",
		}
	}
	targetURL, err := t.buildTargetURL(relPath, false)
	if err != nil {
		return nil, err
	}

	var ownerBuf bytes.Buffer
	if ownerIsEmail || strings.Contains(owner, "@") {
		mailTarget := strings.TrimPrefix(owner, "mailto:")
		ownerBuf.WriteString("<D:href>mailto:")
		_ = xml.EscapeText(&ownerBuf, []byte(mailTarget))
		ownerBuf.WriteString("</D:href>")
	} else if owner != "" {
		ownerBuf.WriteString("<D:href>")
		_ = xml.EscapeText(&ownerBuf, []byte(owner))
		ownerBuf.WriteString("</D:href>")
	}
	reqXML := fmt.Sprintf(
		"<?xml version=\"1.0\" encoding=\"utf-8\" ?>\n<D:lockinfo xmlns:D=\"DAV:\">\n<D:lockscope><D:exclusive/></D:lockscope>\n<D:locktype><D:write/></D:locktype>\n<D:owner>\n%s\n</D:owner>\n</D:lockinfo>",
		ownerBuf.String(),
	)

	hdrs := make(http.Header)
	hdrs.Set("Content-Type", "text/xml")
	hdrs.Set("Timeout", fmt.Sprintf("Second-%d", timeoutSeconds))

	b := t.Bounds()
	now := time.Now()
	resp, body, err := t.httpTree.executeHTTP(ctx, "push", relPath, "LOCK", targetURL, hdrs, []byte(reqXML), true, "MaxXMLBytes", b.MaxXMLBytes)
	if err != nil {
		return nil, err
	}
	redacted := t.httpTree.redactedBase()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, &CarrierFailureError{
			Operation:     "push",
			Phase:         "lock",
			Destination:   redacted,
			Method:        "LOCK",
			Path:          relPath,
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("LOCK %q failed with HTTP %d", relPath, resp.StatusCode),
		}
	}

	parsedLock, err := parseDAVLockDiscovery(body, resp.Header.Get("Lock-Token"), b.MaxXMLBytes, b.MaxXMLDepth, redacted, relPath)
	if err != nil {
		return nil, err
	}
	granted := parsedLock.timeout
	if granted <= 0 {
		return nil, &CarrierFailureError{
			Operation:   "push",
			Phase:       "lock",
			Destination: redacted,
			Method:      "LOCK",
			Path:        relPath,
			Reason:      "DAV LOCK response did not grant a positive timeout",
		}
	}
	return &WebDAVLock{
		Path:           relPath,
		token:          parsedLock.token,
		CreatedByLock:  resp.StatusCode == http.StatusCreated,
		GrantedTimeout: granted,
		AcquiredAt:     now,
		ExpiresAt:      now.Add(granted),
	}, nil
}

// RefreshLock refreshes lock with a bodyless `LOCK` carrying `If: (<token>)`
// and `Timeout: Second-N`, failing as [*CarrierFailureError] and marking
// `lock.Lost = true` if expired, lost, or rejected.
func (t *WebDAVTree) RefreshLock(ctx context.Context, lock *WebDAVLock, timeoutSeconds int) error {
	if ctx == nil {
		panic("transport/static: nil context.Context in WebDAVTree.RefreshLock is misuse")
	}
	if lock == nil || lock.token == "" {
		return &CarrierFailureError{Operation: "push", Phase: "lock-refresh", Reason: "missing WebDAV lock"}
	}
	redacted := t.httpTree.redactedBase()
	now := time.Now()
	rem := lock.RemainingLifetime(now)
	if lock.Lost || rem <= 0 {
		lock.Lost = true
		return &CarrierFailureError{
			Operation:   "push",
			Phase:       "lock-refresh",
			Destination: redacted,
			Method:      "LOCK",
			Path:        lock.Path,
			Reason:      fmt.Sprintf("WebDAV lock on %q expired before refresh (remaining=%s)", lock.Path, rem),
		}
	}
	targetURL, err := t.buildTargetURL(lock.Path, false)
	if err != nil {
		return err
	}
	hdrs := make(http.Header)
	hdrs.Set("If", "(<"+lock.token+">)")
	hdrs.Set("Timeout", fmt.Sprintf("Second-%d", timeoutSeconds))

	b := t.Bounds()
	resp, body, err := t.httpTree.executeHTTP(ctx, "push", lock.Path, "LOCK", targetURL, hdrs, nil, true, "MaxXMLBytes", b.MaxXMLBytes)
	if err != nil {
		lock.Lost = true
		return err
	}
	redacted = t.httpTree.redactedBase()
	if resp.StatusCode != http.StatusOK {
		lock.Lost = true
		return &CarrierFailureError{
			Operation:     "push",
			Phase:         "lock-refresh",
			Destination:   redacted,
			Method:        "LOCK",
			Path:          lock.Path,
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("LOCK refresh on %q failed with HTTP %d (remaining=%s)", lock.Path, resp.StatusCode, rem),
		}
	}
	parsedLock, pErr := parseDAVLockDiscovery(body, "<"+lock.token+">", b.MaxXMLBytes, b.MaxXMLDepth, redacted, lock.Path)
	if pErr != nil || parsedLock.timeout <= 0 {
		lock.Lost = true
		return &CarrierFailureError{
			Operation:   "push",
			Phase:       "lock-refresh",
			Destination: redacted,
			Method:      "LOCK",
			Path:        lock.Path,
			Reason:      fmt.Sprintf("LOCK refresh on %q returned invalid lockdiscovery", lock.Path),
			Cause:       pErr,
		}
	}
	lock.GrantedTimeout = parsedLock.timeout
	lock.ExpiresAt = time.Now().Add(parsedLock.timeout)
	return nil
}

func ensureFreshDAVLock(ctx context.Context, tree WebDAVTarget, lock *WebDAVLock, refreshThreshold time.Duration, timeoutSeconds int) error {
	if lock == nil {
		return nil
	}
	now := time.Now()
	rem := lock.RemainingLifetime(now)
	if lock.Lost || rem <= 0 {
		lock.Lost = true
		return &CarrierFailureError{
			Operation:   "push",
			Phase:       "lock-check",
			Destination: urlpolicy.RedactURL(strings.TrimRight(tree.BaseURL(), "/")),
			Path:        lock.Path,
			Reason:      fmt.Sprintf("WebDAV lock on %q lost or expired", lock.Path),
		}
	}
	if rem < refreshThreshold {
		return tree.RefreshLock(ctx, lock, timeoutSeconds)
	}
	return nil
}

// MakeCollection creates missing leading collections via `MKCOL`, accepting
// `405 Method Not Allowed` ONLY when a `Depth: 0` `PROPFIND` establishes that
// relDir is an existing collection.
func (t *WebDAVTree) MakeCollection(ctx context.Context, relDir string) error {
	if t.isKnownCollection(relDir) {
		return nil
	}
	segs, err := NormalizeAndValidateRelPath(relDir, t.httpTree.opts.Capabilities, t.httpTree.redactedBase())
	if err != nil {
		return err
	}
	// Ensure each ancestor collection exists in order.
	for i := 1; i <= len(segs); i++ {
		prefix := strings.Join(segs[:i], "/")
		if t.isKnownCollection(prefix) {
			continue
		}
		targetURL, bErr := t.buildTargetURL(prefix, true)
		if bErr != nil {
			return bErr
		}
		resp, _, mErr := t.httpTree.executeHTTP(ctx, "push", prefix, "MKCOL", targetURL, make(http.Header), nil, false, "MaxFileBytes", t.Bounds().MaxFileBytes)
		if mErr != nil {
			return mErr
		}
		redacted := t.httpTree.redactedBase()
		switch resp.StatusCode {
		case http.StatusCreated, http.StatusOK, http.StatusNoContent:
			t.markKnownCollection(prefix)
		case http.StatusMethodNotAllowed:
			// Accept MKCOL 405 ONLY if established as an existing collection!
			okCol, cErr := t.verifyExistingCollection(ctx, prefix)
			if cErr != nil {
				return cErr
			}
			if !okCol {
				return &CarrierFailureError{
					Operation:     "push",
					Phase:         "mkcol",
					Destination:   redacted,
					Method:        "MKCOL",
					Path:          prefix,
					HTTPStatus:    resp.StatusCode,
					HasHTTPStatus: true,
					Reason:        fmt.Sprintf("MKCOL %q returned 405 for non-collection", prefix),
				}
			}
			t.markKnownCollection(prefix)
		default:
			return &CarrierFailureError{
				Operation:     "push",
				Phase:         "mkcol",
				Destination:   redacted,
				Method:        "MKCOL",
				Path:          prefix,
				HTTPStatus:    resp.StatusCode,
				HasHTTPStatus: true,
				Reason:        fmt.Sprintf("MKCOL %q failed with HTTP %d", prefix, resp.StatusCode),
			}
		}
	}
	return nil
}

func (t *WebDAVTree) verifyExistingCollection(ctx context.Context, relDir string) (bool, error) {
	targetURL, err := t.buildTargetURL(relDir, true)
	if err != nil {
		return false, err
	}
	hdrs := make(http.Header)
	hdrs.Set("Depth", "0")
	hdrs.Set("Content-Type", "text/xml")
	b := t.Bounds()
	resp, body, err := t.httpTree.executeHTTP(ctx, "push", relDir, "PROPFIND", targetURL, hdrs, []byte(propfindAllPropXMLBody), true, "MaxXMLBytes", b.MaxXMLBytes)
	if err != nil {
		return false, err
	}
	if resp.StatusCode != http.StatusMultiStatus {
		return false, nil
	}
	ms, err := parseDAVMultiStatus(body, b.MaxXMLBytes, b.MaxXMLDepth, b.MaxXMLResponses, t.httpTree.redactedBase(), relDir)
	if err != nil {
		return false, err
	}
	for _, r := range ms.responses {
		isCol, classified, _ := r.classifyResourceType()
		if classified && isCol {
			return true, nil
		}
	}
	return false, nil
}

// Put writes complete bytes to relPath, attaching `If: (<lock.token>)` when
// lock is non-nil and recording `lock.PutAttempted = true` before sending so a
// lock-created resource is never deleted as lock cleanup if PUT had an
// uncertain outcome.
func (t *WebDAVTree) Put(ctx context.Context, relPath string, payload []byte, lock *WebDAVLock) error {
	targetURL, err := t.buildTargetURL(relPath, false)
	if err != nil {
		return err
	}
	hdrs := make(http.Header)
	hdrs.Set("Content-Type", "application/octet-stream")
	if lock != nil {
		if lock.Path == relPath {
			lock.PutAttempted = true
		}
		hdrs.Set("If", "(<"+lock.token+">)")
	}
	resp, _, err := t.httpTree.executeHTTP(ctx, "push", relPath, http.MethodPut, targetURL, hdrs, payload, false, "MaxFileBytes", t.Bounds().MaxFileBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusLocked {
		if lock != nil {
			lock.Lost = true
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &CarrierFailureError{
			Operation:     "push",
			Phase:         "put",
			Destination:   t.httpTree.redactedBase(),
			Method:        http.MethodPut,
			Path:          relPath,
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("PUT %q failed with HTTP %d", relPath, resp.StatusCode),
		}
	}
	return nil
}

// Move moves srcRelPath to dstRelPath within the confined repository root using
// `MOVE` with `Overwrite: T`.
func (t *WebDAVTree) Move(ctx context.Context, srcRelPath, dstRelPath string) error {
	srcURL, err := t.buildTargetURL(srcRelPath, false)
	if err != nil {
		return err
	}
	dstURL, err := t.buildTargetURL(dstRelPath, false)
	if err != nil {
		return err
	}
	hdrs := make(http.Header)
	hdrs.Set("Destination", dstURL)
	hdrs.Set("Overwrite", "T")

	resp, _, err := t.httpTree.executeHTTP(ctx, "push", srcRelPath, "MOVE", srcURL, hdrs, nil, false, "MaxFileBytes", t.Bounds().MaxFileBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &CarrierFailureError{
			Operation:     "push",
			Phase:         "move",
			Destination:   t.httpTree.redactedBase(),
			Method:        "MOVE",
			Path:          dstRelPath,
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("MOVE %q -> %q failed with HTTP %d", srcRelPath, dstRelPath, resp.StatusCode),
		}
	}
	return nil
}

// Delete removes relPath via `DELETE`, attaching `If: (<lock.token>)` when lock
// is non-nil and marking `lock.Deleted = true` upon acknowledged `2xx`
// deletion.
func (t *WebDAVTree) Delete(ctx context.Context, relPath string, lock *WebDAVLock) error {
	targetURL, err := t.buildTargetURL(relPath, false)
	if err != nil {
		return err
	}
	hdrs := make(http.Header)
	if lock != nil {
		hdrs.Set("If", "(<"+lock.token+">)")
	}
	resp, _, err := t.httpTree.executeHTTP(ctx, "push", relPath, http.MethodDelete, targetURL, hdrs, nil, false, "MaxFileBytes", t.Bounds().MaxFileBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusLocked {
		if lock != nil {
			lock.Lost = true
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &CarrierFailureError{
			Operation:     "push",
			Phase:         "delete",
			Destination:   t.httpTree.redactedBase(),
			Method:        http.MethodDelete,
			Path:          relPath,
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("DELETE %q failed with HTTP %d", relPath, resp.StatusCode),
		}
	}
	if lock != nil && lock.Path == relPath {
		lock.Deleted = true
	}
	return nil
}

// CleanupLock releases lock on ending using a bounded cleanup context even
// after caller cancellation, removing an unused lock-created placeholder via
// token-conditioned `DELETE` while valid and never deleting an existing or
// possibly updated (`PutAttempted`) resource.
func (t *WebDAVTree) CleanupLock(parentCtx context.Context, lock *WebDAVLock) *LockCleanupResidue {
	if lock == nil || lock.Deleted || lock.token == "" {
		return nil
	}
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), davCleanupTimeout)
	defer cancel()

	now := time.Now()
	rem := lock.RemainingLifetime(now)

	// Unused LOCK-created placeholder cleanup:
	if lock.CreatedByLock && !lock.PutAttempted {
		if lock.Lost || rem <= 0 {
			return &LockCleanupResidue{
				Path:              lock.Path,
				RemainingLifetime: rem,
				PlaceholderLeft:   true,
				Reason:            "lock lost or expired before unused LOCK-created placeholder could be removed",
			}
		}
		if dErr := t.Delete(cleanCtx, lock.Path, lock); dErr == nil {
			// Acknowledged DELETE removed both the placeholder resource and its lock!
			return nil
		} else {
			// Attempt UNLOCK as fallback and report placeholder residue!
			uErr := t.unlockRaw(cleanCtx, lock)
			return &LockCleanupResidue{
				Path:              lock.Path,
				RemainingLifetime: lock.RemainingLifetime(time.Now()),
				PlaceholderLeft:   true,
				Reason:            "failed to DELETE unused LOCK-created placeholder",
				Err:               cmp.Or(dErr, uErr),
			}
		}
	}

	if err := t.unlockRaw(cleanCtx, lock); err != nil {
		return &LockCleanupResidue{
			Path:              lock.Path,
			RemainingLifetime: lock.RemainingLifetime(time.Now()),
			Reason:            "UNLOCK failed",
			Err:               err,
		}
	}
	return nil
}

func (t *WebDAVTree) unlockRaw(ctx context.Context, lock *WebDAVLock) error {
	targetURL, err := t.buildTargetURL(lock.Path, false)
	if err != nil {
		return err
	}
	hdrs := make(http.Header)
	hdrs.Set("Lock-Token", "<"+lock.token+">")
	resp, _, err := t.httpTree.executeHTTP(ctx, "push", lock.Path, "UNLOCK", targetURL, hdrs, nil, false, "MaxFileBytes", t.Bounds().MaxFileBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &CarrierFailureError{
			Operation:     "push",
			Phase:         "unlock",
			Destination:   t.httpTree.redactedBase(),
			Method:        "UNLOCK",
			Path:          lock.Path,
			HTTPStatus:    resp.StatusCode,
			HasHTTPStatus: true,
			Reason:        fmt.Sprintf("UNLOCK %q failed with HTTP %d", lock.Path, resp.StatusCode),
		}
	}
	lock.Deleted = true
	return nil
}

// --- Bounded namespace-aware DAV XML decoders ---

type davMultiStatus struct {
	responses []davResponse
}

type davResponse struct {
	href       string
	statusCode int
	hasStatus  bool
	propstats  []davPropstat
}

type davPropstat struct {
	statusCode            int
	hasStatus             bool
	hasProp               bool
	isCollection          bool
	hasExclusiveWriteLock bool
}

func (ps davPropstat) statusOK() bool {
	if !ps.hasStatus {
		return true
	}
	return ps.statusCode >= 200 && ps.statusCode < 300
}

func (r davResponse) classifyResourceType() (isCol bool, ok bool, failedCode int) {
	if r.hasStatus && (r.statusCode < 200 || r.statusCode >= 300) {
		return false, false, r.statusCode
	}
	for _, ps := range r.propstats {
		if ps.statusOK() && ps.hasProp {
			return ps.isCollection, true, 0
		}
	}
	for _, ps := range r.propstats {
		if !ps.statusOK() {
			return false, false, ps.statusCode
		}
	}
	if len(r.propstats) == 0 && (!r.hasStatus || (r.statusCode >= 200 && r.statusCode < 300)) {
		return false, false, r.statusCode
	}
	return false, false, 0
}

func parseHTTPStatusLineCode(line string) (int, bool) {
	// "HTTP/1.1 200 OK"
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return 0, false
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil || code < 100 || code > 599 {
		return 0, false
	}
	return code, true
}

func parseDAVMultiStatus(xmlBytes []byte, maxBytes int64, maxDepth, maxResponses int, dest, relPath string) (davMultiStatus, error) {
	if int64(len(xmlBytes)) > maxBytes {
		return davMultiStatus{}, &CarrierFailureError{
			Operation:   "list",
			Phase:       "xml",
			Destination: dest,
			Path:        relPath,
			Bound:       "MaxXMLBytes",
			Limit:       maxBytes,
			Observed:    int64(len(xmlBytes)),
		}
	}
	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	dec.Entity = map[string]string{}

	var (
		out         davMultiStatus
		stack       []xml.Name
		sawRoot     bool
		curResp     *davResponse
		curPropstat *davPropstat
		lockExcl    bool
		lockWrite   bool
		inLockEntry bool
		charBuf     strings.Builder
	)

	pathEndsWith := func(names ...string) bool {
		if len(stack) < len(names) {
			return false
		}
		tail := stack[len(stack)-len(names):]
		for i, want := range names {
			if tail[i].Space != davNamespace || tail[i].Local != want {
				return false
			}
		}
		return true
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return davMultiStatus{}, &CarrierFailureError{
				Operation:   "list",
				Phase:       "xml",
				Destination: dest,
				Path:        relPath,
				Reason:      "malformed DAV multistatus XML",
				Cause:       err,
			}
		}

		switch v := tok.(type) {
		case xml.Directive:
			// Refuse DOCTYPE with ENTITY declarations!
			upper := strings.ToUpper(string(v))
			if strings.Contains(upper, "ENTITY") || strings.Contains(upper, "SYSTEM") || strings.Contains(upper, "PUBLIC") {
				return davMultiStatus{}, &CarrierFailureError{
					Operation:   "list",
					Phase:       "xml",
					Destination: dest,
					Path:        relPath,
					Reason:      "external or custom XML DTD entities are forbidden in DAV responses",
				}
			}

		case xml.StartElement:
			stack = append(stack, v.Name)
			if len(stack) > maxDepth {
				return davMultiStatus{}, &CarrierFailureError{
					Operation:   "list",
					Phase:       "xml",
					Destination: dest,
					Path:        relPath,
					Bound:       "MaxXMLDepth",
					Limit:       int64(maxDepth),
					Observed:    int64(len(stack)),
				}
			}
			charBuf.Reset()
			if len(stack) == 1 {
				if v.Name.Space != davNamespace || v.Name.Local != "multistatus" {
					return davMultiStatus{}, &CarrierFailureError{
						Operation:   "list",
						Phase:       "xml",
						Destination: dest,
						Path:        relPath,
						Reason:      fmt.Sprintf("unexpected DAV XML root <%s %s>, want DAV:multistatus", v.Name.Space, v.Name.Local),
					}
				}
				sawRoot = true
			}
			if pathEndsWith("multistatus", "response") && len(stack) == 2 {
				if len(out.responses)+1 > maxResponses {
					return davMultiStatus{}, &CarrierFailureError{
						Operation:   "list",
						Phase:       "xml",
						Destination: dest,
						Path:        relPath,
						Bound:       "MaxXMLResponses",
						Limit:       int64(maxResponses),
						Observed:    int64(len(out.responses) + 1),
					}
				}
				out.responses = append(out.responses, davResponse{})
				curResp = &out.responses[len(out.responses)-1]
			} else if curResp != nil && pathEndsWith("response", "propstat") && len(stack) == 3 {
				curResp.propstats = append(curResp.propstats, davPropstat{})
				curPropstat = &curResp.propstats[len(curResp.propstats)-1]
			} else if curPropstat != nil && pathEndsWith("propstat", "prop") && len(stack) == 4 {
				curPropstat.hasProp = true
			} else if curPropstat != nil && pathEndsWith("prop", "resourcetype", "collection") {
				curPropstat.isCollection = true
			} else if curPropstat != nil && pathEndsWith("prop", "supportedlock", "lockentry") {
				inLockEntry = true
				lockExcl = false
				lockWrite = false
			} else if inLockEntry && pathEndsWith("lockentry", "lockscope", "exclusive") {
				lockExcl = true
			} else if inLockEntry && pathEndsWith("lockentry", "locktype", "write") {
				lockWrite = true
			}

		case xml.CharData:
			charBuf.Write(v)

		case xml.EndElement:
			text := strings.TrimSpace(charBuf.String())
			if curResp != nil && pathEndsWith("response", "href") && len(stack) == 3 && curResp.href == "" {
				curResp.href = text
			} else if curResp != nil && pathEndsWith("response", "status") && len(stack) == 3 {
				code, ok := parseHTTPStatusLineCode(text)
				if !ok {
					return davMultiStatus{}, &CarrierFailureError{
						Operation:   "list",
						Phase:       "xml",
						Destination: dest,
						Path:        relPath,
						Reason:      "malformed DAV response status line",
					}
				}
				curResp.statusCode = code
				curResp.hasStatus = true
			} else if curPropstat != nil && pathEndsWith("propstat", "status") && len(stack) == 4 {
				code, ok := parseHTTPStatusLineCode(text)
				if !ok {
					return davMultiStatus{}, &CarrierFailureError{
						Operation:   "list",
						Phase:       "xml",
						Destination: dest,
						Path:        relPath,
						Reason:      "malformed DAV propstat status line",
					}
				}
				curPropstat.statusCode = code
				curPropstat.hasStatus = true
			} else if inLockEntry && pathEndsWith("supportedlock", "lockentry") {
				if lockExcl && lockWrite && curPropstat != nil {
					curPropstat.hasExclusiveWriteLock = true
				}
				inLockEntry = false
			} else if pathEndsWith("response", "propstat") && len(stack) == 3 {
				curPropstat = nil
			} else if pathEndsWith("multistatus", "response") && len(stack) == 2 {
				curResp = nil
			}
			stack = stack[:len(stack)-1]
			charBuf.Reset()
		}
	}

	if !sawRoot {
		return davMultiStatus{}, &CarrierFailureError{
			Operation:   "list",
			Phase:       "xml",
			Destination: dest,
			Path:        relPath,
			Reason:      "empty DAV multistatus XML body",
		}
	}
	return out, nil
}

type parsedDAVLock struct {
	token   string
	timeout time.Duration
}

func parseDAVLockDiscovery(xmlBytes []byte, headerToken string, maxBytes int64, maxDepth int, dest, relPath string) (parsedDAVLock, error) {
	if int64(len(xmlBytes)) > maxBytes {
		return parsedDAVLock{}, &CarrierFailureError{
			Operation:   "push",
			Phase:       "lock-xml",
			Destination: dest,
			Path:        relPath,
			Bound:       "MaxXMLBytes",
			Limit:       maxBytes,
			Observed:    int64(len(xmlBytes)),
		}
	}
	var token string
	if headerToken != "" {
		trimmed := strings.TrimSpace(headerToken)
		if strings.HasPrefix(trimmed, "<") && strings.HasSuffix(trimmed, ">") {
			token = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
		}
	}

	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	dec.Entity = map[string]string{}

	var (
		stack   []xml.Name
		sawProp bool
		timeout time.Duration
		charBuf strings.Builder
	)

	pathEndsWith := func(names ...string) bool {
		if len(stack) < len(names) {
			return false
		}
		tail := stack[len(stack)-len(names):]
		for i, want := range names {
			if tail[i].Space != davNamespace || tail[i].Local != want {
				return false
			}
		}
		return true
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return parsedDAVLock{}, &CarrierFailureError{
				Operation:   "push",
				Phase:       "lock-xml",
				Destination: dest,
				Path:        relPath,
				Reason:      "malformed DAV lockdiscovery XML",
				Cause:       err,
			}
		}
		switch v := tok.(type) {
		case xml.Directive:
			upper := strings.ToUpper(string(v))
			if strings.Contains(upper, "ENTITY") || strings.Contains(upper, "SYSTEM") || strings.Contains(upper, "PUBLIC") {
				return parsedDAVLock{}, &CarrierFailureError{
					Operation:   "push",
					Phase:       "lock-xml",
					Destination: dest,
					Path:        relPath,
					Reason:      "external XML entities forbidden in DAV lockdiscovery",
				}
			}
		case xml.StartElement:
			stack = append(stack, v.Name)
			if len(stack) > maxDepth {
				return parsedDAVLock{}, &CarrierFailureError{
					Operation:   "push",
					Phase:       "lock-xml",
					Destination: dest,
					Path:        relPath,
					Bound:       "MaxXMLDepth",
					Limit:       int64(maxDepth),
					Observed:    int64(len(stack)),
				}
			}
			if len(stack) == 1 && v.Name.Space == davNamespace && v.Name.Local == "prop" {
				sawProp = true
			}
			charBuf.Reset()
		case xml.CharData:
			charBuf.Write(v)
		case xml.EndElement:
			text := strings.TrimSpace(charBuf.String())
			if pathEndsWith("activelock", "locktoken", "href") && token == "" && text != "" {
				token = text
			} else if pathEndsWith("activelock", "timeout") && timeout == 0 {
				// "Second-600"
				if strings.HasPrefix(text, "Second-") {
					if secs, sErr := strconv.ParseInt(strings.TrimPrefix(text, "Second-"), 10, 64); sErr == nil && secs > 0 {
						timeout = time.Duration(secs) * time.Second
					}
				}
			}
			stack = stack[:len(stack)-1]
			charBuf.Reset()
		}
	}

	if !sawProp || token == "" {
		return parsedDAVLock{}, &CarrierFailureError{
			Operation:   "push",
			Phase:       "lock-xml",
			Destination: dest,
			Path:        relPath,
			Reason:      "DAV LOCK reply missing prop root or lock token",
		}
	}
	return parsedDAVLock{token: token, timeout: timeout}, nil
}

// --- WebDAV Push Engine ---

// WebDAVTarget provides confined read-by-path, directory listing, collection
// creation, exclusive write locking, and atomic object/reference mutations
// required by [PushWebDAV], satisfied implicitly by [*WebDAVTree].
type WebDAVTarget interface {
	PathReader
	BaseURL() string
	CheckExclusiveWriteLockSupport(ctx context.Context) error
	ListDirectory(ctx context.Context, relDir string) ([]WebDAVEntry, error)
	ListRecursive(ctx context.Context, relDir string) ([]string, error)
	MakeCollection(ctx context.Context, relDir string) error
	AcquireLock(ctx context.Context, relPath string, owner string, ownerIsEmail bool, timeoutSeconds int) (*WebDAVLock, error)
	RefreshLock(ctx context.Context, lock *WebDAVLock, timeoutSeconds int) error
	CleanupLock(parentCtx context.Context, lock *WebDAVLock) *LockCleanupResidue
	Put(ctx context.Context, relPath string, payload []byte, lock *WebDAVLock) error
	Move(ctx context.Context, srcRelPath, dstRelPath string) error
	Delete(ctx context.Context, relPath string, lock *WebDAVLock) error
}

// PushSpec describes one requested WebDAV reference update or deletion.
type PushSpec struct {
	RawSpec     string
	SourceID    object.ID
	RemoteRef   string
	Delete      bool
	ForceDelete bool
	Force       bool
	// Expect optionally specifies the expected prior remote target ID under the
	// WebDAV lock. When set to an absent or null ID (such as opt.Of(object.ID{})
	// or opt.Of(object.NullID(format))), the remote reference must be absent;
	// when set to a non-null ID, the remote reference must resolve to that ID.
	Expect opt.Val[object.ID]
}

func (sp PushSpec) expectedState() (hasExpected, expectAbsent bool, expectedID object.ID) {
	if !sp.Expect.IsSet() {
		return false, false, object.ID{}
	}
	id := sp.Expect.ValueOrZero()
	if !id.IsSet() || id.IsNull() {
		return true, true, id
	}
	return true, false, id
}

// PushOptions configures [PushWebDAV] using plain scalar fields paired with
// [DefaultPushOptions].
type PushOptions struct {
	Tree                 WebDAVTarget
	Format               object.Format
	LocalObjects         object.Reader
	LocalRefs            ReferenceSource
	Specs                []PushSpec
	PushAllBranches      bool
	CheckAllObjects      bool
	RequireFastForward   bool
	Force                bool
	DryRun               bool
	Atomic               bool
	PushOptions          []string
	SignCert             bool
	ForceWithLease       bool
	LockOwner            string
	LockOwnerIsEmail     bool
	LockTimeout          time.Duration
	LockRefreshThreshold time.Duration
	DecodeBounds         DecodeBounds
	Events               EventSink
}

// DefaultPushOptions returns standard [PushOptions] (`RequireFastForward: true`,
// 600s lock timeout, 30s refresh threshold, and standard decode bounds).
func DefaultPushOptions() PushOptions {
	return PushOptions{
		RequireFastForward:   true,
		LockTimeout:          defaultDAVLockTimeoutSeconds * time.Second,
		LockRefreshThreshold: defaultDAVLockRefreshSeconds * time.Second,
		DecodeBounds:         DefaultDecodeBounds(),
	}
}

// PushResult reports the static delivery mode, per-reference outcomes, sent
// object IDs, whether `info/refs` was regenerated, and any lock-cleanup residue
// produced by [PushWebDAV].
type PushResult struct {
	StaticDelivery           bool
	DryRun                   bool
	Format                   object.Format
	Outcomes                 []PushRefOutcome
	SentObjectIDs            []object.ID
	InfoRefsExisted          bool
	AdvertisementRegenerated bool
	LockCleanup              []LockCleanupResidue
}

type remoteRefState struct {
	Name      reference.Name
	ID        object.ID
	PeeledID  object.ID
	HasPeeled bool
	HasLoose  bool
	HasPacked bool
	IsSym     bool
	SymTarget reference.Name
}

// PushWebDAV executes a leased-lock WebDAV push without launching
// `git-http-push` or mutating local objects, references, configuration, or
// worktrees.
func PushWebDAV(ctx context.Context, opts PushOptions) (PushResult, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in PushWebDAV is misuse")
	}

	// 1. Format-mismatch precedence!
	var expectedFmt object.Format
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &InvalidOptionsError{
				Field:  "Format",
				Value:  opts.Format.String(),
				Reason: "unknown object format",
			}
		}
		expectedFmt = opts.Format
	}
	if opts.LocalObjects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.LocalObjects); ok && f.Format().Valid() {
			if expectedFmt.Valid() && expectedFmt != f.Format() {
				return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &object.FormatMismatchError{Expected: expectedFmt, Actual: f.Format()}
			}
			expectedFmt = f.Format()
		}
	}
	if opts.LocalRefs != nil {
		if f, ok := reference.UnwrapAs[object.Formatter](opts.LocalRefs); ok && f.Format().Valid() {
			if expectedFmt.Valid() && expectedFmt != f.Format() {
				return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &object.FormatMismatchError{Expected: expectedFmt, Actual: f.Format()}
			}
			expectedFmt = f.Format()
		}
	}
	for _, sp := range opts.Specs {
		if sp.SourceID.IsSet() && expectedFmt.Valid() && sp.SourceID.Format() != expectedFmt {
			return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &object.FormatMismatchError{Expected: expectedFmt, Actual: sp.SourceID.Format(), ID: sp.SourceID}
		}
		if sp.Expect.IsSet() {
			eid := sp.Expect.ValueOrZero()
			if eid.IsSet() && expectedFmt.Valid() && eid.Format() != expectedFmt {
				return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &object.FormatMismatchError{Expected: expectedFmt, Actual: eid.Format(), ID: eid}
			}
		}
	}

	// 2. Invalid options checks!
	if err := validateDecodeBounds(opts.DecodeBounds); err != nil {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, err
	}
	if opts.Tree == nil {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &InvalidOptionsError{Field: "Tree", Reason: "PushWebDAV requires non-nil WebDAVTarget"}
	}
	if opts.LocalObjects == nil {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &InvalidOptionsError{Field: "LocalObjects", Reason: "PushWebDAV requires non-nil LocalObjects"}
	}
	if opts.PushAllBranches && opts.LocalRefs == nil {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &InvalidOptionsError{Field: "LocalRefs", Reason: "PushAllBranches requires non-nil LocalRefs"}
	}
	if !opts.DryRun && opts.LockTimeout <= 0 {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &InvalidOptionsError{
			Field:  "LockTimeout",
			Value:  opts.LockTimeout.String(),
			Reason: "LockTimeout must be positive",
		}
	}
	if opts.LockRefreshThreshold < 0 {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &InvalidOptionsError{
			Field:  "LockRefreshThreshold",
			Value:  opts.LockRefreshThreshold.String(),
			Reason: "LockRefreshThreshold must be non-negative",
		}
	}

	destRedacted := urlpolicy.RedactURL(strings.TrimRight(opts.Tree.BaseURL(), "/"))

	// 3. Unsupported push features fail BEFORE DAV mutation!
	if opts.Atomic {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &CapabilityMissingError{
			Operation:   "push",
			Destination: destRedacted,
			Feature:     "atomic",
			Reason:      "WebDAV push does not support atomic multi-ref transactions",
		}
	}
	if len(opts.PushOptions) > 0 {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &CapabilityMissingError{
			Operation:   "push",
			Destination: destRedacted,
			Feature:     "push-options",
			Reason:      "WebDAV push does not support push options",
		}
	}
	if opts.SignCert {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &CapabilityMissingError{
			Operation:   "push",
			Destination: destRedacted,
			Feature:     "push-cert",
			Reason:      "WebDAV push does not support signed push certificates",
		}
	}
	if opts.ForceWithLease {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, &CapabilityMissingError{
			Operation:   "push",
			Destination: destRedacted,
			Feature:     "force-with-lease",
			Reason:      "WebDAV push does not support force-with-lease",
		}
	}

	// 4. Cancellation check BEFORE contact!
	if err := ctx.Err(); err != nil {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, err
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	checkAllObjects := opts.CheckAllObjects || opts.PushAllBranches
	timeoutSecs := max(1, int(opts.LockTimeout/time.Second))
	refreshThreshold := opts.LockRefreshThreshold

	var activeLocks []*WebDAVLock
	var cleanupResidues []LockCleanupResidue
	cleanupAllLocks := func() {
		for i := len(activeLocks) - 1; i >= 0; i-- {
			if res := opts.Tree.CleanupLock(ctx, activeLocks[i]); res != nil {
				cleanupResidues = append(cleanupResidues, *res)
			}
		}
		activeLocks = nil
	}
	defer cleanupAllLocks()

	// 5. In modifying mode, require DAV exclusive write lock support BEFORE
	// mutation!
	if !opts.DryRun {
		if err := opts.Tree.CheckExclusiveWriteLockSupport(ctx); err != nil {
			return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, err
		}
	}

	// 6. Probe `info/refs`, and in modifying mode lock an existing `info/refs`
	// BEFORE listing & updating refs!
	var infoRefsLock *WebDAVLock
	infoRefsBytes, infoErr := opts.Tree.ReadPath(ctx, "info/refs")
	infoRefsExisted := false
	if infoErr != nil {
		if !errors.Is(infoErr, ErrNoEntry) {
			return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, infoErr
		}
	} else {
		infoRefsExisted = true
		if decodedInfo, dErr := DecodeInfoRefs(ctx, expectedFmt, bytes.NewReader(infoRefsBytes), opts.DecodeBounds); dErr != nil {
			return PushResult{StaticDelivery: true, DryRun: opts.DryRun}, dErr
		} else if !expectedFmt.Valid() {
			expectedFmt = decodedInfo.Format
		}
	}
	if !expectedFmt.Valid() {
		expectedFmt = object.SHA1
	}

	if !opts.DryRun && infoRefsExisted {
		lck, lErr := opts.Tree.AcquireLock(ctx, "info/refs", opts.LockOwner, opts.LockOwnerIsEmail, timeoutSecs)
		if lErr != nil {
			return PushResult{StaticDelivery: true, InfoRefsExisted: true, Format: expectedFmt}, lErr
		}
		if lck.CreatedByLock {
			// info/refs vanished before LOCK; treat as initially absent and remove placeholder!
			infoRefsExisted = false
			if res := opts.Tree.CleanupLock(ctx, lck); res != nil {
				cleanupResidues = append(cleanupResidues, *res)
			}
		} else {
			infoRefsLock = lck
			activeLocks = append(activeLocks, lck)
		}
	}

	// 7. Read `packed-refs`, recursive `refs/` loose files, `HEAD`, and advertised
	// pack indexes!
	inv, packedFile, hadPackedFile, err := loadRemoteWebDAVRefs(ctx, opts.Tree, expectedFmt, opts.DecodeBounds)
	if err != nil {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, err
	}
	headSymChain, headTargetID, headIsSym, err := loadRemoteWebDAVHead(ctx, opts.Tree, expectedFmt, inv, opts.DecodeBounds)
	if err != nil {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, err
	}
	remotePackIndexes, err := loadRemoteWebDAVPackIndexes(ctx, opts.Tree, expectedFmt, opts.DecodeBounds)
	if err != nil {
		return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, err
	}

	// 8. Expand specs (including `PushAllBranches`).
	specs := slices.Clone(opts.Specs)
	if opts.PushAllBranches {
		if err := opts.LocalRefs.Each(noFetchCtx, "refs/heads/", func(r reference.Ref) error {
			if !strings.HasPrefix(r.Name, "refs/heads/") || r.Broken || !r.Value.IsDirect() {
				return nil
			}
			specs = append(specs, PushSpec{
				RawSpec:   r.Name + ":" + r.Name,
				SourceID:  r.Value.TargetID(),
				RemoteRef: r.Name,
				Force:     opts.Force,
			})
			return nil
		}); err != nil {
			return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, err
		}
	}

	// 9. Classify each spec!
	type plannedRefOp struct {
		outcome     PushRefOutcome
		spec        PushSpec
		resolvedRef reference.Name
		hadOld      bool
		oldID       object.ID
		actionable  bool
	}
	plans := make([]plannedRefOp, len(specs))

	for i, sp := range specs {
		if sp.Delete {
			matchedName, matchReason := matchRemoteRefForDelete(sp.RemoteRef, inv)
			hasExp, expAbsent, expID := sp.expectedState()
			if matchReason != "" {
				var fakeName reference.Name
				if n, nErr := reference.NewName(sp.RemoteRef); nErr == nil {
					fakeName = n
				} else if n, nErr := reference.NewName("refs/heads/" + strings.TrimPrefix(sp.RemoteRef, "/")); nErr == nil {
					fakeName = n
				}
				if hasExp && matchReason == "no match" && !expAbsent {
					return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, &ExpectationMismatchError{
						Destination: destRedacted,
						Ref:         fakeName,
						ExpectedID:  expID,
						WantAbsent:  false,
						WasAbsent:   true,
						Reason:      "remote reference does not match expected value",
					}
				}
				plans[i] = plannedRefOp{
					spec: sp,
					outcome: PushRefOutcome{
						RemoteRef: fakeName,
						RawSpec:   sp.RawSpec,
						Delete:    true,
						Forced:    sp.ForceDelete || opts.Force,
						Status:    PushRefRejected,
						Reason:    matchReason,
					},
				}
				continue
			}
			curState := inv[matchedName.String()]
			if hasExp && (expAbsent || curState.ID != expID) {
				return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, &ExpectationMismatchError{
					Destination: destRedacted,
					Ref:         matchedName,
					ExpectedID:  expID,
					WantAbsent:  expAbsent,
					ObservedID:  curState.ID,
					WasAbsent:   false,
					Reason:      "remote reference does not match expected value",
				}
			}
			// require symbolic HEAD and refuse deleting any ref along HEAD's symbolic
			// chain!
			if !headIsSym || slices.Contains(headSymChain, matchedName) {
				plans[i] = plannedRefOp{
					spec:        sp,
					resolvedRef: matchedName,
					outcome: PushRefOutcome{
						RemoteRef: matchedName,
						RawSpec:   sp.RawSpec,
						OldID:     curState.ID,
						HadOld:    true,
						Delete:    true,
						Forced:    sp.ForceDelete || opts.Force,
						Status:    PushRefRejected,
						Reason:    "cannot remove",
					},
				}
				continue
			}
			// Safe deletion requires locally held commit tips and deleted tip ancestor of remote HEAD!
			forcedDel := sp.ForceDelete || sp.Force || opts.Force
			if opts.RequireFastForward && !forcedDel {
				okSafe, safeReason, sErr := checkSafeDeleteAncestry(noFetchCtx, opts.LocalObjects, curState.ID, headTargetID)
				if sErr != nil {
					return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, sErr
				}
				if !okSafe {
					plans[i] = plannedRefOp{
						spec:        sp,
						resolvedRef: matchedName,
						outcome: PushRefOutcome{
							RemoteRef: matchedName,
							RawSpec:   sp.RawSpec,
							OldID:     curState.ID,
							HadOld:    true,
							Delete:    true,
							Status:    PushRefRejected,
							Reason:    safeReason,
						},
					}
					continue
				}
			}
			plans[i] = plannedRefOp{
				spec:        sp,
				resolvedRef: matchedName,
				hadOld:      true,
				oldID:       curState.ID,
				actionable:  true,
				outcome: PushRefOutcome{
					RemoteRef: matchedName,
					RawSpec:   sp.RawSpec,
					OldID:     curState.ID,
					HadOld:    true,
					Delete:    true,
					Forced:    forcedDel,
					Status:    PushRefUnattempt,
				},
			}
			continue
		}

		// Reference creation or replacement:
		if !isValidAdvertisedRefName(sp.RemoteRef) {
			return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, &InvalidOptionsError{
				Field:  "Specs.RemoteRef",
				Value:  sp.RemoteRef,
				Reason: "invalid remote reference name",
			}
		}
		refName := reference.MustNewName(sp.RemoteRef)
		if !sp.SourceID.IsSet() || sp.SourceID.IsNull() {
			return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, &InvalidOptionsError{
				Field:  "Specs.SourceID",
				Value:  sp.SourceID.String(),
				Reason: "non-delete PushSpec requires non-null SourceID",
			}
		}
		if _, err := opts.LocalObjects.Object(noFetchCtx, sp.SourceID); err != nil {
			return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, err
		}

		curState, exists := inv[refName.String()]
		forced := sp.Force || opts.Force

		hasExp, expAbsent, expID := sp.expectedState()
		if hasExp && ((expAbsent && exists) || (!expAbsent && (!exists || curState.ID != expID))) {
			return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, &ExpectationMismatchError{
				Destination: destRedacted,
				Ref:         refName,
				ExpectedID:  expID,
				WantAbsent:  expAbsent,
				ObservedID:  curState.ID,
				WasAbsent:   !exists,
				Reason:      "remote reference does not match expected value",
			}
		}

		if exists && curState.ID.IsSet() && curState.ID == sp.SourceID {
			plans[i] = plannedRefOp{
				spec:        sp,
				resolvedRef: refName,
				hadOld:      true,
				oldID:       curState.ID,
				outcome: PushRefOutcome{
					RemoteRef: refName,
					RawSpec:   sp.RawSpec,
					OldID:     curState.ID,
					HadOld:    true,
					NewID:     sp.SourceID,
					Forced:    forced,
					Status:    PushRefUpToDate,
					Reason:    "up to date",
				},
			}
			continue
		}

		if opts.RequireFastForward && exists && !forced {
			isFF := false
			if curState.ID.IsSet() {
				var ffErr error
				isFF, ffErr = isCommitAncestor(noFetchCtx, opts.LocalObjects, curState.ID, sp.SourceID)
				if ffErr != nil {
					return PushResult{StaticDelivery: true, DryRun: opts.DryRun, Format: expectedFmt, InfoRefsExisted: infoRefsExisted}, ffErr
				}
			}
			if !isFF {
				plans[i] = plannedRefOp{
					spec:        sp,
					resolvedRef: refName,
					hadOld:      true,
					oldID:       curState.ID,
					outcome: PushRefOutcome{
						RemoteRef: refName,
						RawSpec:   sp.RawSpec,
						OldID:     curState.ID,
						HadOld:    true,
						NewID:     sp.SourceID,
						Status:    PushRefRejected,
						Reason:    "non-fast-forward",
					},
				}
				continue
			}
		}

		plans[i] = plannedRefOp{
			spec:        sp,
			resolvedRef: refName,
			hadOld:      exists,
			oldID:       curState.ID,
			actionable:  true,
			outcome: PushRefOutcome{
				RemoteRef: refName,
				RawSpec:   sp.RawSpec,
				OldID:     curState.ID,
				HadOld:    exists,
				NewID:     sp.SourceID,
				Forced:    forced,
				Status:    PushRefUnattempt,
			},
		}
	}

	for i := range plans {
		if opts.DryRun && plans[i].actionable {
			plans[i].outcome.Status = PushRefDryRun
			plans[i].outcome.Reason = "dry-run"
		}
		emitStaticEvent(opts.Events, Event{
			Kind:        EventRefClassified,
			Operation:   "push",
			Phase:       "classify",
			Destination: destRedacted,
			Path:        plans[i].outcome.RemoteRef.String(),
			ID:          plans[i].outcome.NewID,
			Notice:      plans[i].outcome.Status.String(),
		})
	}

	// 10. Dry-run returns immediately without LOCK, MKCOL, PUT, MOVE, or DELETE!
	if opts.DryRun {
		outcomes := make([]PushRefOutcome, len(plans))
		hasRejection := false
		for i, pl := range plans {
			outcomes[i] = pl.outcome
			if pl.outcome.Status == PushRefRejected {
				hasRejection = true
			}
		}
		res := PushResult{
			StaticDelivery:  true,
			DryRun:          true,
			Format:          expectedFmt,
			Outcomes:        outcomes,
			InfoRefsExisted: infoRefsExisted,
		}
		if hasRejection {
			return res, &PushRejectedError{
				Destination: destRedacted,
				Outcomes:    slices.Clone(outcomes),
				Reason:      firstRejectionReason(outcomes),
			}
		}
		return res, nil
	}

	// 11. Execute actionable updates and deletions under per-ref locks!
	var sentObjects []object.ID
	sentSet := make(map[object.ID]bool)
	remoteLooseObjects := make(map[object.ID]bool)
	listedFanout := make(map[string]bool)
	anyApplied := false

	buildOutcomesSnapshot := func() []PushRefOutcome {
		out := make([]PushRefOutcome, len(plans))
		for i, pl := range plans {
			out[i] = pl.outcome
		}
		return out
	}

	tryRegenerateInfoRefs := func(allowCleanupCtx bool) (bool, error) {
		if !infoRefsExisted || !anyApplied {
			return false, nil
		}
		if infoRefsLock == nil {
			for i := range plans {
				if plans[i].outcome.Status == PushRefApplied {
					plans[i].outcome.AdvertisementStale = true
				}
			}
			return false, &CarrierFailureError{
				Operation:   "push",
				Phase:       "info-refs",
				Destination: destRedacted,
				Path:        "info/refs",
				Reason:      "missing WebDAV lock on info/refs",
			}
		}
		regenCtx := ctx
		var cancelRegen context.CancelFunc
		if allowCleanupCtx && regenCtx.Err() != nil {
			regenCtx, cancelRegen = context.WithTimeout(context.WithoutCancel(ctx), davCleanupTimeout)
			defer cancelRegen()
		}
		regenNoFetchCtx := promisor.WithoutFetch(regenCtx)
		newInfoBytes, advErr := regenerateWebDAVInfoRefs(regenNoFetchCtx, expectedFmt, inv, opts.LocalObjects, opts.Tree, opts.DecodeBounds)
		if advErr == nil {
			advErr = ensureFreshDAVLock(regenCtx, opts.Tree, infoRefsLock, refreshThreshold, timeoutSecs)
		}
		if advErr == nil {
			advErr = opts.Tree.Put(regenCtx, "info/refs", newInfoBytes, infoRefsLock)
		}
		if advErr != nil {
			for i := range plans {
				if plans[i].outcome.Status == PushRefApplied {
					plans[i].outcome.AdvertisementStale = true
				}
			}
			return false, advErr
		}
		return true, nil
	}

	finishAfterMutationFailure := func(mutErr error) (PushResult, error) {
		advRegen, _ := tryRegenerateInfoRefs(true)
		cleanupAllLocks()
		outcomes := buildOutcomesSnapshot()
		var cf *CarrierFailureError
		if errors.As(mutErr, &cf) {
			cf.Outcomes = slices.Clone(outcomes)
			cf.LockCleanup = slices.Clone(cleanupResidues)
		}
		return PushResult{
			StaticDelivery:           true,
			Format:                   expectedFmt,
			Outcomes:                 outcomes,
			SentObjectIDs:            sentObjects,
			InfoRefsExisted:          infoRefsExisted,
			AdvertisementRegenerated: advRegen,
			LockCleanup:              cleanupResidues,
		}, mutErr
	}

	for i := range plans {
		pl := &plans[i]
		if !pl.actionable {
			continue
		}
		if infoRefsLock != nil {
			if err := ensureFreshDAVLock(ctx, opts.Tree, infoRefsLock, refreshThreshold, timeoutSecs); err != nil {
				return finishAfterMutationFailure(err)
			}
		}

		refPath := pl.resolvedRef.String()
		// Ensure parent collection under `refs/...` exists before LOCK when creating a new ref!
		if !pl.hadOld {
			if slash := strings.LastIndexByte(refPath, '/'); slash > 0 {
				if mErr := opts.Tree.MakeCollection(ctx, refPath[:slash]); mErr != nil {
					pl.outcome.Status = PushRefFailed
					pl.outcome.Err = mErr
					return finishAfterMutationFailure(mErr)
				}
			}
		}

		refLock, lErr := opts.Tree.AcquireLock(ctx, refPath, opts.LockOwner, opts.LockOwnerIsEmail, timeoutSecs)
		if lErr != nil {
			var cf *CarrierFailureError
			if errors.As(lErr, &cf) && cf.HasHTTPStatus && (cf.HTTPStatus == http.StatusLocked || cf.HTTPStatus == http.StatusPreconditionFailed || cf.HTTPStatus == http.StatusConflict) {
				pl.outcome.Status = PushRefRejected
				pl.outcome.Reason = "lock error"
				pl.outcome.Err = lErr
				continue
			}
			pl.outcome.Status = PushRefFailed
			pl.outcome.Err = lErr
			return finishAfterMutationFailure(lErr)
		}
		activeLocks = append(activeLocks, refLock)

		// Reread and compare expected value under refLock!
		obsExists, obsID, obsHasLoose, obsErr := rereadRefUnderLock(ctx, opts.Tree, expectedFmt, pl.resolvedRef, refLock.CreatedByLock, packedFile)
		if obsErr != nil {
			pl.outcome.Status = PushRefFailed
			pl.outcome.Err = obsErr
			return finishAfterMutationFailure(obsErr)
		}

		wantAbsent := !pl.hadOld
		wantID := pl.oldID
		if hasExp, expAbsent, expID := pl.spec.expectedState(); hasExp {
			wantAbsent = expAbsent
			wantID = expID
		}
		if (wantAbsent && obsExists) || (!wantAbsent && (!obsExists || obsID != wantID)) {
			expMismatch := &ExpectationMismatchError{
				Destination: destRedacted,
				Ref:         pl.resolvedRef,
				ExpectedID:  wantID,
				WantAbsent:  wantAbsent,
				ObservedID:  obsID,
				WasAbsent:   !obsExists,
				Reason:      "remote reference value changed before lock acquisition",
			}
			pl.outcome.Status = PushRefRejected
			pl.outcome.Reason = "stale info"
			pl.outcome.Err = expMismatch
			return finishAfterMutationFailure(expMismatch)
		}

		if pl.spec.Delete {
			// Deletion:
			curInPacked := hasPackedRecord(packedFile, pl.resolvedRef)
			if curInPacked || hadPackedFile {
				// Re-check packed-refs under its own lock if the ref is in packed-refs!
				if curInPacked {
					packedLock, pLockErr := opts.Tree.AcquireLock(ctx, "packed-refs", opts.LockOwner, opts.LockOwnerIsEmail, timeoutSecs)
					if pLockErr != nil {
						pl.outcome.Status = PushRefFailed
						pl.outcome.Err = pLockErr
						return finishAfterMutationFailure(pLockErr)
					}
					activeLocks = append(activeLocks, packedLock)

					freshPackedRaw, fpErr := opts.Tree.ReadPath(ctx, "packed-refs")
					if fpErr != nil {
						pl.outcome.Status = PushRefFailed
						pl.outcome.Err = fpErr
						return finishAfterMutationFailure(fpErr)
					}
					freshPacked, parseErr := files.ParsePackedRefs(ctx, expectedFmt, freshPackedRaw, nil)
					if parseErr != nil {
						pl.outcome.Status = PushRefFailed
						pl.outcome.Err = parseErr
						return finishAfterMutationFailure(parseErr)
					}
					reExists, reID, reHasLoose, reErr := rereadRefUnderLock(ctx, opts.Tree, expectedFmt, pl.resolvedRef, refLock.CreatedByLock, freshPacked)
					if reErr != nil {
						pl.outcome.Status = PushRefFailed
						pl.outcome.Err = reErr
						return finishAfterMutationFailure(reErr)
					}
					obsHasLoose = reHasLoose
					if !reExists || reID != wantID {
						expMismatch := &ExpectationMismatchError{
							Destination: destRedacted,
							Ref:         pl.resolvedRef,
							ExpectedID:  wantID,
							ObservedID:  reID,
							WasAbsent:   !reExists,
							Reason:      "packed-refs value changed under lock",
						}
						pl.outcome.Status = PushRefRejected
						pl.outcome.Err = expMismatch
						return finishAfterMutationFailure(expMismatch)
					}

					filteredRecs := make([]files.PackedRecord, 0, len(freshPacked.Records))
					for _, rec := range freshPacked.Records {
						if rec.Name != pl.resolvedRef {
							filteredRecs = append(filteredRecs, rec)
						}
					}
					newPackedBytes, fErr := files.FormatPackedRefs(expectedFmt, filteredRecs, freshPacked.Traits.Peeled, freshPacked.Traits.FullyPeeled)
					if fErr != nil {
						pl.outcome.Status = PushRefFailed
						pl.outcome.Err = fErr
						return finishAfterMutationFailure(fErr)
					}
					if err := ensureFreshDAVLock(ctx, opts.Tree, packedLock, refreshThreshold, timeoutSecs); err != nil {
						pl.outcome.Status = PushRefFailed
						pl.outcome.Err = err
						return finishAfterMutationFailure(err)
					}
					if putErr := opts.Tree.Put(ctx, "packed-refs", newPackedBytes, packedLock); putErr != nil {
						pl.outcome.Status = PushRefUnknown
						pl.outcome.Err = putErr
						return finishAfterMutationFailure(putErr)
					}
					freshPacked.Records = filteredRecs
					packedFile = freshPacked
					pl.outcome.PackedRefsUpdated = true

					// Release packed-refs lock before deleting loose ref.
					if res := opts.Tree.CleanupLock(ctx, packedLock); res != nil {
						cleanupResidues = append(cleanupResidues, *res)
					}
				}
			}

			if obsHasLoose || refLock.CreatedByLock {
				if err := ensureFreshDAVLock(ctx, opts.Tree, refLock, refreshThreshold, timeoutSecs); err != nil {
					pl.outcome.Status = PushRefFailed
					pl.outcome.Err = err
					return finishAfterMutationFailure(err)
				}
				wasRealLoose := obsHasLoose && !refLock.CreatedByLock
				if delErr := opts.Tree.Delete(ctx, refPath, refLock); delErr != nil {
					pl.outcome.Status = PushRefUnknown
					pl.outcome.Err = delErr
					return finishAfterMutationFailure(delErr)
				}
				pl.outcome.LooseRefDeleted = wasRealLoose
			} else if res := opts.Tree.CleanupLock(ctx, refLock); res != nil {
				cleanupResidues = append(cleanupResidues, *res)
			}

			delete(inv, pl.resolvedRef.String())
			pl.outcome.Status = PushRefApplied
			pl.outcome.Reason = "deleted"
			anyApplied = true
			emitStaticEvent(opts.Events, Event{
				Kind:        EventRefUpdated,
				Operation:   "push",
				Phase:       "delete-ref",
				Destination: destRedacted,
				Path:        refPath,
			})
			continue
		}

		// Update / creation: transfer missing closure objects BEFORE updating ref!
		var excludedRemoteTips []object.ID
		if !checkAllObjects {
			for _, st := range inv {
				if st.ID.IsSet() && !st.ID.IsNull() {
					excludedRemoteTips = append(excludedRemoteTips, st.ID)
				}
			}
		}
		neededIDs, wErr := collectPushClosure(noFetchCtx, expectedFmt, opts.LocalObjects, pl.spec.SourceID, excludedRemoteTips, opts.Events, destRedacted)
		if wErr != nil {
			pl.outcome.Status = PushRefFailed
			pl.outcome.Err = wErr
			return finishAfterMutationFailure(wErr)
		}

		tokenSuffix, hErr := hashLockTokenSuffix(expectedFmt, refLock.token)
		if hErr != nil {
			pl.outcome.Status = PushRefFailed
			pl.outcome.Err = hErr
			return finishAfterMutationFailure(hErr)
		}

		for _, oid := range neededIDs {
			if sentSet[oid] || remoteObjectsContain(oid, remotePackIndexes, remoteLooseObjects) {
				continue
			}
			// Check fan-out collection via bounded PROPFIND once per `objects/<xx>`.
			relLoose, _ := loose.RelativePath(oid)
			fanoutDir := "objects/" + relLoose[:2]
			if !listedFanout[fanoutDir] {
				listedFanout[fanoutDir] = true
				entries, lErr := opts.Tree.ListDirectory(ctx, fanoutDir)
				if lErr != nil && !errors.Is(lErr, ErrNoEntry) {
					pl.outcome.Status = PushRefFailed
					pl.outcome.Err = lErr
					return finishAfterMutationFailure(lErr)
				}
				for _, ent := range entries {
					if !ent.IsCollection {
						hexCand := relLoose[:2] + ent.Name
						if parsedID, pErr := object.ParseID(expectedFmt, hexCand); pErr == nil {
							remoteLooseObjects[parsedID] = true
						}
					}
				}
				if remoteLooseObjects[oid] {
					continue
				}
			}

			if err := ensureFreshDAVLock(ctx, opts.Tree, refLock, refreshThreshold, timeoutSecs); err != nil {
				pl.outcome.Status = PushRefFailed
				pl.outcome.Err = err
				return finishAfterMutationFailure(err)
			}
			if infoRefsLock != nil {
				if err := ensureFreshDAVLock(ctx, opts.Tree, infoRefsLock, refreshThreshold, timeoutSecs); err != nil {
					pl.outcome.Status = PushRefFailed
					pl.outcome.Err = err
					return finishAfterMutationFailure(err)
				}
			}

			if mErr := opts.Tree.MakeCollection(ctx, fanoutDir); mErr != nil {
				pl.outcome.Status = PushRefFailed
				pl.outcome.Err = mErr
				return finishAfterMutationFailure(mErr)
			}

			localObj, oErr := opts.LocalObjects.Object(noFetchCtx, oid)
			if oErr != nil {
				pl.outcome.Status = PushRefFailed
				pl.outcome.Err = oErr
				return finishAfterMutationFailure(oErr)
			}
			rawPayload, rErr := object.ReadAll(noFetchCtx, localObj)
			if rErr != nil {
				pl.outcome.Status = PushRefFailed
				pl.outcome.Err = rErr
				return finishAfterMutationFailure(rErr)
			}
			zlibBytes, eErr := loose.EncodeBytes(localObj.Kind(), rawPayload)
			if eErr != nil {
				pl.outcome.Status = PushRefFailed
				pl.outcome.Err = eErr
				return finishAfterMutationFailure(eErr)
			}

			finalObjPath := "objects/" + relLoose
			tempObjPath := finalObjPath + "_" + tokenSuffix
			if putErr := opts.Tree.Put(ctx, tempObjPath, zlibBytes, nil); putErr != nil {
				pl.outcome.Status = PushRefFailed
				pl.outcome.Err = putErr
				return finishAfterMutationFailure(putErr)
			}
			if mvErr := opts.Tree.Move(ctx, tempObjPath, finalObjPath); mvErr != nil {
				pl.outcome.Status = PushRefFailed
				pl.outcome.Err = mvErr
				return finishAfterMutationFailure(mvErr)
			}

			sentSet[oid] = true
			sentObjects = append(sentObjects, oid)
			remoteLooseObjects[oid] = true
			emitStaticEvent(opts.Events, Event{
				Kind:        EventObjectSent,
				Operation:   "push",
				Phase:       "put-object",
				Destination: destRedacted,
				Path:        finalObjPath,
				ID:          oid,
			})
		}

		// Write `<lowercase-new-id>\n` to locked ref file!
		if err := ensureFreshDAVLock(ctx, opts.Tree, refLock, refreshThreshold, timeoutSecs); err != nil {
			pl.outcome.Status = PushRefFailed
			pl.outcome.Err = err
			return finishAfterMutationFailure(err)
		}
		refPayload := []byte(pl.spec.SourceID.String() + "\n")
		if putErr := opts.Tree.Put(ctx, refPath, refPayload, refLock); putErr != nil {
			pl.outcome.Status = PushRefUnknown
			pl.outcome.Err = putErr
			return finishAfterMutationFailure(putErr)
		}
		if res := opts.Tree.CleanupLock(ctx, refLock); res != nil {
			cleanupResidues = append(cleanupResidues, *res)
		}

		inv[pl.resolvedRef.String()] = remoteRefState{
			Name:     pl.resolvedRef,
			ID:       pl.spec.SourceID,
			HasLoose: true,
		}
		pl.outcome.Status = PushRefApplied
		pl.outcome.Reason = "updated"
		anyApplied = true
		emitStaticEvent(opts.Events, Event{
			Kind:        EventRefUpdated,
			Operation:   "push",
			Phase:       "put-ref",
			Destination: destRedacted,
			Path:        refPath,
			ID:          pl.spec.SourceID,
		})
	}

	// 12. Regenerate `info/refs` under its lock ONLY when initially present and at
	// least one ref changed!
	advRegenerated, advErr := tryRegenerateInfoRefs(false)
	if advErr != nil {
		cleanupAllLocks()
		outcomes := buildOutcomesSnapshot()
		var cf *CarrierFailureError
		if errors.As(advErr, &cf) {
			cf.Outcomes = slices.Clone(outcomes)
			cf.LockCleanup = slices.Clone(cleanupResidues)
			return PushResult{
				StaticDelivery:  true,
				Format:          expectedFmt,
				Outcomes:        outcomes,
				SentObjectIDs:   sentObjects,
				InfoRefsExisted: infoRefsExisted,
				LockCleanup:     cleanupResidues,
			}, cf
		}
		return PushResult{
			StaticDelivery:  true,
			Format:          expectedFmt,
			Outcomes:        outcomes,
			SentObjectIDs:   sentObjects,
			InfoRefsExisted: infoRefsExisted,
			LockCleanup:     cleanupResidues,
		}, &CarrierFailureError{
			Operation:   "push",
			Phase:       "info-refs",
			Destination: destRedacted,
			Path:        "info/refs",
			Outcomes:    slices.Clone(outcomes),
			LockCleanup: slices.Clone(cleanupResidues),
			Reason:      "failed regenerating info/refs after reference updates",
			Cause:       advErr,
		}
	}

	cleanupAllLocks()
	outcomes := buildOutcomesSnapshot()
	res := PushResult{
		StaticDelivery:           true,
		Format:                   expectedFmt,
		Outcomes:                 outcomes,
		SentObjectIDs:            sentObjects,
		InfoRefsExisted:          infoRefsExisted,
		AdvertisementRegenerated: advRegenerated,
		LockCleanup:              cleanupResidues,
	}

	if len(cleanupResidues) > 0 {
		return res, &CarrierFailureError{
			Operation:   "push",
			Phase:       "unlock",
			Destination: destRedacted,
			Outcomes:    slices.Clone(outcomes),
			LockCleanup: slices.Clone(cleanupResidues),
			Reason:      "one or more WebDAV locks failed cleanup",
		}
	}

	for _, o := range outcomes {
		if o.Status == PushRefRejected {
			return res, &PushRejectedError{
				Destination: destRedacted,
				Outcomes:    slices.Clone(outcomes),
				Reason:      firstRejectionReason(outcomes),
			}
		}
	}
	return res, nil
}

// --- WebDAV Push internal helpers ---

func firstRejectionReason(outcomes []PushRefOutcome) string {
	for _, o := range outcomes {
		if o.Status == PushRefRejected && o.Reason != "" {
			return fmt.Sprintf("%s: %s", o.RemoteRef, o.Reason)
		}
	}
	return "one or more reference updates rejected"
}

func hashLockTokenSuffix(format object.Format, token string) (string, error) {
	h, err := object.NewRawHasher(format)
	if err != nil {
		return "", err
	}
	_, _ = h.Write([]byte(token))
	id, err := h.SumID()
	if err != nil {
		return "", err
	}
	return id.String(), nil
}

func loadRemoteWebDAVRefs(
	ctx context.Context,
	tree WebDAVTarget,
	format object.Format,
	bounds DecodeBounds,
) (map[string]remoteRefState, files.PackedFile, bool, error) {
	inv := make(map[string]remoteRefState)
	var pf files.PackedFile
	hadPacked := false

	packedRaw, pErr := tree.ReadPath(ctx, "packed-refs")
	if pErr != nil {
		if !errors.Is(pErr, ErrNoEntry) {
			return nil, pf, false, pErr
		}
	} else {
		parsed, err := files.ParsePackedRefs(ctx, format, packedRaw, nil)
		if err != nil {
			return nil, pf, false, err
		}
		pf = parsed
		hadPacked = true
		for _, rec := range parsed.Records {
			inv[rec.Name.String()] = remoteRefState{
				Name:      rec.Name,
				ID:        rec.ID,
				PeeledID:  rec.PeeledID,
				HasPeeled: rec.PeeledID.IsSet(),
				HasPacked: true,
			}
		}
	}

	loosePaths, err := tree.ListRecursive(ctx, "refs")
	if err != nil {
		return nil, pf, hadPacked, err
	}
	for _, lp := range loosePaths {
		if strings.HasSuffix(lp, ".lock") {
			continue
		}
		if !isValidAdvertisedRefName(lp) {
			continue
		}
		raw, rErr := tree.ReadPath(ctx, lp)
		if rErr != nil {
			if errors.Is(rErr, ErrNoEntry) {
				continue
			}
			return nil, pf, hadPacked, rErr
		}
		refName := reference.MustNewName(lp)
		val, vErr := parseLooseRefBytes(format, lp, raw)
		if vErr != nil {
			return nil, pf, hadPacked, vErr
		}
		prev := inv[lp]
		if val.IsSymbolic() {
			inv[lp] = remoteRefState{
				Name:      refName,
				HasLoose:  true,
				HasPacked: prev.HasPacked,
				IsSym:     true,
				SymTarget: val.Target(),
			}
		} else {
			inv[lp] = remoteRefState{
				Name:      refName,
				ID:        val.TargetID(),
				HasLoose:  true,
				HasPacked: prev.HasPacked,
			}
		}
	}

	// Resolve any symbolic loose refs against the merged inventory, preserving
	// unborn loose symbolic refs with empty ID so ExpectAbsent and Delete see the
	// existing loose file.
	for k, st := range inv {
		if !st.IsSym {
			continue
		}
		cur := st.SymTarget
		for depth := 0; depth < maxSymbolicHeadChainDepth; depth++ {
			tgt, ok := inv[cur.String()]
			if !ok {
				st.ID = object.ID{}
				inv[k] = st
				break
			}
			if !tgt.IsSym {
				st.ID = tgt.ID
				st.IsSym = false
				inv[k] = st
				break
			}
			cur = tgt.SymTarget
		}
	}
	return inv, pf, hadPacked, nil
}

func parseLooseRefBytes(format object.Format, location string, raw []byte) (reference.Value, error) {
	if bytes.IndexByte(raw, 0) >= 0 {
		return reference.Value{}, &CorruptError{File: location, Reason: "contains NUL byte"}
	}
	trimmed := trimRightASCIISpace(string(raw))
	if strings.HasPrefix(trimmed, "ref: ") {
		targetRaw := strings.TrimSpace(trimmed[len("ref: "):])
		name, err := reference.NewName(targetRaw)
		if err != nil {
			return reference.Value{}, &CorruptError{File: location, Reason: "invalid symbolic target"}
		}
		return reference.NewSymbolic(name)
	}
	id, err := object.ParseID(format, trimmed)
	if err != nil || id.IsNull() {
		return reference.Value{}, &CorruptError{File: location, Reason: "invalid direct object ID"}
	}
	return reference.NewDirect(id)
}

func loadRemoteWebDAVHead(
	ctx context.Context,
	tree WebDAVTarget,
	format object.Format,
	inv map[string]remoteRefState,
	bounds DecodeBounds,
) (symChain []reference.Name, targetID object.ID, isSym bool, err error) {
	raw, rErr := tree.ReadPath(ctx, "HEAD")
	if rErr != nil {
		if errors.Is(rErr, ErrNoEntry) {
			return nil, object.ID{}, false, nil
		}
		return nil, object.ID{}, false, rErr
	}
	if int64(len(raw)) > bounds.MaxBytes {
		return nil, object.ID{}, false, &CorruptError{File: "HEAD", Offset: bounds.MaxBytes, Field: "MaxBytes", Reason: "HEAD exceeds MaxBytes"}
	}
	val, vErr := parseLooseRefBytes(format, "HEAD", raw)
	if vErr != nil {
		return nil, object.ID{}, false, vErr
	}
	if !val.IsSymbolic() {
		return nil, val.TargetID(), false, nil
	}
	cur := val.Target()
	for depth := 0; depth < maxSymbolicHeadChainDepth; depth++ {
		symChain = append(symChain, cur)
		st, ok := inv[cur.String()]
		if !ok {
			return symChain, object.ID{}, true, nil
		}
		if !st.IsSym {
			return symChain, st.ID, true, nil
		}
		cur = st.SymTarget
	}
	return symChain, object.ID{}, true, nil
}

func loadRemoteWebDAVPackIndexes(
	ctx context.Context,
	tree WebDAVTarget,
	format object.Format,
	bounds DecodeBounds,
) ([]*pack.Index, error) {
	packsRaw, err := tree.ReadPath(ctx, "objects/info/packs")
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			return nil, nil
		}
		return nil, err
	}
	names, err := DecodeInfoPacks(ctx, format, bytes.NewReader(packsRaw), bounds)
	if err != nil {
		return nil, err
	}
	var indexes []*pack.Index
	for _, name := range names {
		stem := strings.TrimSuffix(name, ".pack")
		idxPath := "objects/pack/" + stem + ".idx"
		idxBytes, iErr := tree.ReadPath(ctx, idxPath)
		if iErr != nil {
			if errors.Is(iErr, ErrNoEntry) {
				continue
			}
			return nil, iErr
		}
		idx, pErr := pack.OpenIndexView(format, idxBytes)
		if pErr != nil {
			return nil, &CorruptError{File: idxPath, Field: "index", Reason: pErr.Error(), Cause: pErr}
		}
		indexes = append(indexes, idx)
	}
	return indexes, nil
}

func matchRemoteRefForDelete(spec string, inv map[string]remoteRefState) (reference.Name, string) {
	if st, ok := inv[spec]; ok {
		return st.Name, ""
	}
	suffix := "/" + strings.TrimPrefix(spec, "/")
	var matches []reference.Name
	for k, st := range inv {
		if strings.HasSuffix(k, suffix) {
			matches = append(matches, st.Name)
		}
	}
	switch len(matches) {
	case 0:
		return reference.Name{}, "no match"
	case 1:
		return matches[0], ""
	default:
		return reference.Name{}, "ambiguous remote ref"
	}
}

func checkSafeDeleteAncestry(noFetchCtx context.Context, objs object.Reader, deletedTip, headTip object.ID) (bool, string, error) {
	if !deletedTip.IsSet() || !headTip.IsSet() {
		return false, "cannot remove", nil
	}
	delObj, err := objs.Object(noFetchCtx, deletedTip)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return false, "cannot remove", nil
		}
		return false, "", err
	}
	headObj, err := objs.Object(noFetchCtx, headTip)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return false, "cannot remove", nil
		}
		return false, "", err
	}
	if delObj.Kind() != object.KindCommit || headObj.Kind() != object.KindCommit {
		return false, "cannot remove", nil
	}
	anc, err := isCommitAncestor(noFetchCtx, objs, deletedTip, headTip)
	if err != nil {
		return false, "", err
	}
	if !anc {
		return false, "non-fast-forward", nil
	}
	return true, "", nil
}

func isCommitAncestor(noFetchCtx context.Context, objs object.Reader, ancestorID, descendantID object.ID) (bool, error) {
	if ancestorID == descendantID {
		obj, err := objs.Object(noFetchCtx, descendantID)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
				return false, nil
			}
			return false, err
		}
		return obj.Kind() == object.KindCommit, nil
	}
	ancObj, err := objs.Object(noFetchCtx, ancestorID)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return false, nil
		}
		return false, err
	}
	descObj, err := objs.Object(noFetchCtx, descendantID)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return false, nil
		}
		return false, err
	}
	if ancObj.Kind() != object.KindCommit || descObj.Kind() != object.KindCommit {
		return false, nil
	}

	queue := []object.ID{descendantID}
	visited := map[object.ID]bool{descendantID: true}
	for len(queue) > 0 {
		if err := noFetchCtx.Err(); err != nil {
			return false, err
		}
		curID := queue[0]
		queue = queue[1:]
		if curID == ancestorID {
			return true, nil
		}
		curObj, oErr := objs.Object(noFetchCtx, curID)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				continue
			}
			return false, oErr
		}
		cm, ok := curObj.(object.Commit)
		if !ok {
			wrapped, wErr := object.NewLazyObject(curID, object.KindCommit, curObj, objs)
			if wErr != nil {
				return false, wErr
			}
			cm = wrapped.(object.Commit)
		}
		parents, pErr := cm.Parents(noFetchCtx)
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, promisor.ErrPromised) {
				continue
			}
			return false, pErr
		}
		for _, p := range parents {
			if !visited[p.ID()] {
				visited[p.ID()] = true
				queue = append(queue, p.ID())
			}
		}
	}
	return false, nil
}

func hasPackedRecord(pf files.PackedFile, name reference.Name) bool {
	for _, rec := range pf.Records {
		if rec.Name == name {
			return true
		}
	}
	return false
}

func lookupPackedRecord(pf files.PackedFile, name reference.Name) (files.PackedRecord, bool) {
	for _, rec := range pf.Records {
		if rec.Name == name {
			return rec, true
		}
	}
	return files.PackedRecord{}, false
}

func rereadRefUnderLock(
	ctx context.Context,
	tree WebDAVTarget,
	format object.Format,
	refName reference.Name,
	createdByLock bool,
	pf files.PackedFile,
) (exists bool, id object.ID, hasLoose bool, err error) {
	if !createdByLock {
		raw, rErr := tree.ReadPath(ctx, refName.String())
		if rErr == nil {
			val, vErr := parseLooseRefBytes(format, refName.String(), raw)
			if vErr != nil {
				return false, object.ID{}, false, vErr
			}
			if val.IsDirect() {
				return true, val.TargetID(), true, nil
			}
			// Symbolic loose ref: file exists (`hasLoose = true`, `exists = true`); resolve
			// target chain across loose refs and packed-refs!
			cur := val.Target()
			for depth := 0; depth < maxSymbolicHeadChainDepth; depth++ {
				tRaw, tErr := tree.ReadPath(ctx, cur.String())
				if tErr == nil {
					tVal, tvErr := parseLooseRefBytes(format, cur.String(), tRaw)
					if tvErr != nil {
						return false, object.ID{}, false, tvErr
					}
					if tVal.IsDirect() {
						return true, tVal.TargetID(), true, nil
					}
					cur = tVal.Target()
					continue
				}
				if !errors.Is(tErr, ErrNoEntry) {
					return false, object.ID{}, false, tErr
				}
				if rec, ok := lookupPackedRecord(pf, cur); ok {
					return true, rec.ID, true, nil
				}
				// Unborn target: symbolic ref file exists on disk with zero resolved ID.
				return true, object.ID{}, true, nil
			}
			return true, object.ID{}, true, nil
		} else if !errors.Is(rErr, ErrNoEntry) {
			return false, object.ID{}, false, rErr
		}
	}
	if rec, ok := lookupPackedRecord(pf, refName); ok {
		return true, rec.ID, false, nil
	}
	return false, object.ID{}, false, nil
}

func remoteObjectsContain(id object.ID, indexes []*pack.Index, remoteLoose map[object.ID]bool) bool {
	if remoteLoose[id] {
		return true
	}
	for _, idx := range indexes {
		if _, _, ok := idx.Lookup(id); ok {
			return true
		}
	}
	return false
}

func collectPushClosure(
	noFetchCtx context.Context,
	format object.Format,
	objs object.Reader,
	targetID object.ID,
	excludedRemoteTips []object.ID,
	events EventSink,
	destRedacted string,
) ([]object.ID, error) {
	excludedSet := make(map[object.ID]bool)
	var markExcluded func(id object.ID) error
	markExcluded = func(id object.ID) error {
		if !id.IsSet() || id.IsNull() || excludedSet[id] {
			return nil
		}
		o, err := objs.Object(noFetchCtx, id)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
				return nil
			}
			return err
		}
		// Mark ONLY when the local store holds the complete reachable closure of id!
		excludedSet[id] = true
		switch o.Kind() {
		case object.KindCommit:
			cm, ok := o.(object.Commit)
			if !ok {
				wrapped, _ := object.NewLazyObject(id, object.KindCommit, o, objs)
				cm = wrapped.(object.Commit)
			}
			tr, tErr := cm.Tree(noFetchCtx)
			if tErr != nil {
				delete(excludedSet, id)
				return nil
			}
			if err := markExcluded(tr.ID()); err != nil {
				return err
			}
			parents, pErr := cm.Parents(noFetchCtx)
			if pErr != nil {
				delete(excludedSet, id)
				return nil
			}
			for _, p := range parents {
				if err := markExcluded(p.ID()); err != nil {
					return err
				}
			}
		case object.KindTree:
			tr, ok := o.(object.Tree)
			if !ok {
				wrapped, _ := object.NewLazyObject(id, object.KindTree, o, objs)
				tr = wrapped.(object.Tree)
			}
			ents, eErr := tr.Entries(noFetchCtx)
			if eErr != nil {
				delete(excludedSet, id)
				return nil
			}
			for _, e := range ents {
				if e.Mode() != object.ModeGitlink {
					if err := markExcluded(e.TargetID()); err != nil {
						return err
					}
				}
			}
		case object.KindTag:
			tg, ok := o.(object.Tag)
			if !ok {
				wrapped, _ := object.NewLazyObject(id, object.KindTag, o, objs)
				tg = wrapped.(object.Tag)
			}
			tgt, tErr := tg.Target(noFetchCtx)
			if tErr == nil {
				_ = markExcluded(tgt.ID())
			}
		}
		return nil
	}

	for _, rTip := range excludedRemoteTips {
		if err := markExcluded(rTip); err != nil {
			return nil, err
		}
	}

	var ordered []object.ID
	visited := make(map[object.ID]bool)
	var walk func(id object.ID) error
	walk = func(id object.ID) error {
		if err := noFetchCtx.Err(); err != nil {
			return err
		}
		if !id.IsSet() || id.IsNull() || visited[id] || excludedSet[id] {
			return nil
		}
		visited[id] = true
		o, err := objs.Object(noFetchCtx, id)
		if err != nil {
			return err
		}
		emitStaticEvent(events, Event{
			Kind:        EventObjectWalked,
			Operation:   "push",
			Phase:       "walk",
			Destination: destRedacted,
			ID:          id,
		})
		switch o.Kind() {
		case object.KindCommit:
			cm, ok := o.(object.Commit)
			if !ok {
				wrapped, wErr := object.NewLazyObject(id, object.KindCommit, o, objs)
				if wErr != nil {
					return wErr
				}
				cm = wrapped.(object.Commit)
			}
			tr, tErr := cm.Tree(noFetchCtx)
			if tErr != nil {
				return tErr
			}
			if err := walk(tr.ID()); err != nil {
				return err
			}
			parents, pErr := cm.Parents(noFetchCtx)
			if pErr != nil {
				return pErr
			}
			for _, p := range parents {
				if err := walk(p.ID()); err != nil {
					return err
				}
			}
		case object.KindTree:
			tr, ok := o.(object.Tree)
			if !ok {
				wrapped, wErr := object.NewLazyObject(id, object.KindTree, o, objs)
				if wErr != nil {
					return wErr
				}
				tr = wrapped.(object.Tree)
			}
			ents, eErr := tr.Entries(noFetchCtx)
			if eErr != nil {
				return eErr
			}
			for _, e := range ents {
				if e.Mode() != object.ModeGitlink {
					if err := walk(e.TargetID()); err != nil {
						return err
					}
				}
			}
		case object.KindTag:
			tg, ok := o.(object.Tag)
			if !ok {
				wrapped, wErr := object.NewLazyObject(id, object.KindTag, o, objs)
				if wErr != nil {
					return wErr
				}
				tg = wrapped.(object.Tag)
			}
			tgt, tErr := tg.Target(noFetchCtx)
			if tErr != nil {
				return tErr
			}
			if err := walk(tgt.ID()); err != nil {
				return err
			}
		}
		// Post-order emission so referenced blobs/trees/parents are uploaded BEFORE commits/tags!
		ordered = append(ordered, id)
		return nil
	}
	if err := walk(targetID); err != nil {
		return nil, err
	}
	return ordered, nil
}

func regenerateWebDAVInfoRefs(
	noFetchCtx context.Context,
	format object.Format,
	inv map[string]remoteRefState,
	localObjs object.Reader,
	tree WebDAVTarget,
	bounds DecodeBounds,
) ([]byte, error) {
	// Private verified reader over localObjs + remote WebDAVTree: never publishes
	// remote tag reads into localObjs!
	var remoteStaticView *View
	getRemoteView := func() (*View, error) {
		if remoteStaticView != nil {
			return remoteStaticView, nil
		}
		openOpts := DefaultOpenOptions()
		openOpts.Format = format
		openOpts.Bounds = bounds
		openOpts.DiscoveryInfoRefs = []byte{}
		v, err := Open(noFetchCtx, tree, openOpts)
		if err != nil {
			return nil, err
		}
		remoteStaticView = v
		return v, nil
	}

	readPrivateObj := func(id object.ID) (object.Object, error) {
		if obj, err := localObjs.Object(noFetchCtx, id); err == nil {
			return obj, nil
		}
		rv, err := getRemoteView()
		if err != nil {
			return nil, err
		}
		return rv.Object(noFetchCtx, id)
	}

	names := make([]string, 0, len(inv))
	for k, st := range inv {
		if strings.HasPrefix(k, "refs/") && !st.IsSym && st.ID.IsSet() && !st.ID.IsNull() {
			names = append(names, k)
		}
	}
	slices.Sort(names)

	var buf bytes.Buffer
	for _, name := range names {
		st := inv[name]
		buf.WriteString(st.ID.String())
		buf.WriteByte('\t')
		buf.WriteString(name)
		buf.WriteByte('\n')

		if st.HasPeeled && st.PeeledID.IsSet() {
			buf.WriteString(st.PeeledID.String())
			buf.WriteByte('\t')
			buf.WriteString(name)
			buf.WriteString("^{}\n")
			continue
		}

		if strings.HasPrefix(name, "refs/tags/") || localObjs != nil {
			obj, oErr := readPrivateObj(st.ID)
			if oErr != nil {
				if strings.HasPrefix(name, "refs/tags/") {
					return nil, oErr
				}
				continue
			}
			if obj.Kind() == object.KindTag {
				cur := obj
				visited := map[object.ID]bool{cur.ID(): true}
				for cur.Kind() == object.KindTag {
					tg, ok := cur.(object.Tag)
					if !ok {
						wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindTag, cur, privateReaderFunc(readPrivateObj))
						if wErr != nil {
							return nil, wErr
						}
						tg = wrapped.(object.Tag)
					}
					tgt, tErr := tg.Target(noFetchCtx)
					if tErr != nil {
						return nil, tErr
					}
					if visited[tgt.ID()] {
						return nil, &object.MalformedObjectError{ID: cur.ID(), Field: "object", Detail: "cyclic tag chain"}
					}
					visited[tgt.ID()] = true
					nxt, nErr := readPrivateObj(tgt.ID())
					if nErr != nil {
						return nil, nErr
					}
					cur = nxt
				}
				buf.WriteString(cur.ID().String())
				buf.WriteByte('\t')
				buf.WriteString(name)
				buf.WriteString("^{}\n")
			}
		}
	}
	return buf.Bytes(), nil
}

type privateReaderFunc func(id object.ID) (object.Object, error)

func (f privateReaderFunc) Object(_ context.Context, id object.ID) (object.Object, error) {
	return f(id)
}
