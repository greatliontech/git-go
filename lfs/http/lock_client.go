package http

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/opt"
)

// LockClientOptions configures [NewLockClient] using plain scalar fields paired
// with [DefaultLockClientOptions].
type LockClientOptions struct {
	Exchange ExchangeOptions
}

// DefaultLockClientOptions returns [LockClientOptions] initialized with
// [DefaultExchangeOptions].
func DefaultLockClientOptions() LockClientOptions {
	return LockClientOptions{
		Exchange: DefaultExchangeOptions(),
	}
}

// LockClient executes Git LFS HTTP lock creation, listing, verification, and
// unlock calls over a shared [*ExchangeEngine].
type LockClient struct {
	engine *ExchangeEngine
}

// NewLockClient validates opts and constructs a [*LockClient].
func NewLockClient(opts LockClientOptions) (*LockClient, error) {
	if opts.Exchange.Endpoint == "" {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-lock-client",
			Option: "Endpoint",
			Reason: "HTTP LFS Endpoint is required",
		}
	}
	eng, err := NewExchangeEngine(opts.Exchange)
	if err != nil {
		return nil, err
	}
	return &LockClient{engine: eng}, nil
}

// NewLockClientWithEngine wraps an existing [*ExchangeEngine] so HTTP batch
// and lock clients share one destination-bound authentication state without
// duplicating transport configuration.
func NewLockClientWithEngine(engine *ExchangeEngine) (*LockClient, error) {
	if engine == nil || engine.Endpoint() == "" {
		return nil, &lfs.InvalidOptionsError{
			Op:     "lfs-lock-client",
			Option: "Engine",
			Reason: "non-nil ExchangeEngine with Endpoint is required",
		}
	}
	return &LockClient{engine: engine}, nil
}

// Engine returns the underlying [*ExchangeEngine].
func (c *LockClient) Engine() *ExchangeEngine {
	if c == nil {
		return nil
	}
	return c.engine
}

// Close closes any idle pooled HTTP connections owned by c's underlying
// [*ExchangeEngine].
func (c *LockClient) Close() error {
	if c == nil || c.engine == nil {
		return nil
	}
	return c.engine.Close()
}

// Create creates an exclusive lock for `path` via `POST <endpoint>/locks`,
// returning the created [lfs.Lock] on HTTP 201, [*lfs.LockHeldError] (retaining
// any conflicting lock) on HTTP 409, and [*lfs.OutcomeUnknownError] without
// blind replay if communication breaks after transmitting the mutation request.
func (c *LockClient) Create(ctx context.Context, path, refName string) (lfs.Lock, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in LockClient.Create is misuse")
	}
	if c == nil || c.engine == nil {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-create", Option: "Client", Reason: "nil Client"}
	}
	if strings.ContainsAny(refName, "\x00\r\n") {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-create", Option: "RefName", Reason: "RefName contains NUL, CR, or LF"}
	}
	bodyBytes, err := EncodeCreateLockRequest(path, refName)
	if err != nil {
		return lfs.Lock{}, err
	}
	b := c.engine.Bounds()
	if b.MaxJSONBytes == 0 || int64(len(bodyBytes)) > b.MaxJSONBytes {
		return lfs.Lock{}, &lfs.LimitExceededError{
			Op:          "lock-create",
			LimitName:   "MaxJSONBytes",
			Limit:       b.MaxJSONBytes,
			Observed:    int64(len(bodyBytes)),
			HasObserved: true,
			Reason:      "create-lock JSON exceeds MaxJSONBytes",
		}
	}
	targetURL, uErr := AppendEndpointPath(c.engine.Endpoint(), "/locks")
	if uErr != nil {
		return lfs.Lock{}, uErr
	}
	if err := ctx.Err(); err != nil {
		return lfs.Lock{}, err
	}

	var inFlightSent atomic.Bool
	resp, doErr := c.engine.Do(ctx, ExchangeRequest{
		Op:           "lock-create",
		Method:       http.MethodPost,
		URL:          targetURL,
		Operation:    lfs.TransferUpload,
		UseHybridSSH: true,
		Headers: map[string]string{
			"Accept":       MediaTypeLFSJSON,
			"Content-Type": MediaTypeLFSJSONUTF8,
		},
		OpenBody: func() (io.ReadCloser, int64, error) {
			inFlightSent.Store(false)
			return &sentTrackingReader{
				r:      bytes.NewReader(bodyBytes),
				onRead: func() { inFlightSent.Store(true) },
			}, int64(len(bodyBytes)), nil
		},
		OnResponseReceived: func(statusCode int) {
			if statusCode == http.StatusUnauthorized || (statusCode >= 300 && statusCode < 400) {
				inFlightSent.Store(false)
			}
		},
		KnownLength: opt.Of(int64(len(bodyBytes))),
	})
	if doErr != nil {
		if inFlightSent.Load() {
			// Unknown lock mutation outcome MUST remain outcome unknown without blind
			// replay!
			return lfs.Lock{}, &lfs.OutcomeUnknownError{
				Op:     "lock-create",
				Path:   path,
				Reason: "lost HTTP response during lock creation",
				Cause:  doErr,
			}
		}
		return lfs.Lock{}, doErr
	}

	switch resp.StatusCode {
	case http.StatusCreated:
		raw, rErr := ReadBoundedBody("lock-create", "MaxJSONBytes", resp.Body, b.MaxJSONBytes)
		_ = resp.Body.Close()
		if rErr != nil {
			return lfs.Lock{}, &lfs.OutcomeUnknownError{
				Op:     "lock-create",
				Path:   path,
				Reason: "failed reading 201 lock creation body",
				Cause:  rErr,
			}
		}
		lk, hasLk, _, decErr := DecodeSingleLockResponse(raw, targetURL)
		if decErr != nil || !hasLk {
			if decErr == nil {
				decErr = &lfs.EndpointUnavailableError{Op: "lock-create", Endpoint: lfs.RedactEndpoint(targetURL), Reason: "201 create response omitted lock object"}
			}
			return lfs.Lock{}, decErr
		}
		return lk, nil

	case http.StatusConflict:
		raw, rErr := ReadBoundedBody("lock-create", "MaxJSONBytes", resp.Body, b.MaxJSONBytes)
		_ = resp.Body.Close()
		if rErr != nil {
			return lfs.Lock{}, rErr
		}
		conflictLk, hasLk, msg, _ := DecodeSingleLockResponse(raw, targetURL)
		if msg == "" {
			msg = "lock already exists"
		}
		return lfs.Lock{}, &lfs.LockHeldError{
			Op:          "lock-create",
			Path:        path,
			LockID:      conflictLk.ID,
			Existing:    conflictLk,
			HasExisting: hasLk,
			Reason:      msg,
		}

	default:
		return lfs.Lock{}, ParseStatusRejection("lock-create", targetURL, resp, b.MaxJSONBytes, lfs.PayloadPair{}, "", false)
	}
}

// Unlock removes `lockID` via `POST <endpoint>/locks/<escaped-id>/unlock`,
// mapping 404 to [*lfs.LockNotFoundError], preserving 403 refusal, and
// retaining [*lfs.OutcomeUnknownError] without blind replay if communication
// breaks after sending the request.
func (c *LockClient) Unlock(ctx context.Context, lockID lfs.LockID, force bool, refName string) (lfs.Lock, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in LockClient.Unlock is misuse")
	}
	if c == nil || c.engine == nil {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-unlock", Option: "Client", Reason: "nil Client"}
	}
	if lockID.IsZero() || strings.ContainsAny(string(lockID), "\x00\r\n") {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-unlock", Option: "LockID", Reason: "LockID must be non-empty without control bytes"}
	}
	if strings.ContainsAny(refName, "\x00\r\n") {
		return lfs.Lock{}, &lfs.InvalidOptionsError{Op: "lock-unlock", Option: "RefName", Reason: "RefName contains NUL, CR, or LF"}
	}
	b := c.engine.Bounds()
	bodyBytes := EncodeUnlockRequest(force, refName)
	if b.MaxJSONBytes == 0 || int64(len(bodyBytes)) > b.MaxJSONBytes {
		return lfs.Lock{}, &lfs.LimitExceededError{
			Op:          "lock-unlock",
			LimitName:   "MaxJSONBytes",
			Limit:       b.MaxJSONBytes,
			Observed:    int64(len(bodyBytes)),
			HasObserved: true,
			Reason:      "unlock JSON exceeds MaxJSONBytes",
		}
	}
	escapedID := url.PathEscape(string(lockID))
	targetURL, uErr := AppendEndpointPath(c.engine.Endpoint(), "/locks/"+escapedID+"/unlock")
	if uErr != nil {
		return lfs.Lock{}, uErr
	}
	if err := ctx.Err(); err != nil {
		return lfs.Lock{}, err
	}

	var inFlightSent atomic.Bool
	resp, doErr := c.engine.Do(ctx, ExchangeRequest{
		Op:           "lock-unlock",
		Method:       http.MethodPost,
		URL:          targetURL,
		Operation:    lfs.TransferUpload,
		UseHybridSSH: true,
		Headers: map[string]string{
			"Accept":       MediaTypeLFSJSON,
			"Content-Type": MediaTypeLFSJSONUTF8,
		},
		OpenBody: func() (io.ReadCloser, int64, error) {
			inFlightSent.Store(false)
			return &sentTrackingReader{
				r:      bytes.NewReader(bodyBytes),
				onRead: func() { inFlightSent.Store(true) },
			}, int64(len(bodyBytes)), nil
		},
		OnResponseReceived: func(statusCode int) {
			if statusCode == http.StatusUnauthorized || (statusCode >= 300 && statusCode < 400) {
				inFlightSent.Store(false)
			}
		},
		KnownLength: opt.Of(int64(len(bodyBytes))),
	})
	if doErr != nil {
		if inFlightSent.Load() {
			return lfs.Lock{}, &lfs.OutcomeUnknownError{
				Op:     "lock-unlock",
				LockID: lockID,
				Reason: "lost HTTP response during lock unlock",
				Cause:  doErr,
			}
		}
		return lfs.Lock{}, doErr
	}

	switch resp.StatusCode {
	case http.StatusOK:
		raw, rErr := ReadBoundedBody("lock-unlock", "MaxJSONBytes", resp.Body, b.MaxJSONBytes)
		_ = resp.Body.Close()
		if rErr != nil {
			return lfs.Lock{}, &lfs.OutcomeUnknownError{
				Op:     "lock-unlock",
				LockID: lockID,
				Reason: "failed reading 200 unlock response body",
				Cause:  rErr,
			}
		}
		lk, hasLk, _, decErr := DecodeSingleLockResponse(raw, targetURL)
		if decErr != nil || !hasLk {
			if decErr == nil {
				decErr = &lfs.EndpointUnavailableError{Op: "lock-unlock", Endpoint: lfs.RedactEndpoint(targetURL), Reason: "200 unlock response omitted lock object"}
			}
			return lfs.Lock{}, decErr
		}
		return lk, nil

	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return lfs.Lock{}, &lfs.LockNotFoundError{
			Op:     "lock-unlock",
			LockID: lockID,
		}

	default:
		return lfs.Lock{}, ParseStatusRejection("lock-unlock", targetURL, resp, b.MaxJSONBytes, lfs.PayloadPair{}, lockID, false)
	}
}

// LockListFilter configures [LockClient.List] and [LockClient.ListAll].
type LockListFilter struct {
	Path    string
	ID      lfs.LockID
	Cursor  string
	Limit   int
	RefSpec string
}

// DefaultLockListFilter returns zero-valued [LockListFilter].
func DefaultLockListFilter() LockListFilter { return LockListFilter{} }

// List executes one `GET <endpoint>/locks` page.
func (c *LockClient) List(ctx context.Context, filter LockListFilter) (lfs.LockListPage, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in LockClient.List is misuse")
	}
	if c == nil || c.engine == nil {
		return lfs.LockListPage{}, &lfs.InvalidOptionsError{Op: "lock-list", Option: "Client", Reason: "nil Client"}
	}
	if filter.Limit < 0 {
		return lfs.LockListPage{}, &lfs.InvalidOptionsError{Op: "lock-list", Option: "Limit", Reason: "Limit must be non-negative"}
	}
	if filter.Path != "" {
		if err := lfs.ValidateLockPath(filter.Path); err != nil {
			return lfs.LockListPage{}, err
		}
	}
	b := c.engine.Bounds()
	if b.MaxJSONBytes == 0 {
		return lfs.LockListPage{}, &lfs.LimitExceededError{Op: "lock-list", LimitName: "MaxJSONBytes", Limit: 0, Reason: "zero MaxJSONBytes admits no lock listing"}
	}
	baseURL, uErr := AppendEndpointPath(c.engine.Endpoint(), "/locks")
	if uErr != nil {
		return lfs.LockListPage{}, uErr
	}
	parsedU, _ := url.Parse(baseURL)
	q := parsedU.Query()
	if filter.Path != "" {
		q.Set("path", filter.Path)
	}
	if !filter.ID.IsZero() {
		q.Set("id", string(filter.ID))
	}
	if filter.Cursor != "" {
		q.Set("cursor", filter.Cursor)
	}
	if filter.Limit > 0 {
		q.Set("limit", strconv.Itoa(filter.Limit))
	}
	if filter.RefSpec != "" {
		q.Set("refspec", filter.RefSpec)
	}
	parsedU.RawQuery = q.Encode()
	targetURL := parsedU.String()

	if err := ctx.Err(); err != nil {
		return lfs.LockListPage{}, err
	}

	var lastErr error
	for attempt := 0; attempt <= b.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return lfs.LockListPage{}, err
		}
		resp, doErr := c.engine.Do(ctx, ExchangeRequest{
			Op:           "lock-list",
			Method:       http.MethodGet,
			URL:          targetURL,
			Operation:    lfs.TransferDownload,
			UseHybridSSH: true,
			Headers: map[string]string{
				"Accept": MediaTypeLFSJSON,
			},
		})
		if doErr != nil {
			if IsReplayableTransportError(doErr) && attempt < b.MaxRetries {
				lastErr = doErr
				if sErr := sleepCancellable(ctx, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now())); sErr != nil {
					return lfs.LockListPage{}, sErr
				}
				continue
			}
			return lfs.LockListPage{}, doErr
		}
		if IsRetryableHTTPStatus(resp.StatusCode) && attempt < b.MaxRetries {
			wait := ComputeRetryWait(resp.Header, attempt, b.MaxRetryDelay, c.engine.Now())
			lastErr = ParseStatusRejection("lock-list", targetURL, resp, b.MaxJSONBytes, lfs.PayloadPair{}, "", false)
			if sErr := sleepCancellable(ctx, wait); sErr != nil {
				return lfs.LockListPage{}, sErr
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return lfs.LockListPage{}, ParseStatusRejection("lock-list", targetURL, resp, b.MaxJSONBytes, lfs.PayloadPair{}, "", false)
		}
		raw, rErr := ReadBoundedBody("lock-list", "MaxJSONBytes", resp.Body, b.MaxJSONBytes)
		_ = resp.Body.Close()
		if rErr != nil {
			return lfs.LockListPage{}, rErr
		}
		locks, nextCursor, decErr := DecodeListLocksResponse(raw, targetURL)
		if decErr != nil {
			return lfs.LockListPage{}, decErr
		}
		return lfs.LockListPage{
			Locks:      locks,
			NextCursor: nextCursor,
		}, nil
	}
	return lfs.LockListPage{}, lastErr
}

// ListAll follows `next_cursor` across `GET <endpoint>/locks` pages within
// `Bounds.MaxPages`, rejecting repeated non-empty cursors as malformed protocol
// data.
func (c *LockClient) ListAll(ctx context.Context, filter LockListFilter) ([]lfs.Lock, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in LockClient.ListAll is misuse")
	}
	if c == nil || c.engine == nil {
		return nil, &lfs.InvalidOptionsError{Op: "lock-list", Option: "Client", Reason: "nil Client"}
	}
	maxPages := c.engine.Bounds().MaxPages
	seen := make(map[string]bool)
	cur := filter
	if cur.Cursor != "" {
		seen[cur.Cursor] = true
	}
	all := []lfs.Lock{}
	pages := 0
	for {
		if pages >= maxPages {
			return nil, &lfs.LimitExceededError{
				Op:          "lock-list",
				LimitName:   "MaxPages",
				Limit:       int64(maxPages),
				Observed:    int64(pages + 1),
				HasObserved: true,
				Reason:      "lock listing exceeded MaxPages",
			}
		}
		page, err := c.List(ctx, cur)
		if err != nil {
			return nil, err
		}
		pages++
		all = append(all, page.Locks...)
		if page.NextCursor == "" {
			return all, nil
		}
		if seen[page.NextCursor] {
			return nil, &lfs.EndpointUnavailableError{
				Op:       "lock-list",
				Endpoint: lfs.RedactEndpoint(c.engine.Endpoint()),
				Reason:   "repeated non-empty next_cursor in lock list pagination",
			}
		}
		seen[page.NextCursor] = true
		cur.Cursor = page.NextCursor
	}
}

// LockVerifyOptions configures [LockClient.Verify] and [LockClient.VerifyAll].
type LockVerifyOptions struct {
	Cursor  string
	Limit   int
	RefName string
}

// DefaultLockVerifyOptions returns zero-valued [LockVerifyOptions].
func DefaultLockVerifyOptions() LockVerifyOptions { return LockVerifyOptions{} }

// Verify executes one `POST <endpoint>/locks/verify` page.
func (c *LockClient) Verify(ctx context.Context, opts LockVerifyOptions) (lfs.LockVerifyPage, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in LockClient.Verify is misuse")
	}
	if c == nil || c.engine == nil {
		return lfs.LockVerifyPage{}, &lfs.InvalidOptionsError{Op: "lock-verify", Option: "Client", Reason: "nil Client"}
	}
	if strings.ContainsAny(opts.RefName, "\x00\r\n") || strings.ContainsAny(opts.Cursor, "\x00\r\n") {
		return lfs.LockVerifyPage{}, &lfs.InvalidOptionsError{Op: "lock-verify", Option: "VerifyOptions", Reason: "Cursor or RefName contains NUL, CR, or LF"}
	}
	bodyBytes, err := EncodeVerifyLocksRequest(opts.Cursor, opts.Limit, opts.RefName)
	if err != nil {
		return lfs.LockVerifyPage{}, err
	}
	b := c.engine.Bounds()
	if b.MaxJSONBytes == 0 || int64(len(bodyBytes)) > b.MaxJSONBytes {
		return lfs.LockVerifyPage{}, &lfs.LimitExceededError{
			Op:          "lock-verify",
			LimitName:   "MaxJSONBytes",
			Limit:       b.MaxJSONBytes,
			Observed:    int64(len(bodyBytes)),
			HasObserved: true,
			Reason:      "lock verify JSON exceeds MaxJSONBytes",
		}
	}
	targetURL, uErr := AppendEndpointPath(c.engine.Endpoint(), "/locks/verify")
	if uErr != nil {
		return lfs.LockVerifyPage{}, uErr
	}
	if err := ctx.Err(); err != nil {
		return lfs.LockVerifyPage{}, err
	}

	var lastErr error
	for attempt := 0; attempt <= b.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return lfs.LockVerifyPage{}, err
		}
		resp, doErr := c.engine.Do(ctx, ExchangeRequest{
			Op:           "lock-verify",
			Method:       http.MethodPost,
			URL:          targetURL,
			Operation:    lfs.TransferUpload,
			UseHybridSSH: true,
			Headers: map[string]string{
				"Accept":       MediaTypeLFSJSON,
				"Content-Type": MediaTypeLFSJSONUTF8,
			},
			OpenBody: func() (io.ReadCloser, int64, error) {
				return io.NopCloser(bytes.NewReader(bodyBytes)), int64(len(bodyBytes)), nil
			},
			KnownLength: opt.Of(int64(len(bodyBytes))),
		})
		if doErr != nil {
			if IsReplayableTransportError(doErr) && attempt < b.MaxRetries {
				lastErr = doErr
				if sErr := sleepCancellable(ctx, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now())); sErr != nil {
					return lfs.LockVerifyPage{}, sErr
				}
				continue
			}
			return lfs.LockVerifyPage{}, doErr
		}
		if IsRetryableHTTPStatus(resp.StatusCode) && attempt < b.MaxRetries {
			wait := ComputeRetryWait(resp.Header, attempt, b.MaxRetryDelay, c.engine.Now())
			lastErr = ParseStatusRejection("lock-verify", targetURL, resp, b.MaxJSONBytes, lfs.PayloadPair{}, "", false)
			if sErr := sleepCancellable(ctx, wait); sErr != nil {
				return lfs.LockVerifyPage{}, sErr
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return lfs.LockVerifyPage{}, ParseStatusRejection("lock-verify", targetURL, resp, b.MaxJSONBytes, lfs.PayloadPair{}, "", false)
		}
		raw, rErr := ReadBoundedBody("lock-verify", "MaxJSONBytes", resp.Body, b.MaxJSONBytes)
		_ = resp.Body.Close()
		if rErr != nil {
			return lfs.LockVerifyPage{}, rErr
		}
		ours, theirs, nextCursor, decErr := DecodeVerifyLocksResponse(raw, targetURL)
		if decErr != nil {
			return lfs.LockVerifyPage{}, decErr
		}
		return lfs.LockVerifyPage{
			Ours:       ours,
			Theirs:     theirs,
			NextCursor: nextCursor,
		}, nil
	}
	return lfs.LockVerifyPage{}, lastErr
}

// VerifyAll follows `next_cursor` across `POST <endpoint>/locks/verify` pages
// within `Bounds.MaxPages`, rejecting repeated non-empty cursors as malformed
// protocol data and never returning an incomplete `ours`/`theirs` partition on
// error.
func (c *LockClient) VerifyAll(ctx context.Context, opts LockVerifyOptions) (ours, theirs []lfs.Lock, err error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in LockClient.VerifyAll is misuse")
	}
	if c == nil || c.engine == nil {
		return nil, nil, &lfs.InvalidOptionsError{Op: "lock-verify", Option: "Client", Reason: "nil Client"}
	}
	maxPages := c.engine.Bounds().MaxPages
	seen := make(map[string]bool)
	cur := opts
	if cur.Cursor != "" {
		seen[cur.Cursor] = true
	}
	accOurs := []lfs.Lock{}
	accTheirs := []lfs.Lock{}
	pages := 0
	for {
		if pages >= maxPages {
			return nil, nil, &lfs.LimitExceededError{
				Op:          "lock-verify",
				LimitName:   "MaxPages",
				Limit:       int64(maxPages),
				Observed:    int64(pages + 1),
				HasObserved: true,
				Reason:      "lock verification exceeded MaxPages",
			}
		}
		page, pErr := c.Verify(ctx, cur)
		if pErr != nil {
			return nil, nil, pErr
		}
		pages++
		accOurs = append(accOurs, page.Ours...)
		accTheirs = append(accTheirs, page.Theirs...)
		if page.NextCursor == "" {
			return accOurs, accTheirs, nil
		}
		if seen[page.NextCursor] {
			return nil, nil, &lfs.EndpointUnavailableError{
				Op:       "lock-verify",
				Endpoint: lfs.RedactEndpoint(c.engine.Endpoint()),
				Reason:   "repeated non-empty next_cursor in lock verification pagination",
			}
		}
		seen[page.NextCursor] = true
		cur.Cursor = page.NextCursor
	}
}

type sentTrackingReader struct {
	r      io.Reader
	onRead func()
}

func (s *sentTrackingReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 && s.onRead != nil {
		s.onRead()
	}
	return n, err
}

func (s *sentTrackingReader) Close() error { return nil }
