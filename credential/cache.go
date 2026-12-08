package credential

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

// DefaultCacheTTL is Git's standard 900-second credential cache lifetime.
const DefaultCacheTTL = 900 * time.Second

// CacheOptions configures [NewCache] using plain scalar fields.
type CacheOptions struct {
	Name    string
	TTL     time.Duration
	Notices NoticeSink
}

// DefaultCacheOptions returns standard timed memory cache options with a
// 900-second TTL.
func DefaultCacheOptions() CacheOptions {
	return CacheOptions{
		Name: "cache",
		TTL:  DefaultCacheTTL,
	}
}

type cachedRecord struct {
	scheme        string
	host          string
	path          string
	cred          Credential
	cacheExpireAt time.Time
}

// Cache is a goroutine-safe timed in-memory [Source] holding approved
// credentials until their per-entry cache TTL or intrinsic credential expiry.
type Cache struct {
	name    string
	ttl     time.Duration
	notices NoticeSink

	mu      sync.Mutex
	entries []cachedRecord
}

// NewCache validates `opts` and constructs an empty [Cache].
func NewCache(opts CacheOptions) (*Cache, error) {
	if opts.TTL < 0 {
		return nil, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "TTL",
			Reason: "cache TTL must be non-negative",
		}
	}
	name := opts.Name
	if name == "" {
		name = "cache"
	}
	return &Cache{
		name:    name,
		ttl:     opts.TTL,
		notices: opts.Notices,
	}, nil
}

// Name returns the cache source's diagnostic name.
func (c *Cache) Name() string {
	if c == nil {
		return "cache"
	}
	return c.name
}

// String returns a secret-free diagnostic summary without touching cached secrets.
func (c *Cache) String() string {
	if c == nil {
		return "Cache{<nil>}"
	}
	return fmt.Sprintf("Cache{name=%q, ttl=%s}", c.name, c.ttl)
}

// GoString returns [Cache.String] so `%#v` never reflects into cached entries.
func (c *Cache) GoString() string { return c.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` never reflect
// into cached entries.
func (c *Cache) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, c.String()) }

// Len returns the number of currently retained entries (pruning entries expired
// at `now` when `now` is non-zero).
func (c *Cache) Len(now time.Time) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !now.IsZero() {
		c.pruneLocked(now)
	}
	return len(c.entries)
}

// Forget discards every cached credential immediately.
func (c *Cache) Forget() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.entries = nil
	c.mu.Unlock()
}

func (c *Cache) pruneLocked(now time.Time) {
	kept := c.entries[:0]
	for _, rec := range c.entries {
		if !now.Before(rec.cacheExpireAt) {
			continue
		}
		if rec.cred.ExpiredAt(now) {
			continue
		}
		kept = append(kept, rec)
	}
	clear(c.entries[len(kept):])
	c.entries = kept
}

// Get looks up the first non-expired cached credential matching `req`.
func (c *Cache) Get(ctx context.Context, req Request) (Credential, bool, error) {
	if ctx == nil {
		panic("credential: nil context.Context in Cache.Get is misuse")
	}
	if err := req.Validate(); err != nil {
		return Credential{}, false, err
	}
	if req.Now.IsZero() {
		return Credential{}, false, &InvalidCredentialError{
			Destination: req.Destination,
			Phase:       PhaseGet,
			Source:      c.Name(),
			Field:       "Now",
			Reason:      "current time Now is required for timed credential cache",
		}
	}
	if err := ctx.Err(); err != nil {
		return Credential{}, false, err
	}
	if c == nil {
		return Credential{}, false, nil
	}

	now := req.Now
	lookupDest := req.Destination.WithoutHTTPPath(req.UseHTTPPath)
	wantScheme := lookupDest.Scheme()
	wantHost := lookupDest.HelperHost()
	wantPath := lookupDest.Path()
	wantUser := req.Username

	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(now)

	for _, rec := range c.entries {
		if !matchAttr(wantScheme, rec.scheme) ||
			!matchAttr(wantHost, rec.host) ||
			!matchAttr(wantPath, rec.path) ||
			!matchAttr(wantUser, rec.cred.Username()) {
			continue
		}
		out := rec.cred
		out.destination = lookupDest
		out.stateHeaders = rec.cred.StateHeaders()
		return out, true, nil
	}
	return Credential{}, false, nil
}

// ReportOutcome stores approved non-ephemeral credentials or erases rejected
// credentials.
func (c *Cache) ReportOutcome(ctx context.Context, outcome Outcome) error {
	if ctx == nil {
		panic("credential: nil context.Context in Cache.ReportOutcome is misuse")
	}
	if err := outcome.Validate(); err != nil {
		return err
	}
	dest := outcome.Destination
	if dest.IsZero() {
		dest = outcome.Credential.Destination()
	}
	if outcome.Kind == OutcomeApproved && outcome.Now.IsZero() {
		return &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseApprove,
			Source:      c.Name(),
			Field:       "Now",
			Reason:      "current time Now is required for timed credential cache",
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil {
		return nil
	}

	now := outcome.Now
	matchDest := dest.WithoutHTTPPath(outcome.UseHTTPPath)
	scheme := matchDest.Scheme()
	host := matchDest.HelperHost()
	path := matchDest.Path()
	cred := outcome.Credential

	var pendingNotice *Notice

	c.mu.Lock()
	if !now.IsZero() {
		c.pruneLocked(now)
	}

	switch outcome.Kind {
	case OutcomeApproved:
		hasBasicPair := isCompleteBasicMaterial(scheme, host, path, cred.Username(), cred.Password())
		hasAuthPair := cred.AuthType() != "" && cred.SecretValue() != ""
		if cred.Ephemeral() {
			if c.notices != nil {
				pendingNotice = &Notice{
					Kind:        NoticeCacheSkippedEphemeral,
					Destination: dest,
					Source:      c.name,
					Message:     "skipping cache storage for ephemeral credential",
				}
			}
			break
		}
		if !hasBasicPair && !hasAuthPair {
			if c.notices != nil {
				pendingNotice = &Notice{
					Kind:        NoticeCacheSkippedIncomplete,
					Destination: dest,
					Source:      c.name,
					Message:     "skipping cache storage for credential lacking complete basic or authorization material",
				}
			}
			break
		}
		if scheme == "" || (host == "" && path == "") {
			break
		}

		// Replace any existing matching `(scheme, host, path, username)` entry.
		c.removeMatchingLocked(scheme, host, path, cred.Username(), "", "", false)
		if cred.ExpiredAt(now) {
			break
		}
		if c.ttl == 0 {
			break
		}

		stored := cred
		stored.destination = matchDest
		stored.stateHeaders = cred.StateHeaders()
		rec := cachedRecord{
			scheme:        scheme,
			host:          host,
			path:          path,
			cred:          stored,
			cacheExpireAt: now.Add(c.ttl),
		}
		c.entries = append([]cachedRecord{rec}, c.entries...)

	case OutcomeRejected:
		if scheme == "" && host == "" && path == "" && cred.Username() == "" {
			break
		}
		c.removeMatchingLocked(scheme, host, path, cred.Username(), cred.Password(), cred.SecretValue(), true)
	}
	c.mu.Unlock()

	if pendingNotice != nil && c.notices != nil {
		c.notices.NotifyCredential(*pendingNotice)
	}
	return nil
}

func (c *Cache) removeMatchingLocked(scheme, host, path, user, password, secretVal string, checkSecrets bool) {
	kept := c.entries[:0]
	for _, rec := range c.entries {
		matches := matchAttr(scheme, rec.scheme) &&
			matchAttr(host, rec.host) &&
			matchAttr(path, rec.path) &&
			matchAttr(user, rec.cred.Username())
		if matches && checkSecrets {
			if password != "" && rec.cred.Password() != password {
				matches = false
			}
			if secretVal != "" && rec.cred.SecretValue() != secretVal {
				matches = false
			}
		}
		if !matches {
			kept = append(kept, rec)
		}
	}
	clear(c.entries[len(kept):])
	c.entries = kept
}

func matchAttr(want, have string) bool {
	return want == "" || want == have
}
