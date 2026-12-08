package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// ParseTusUploadOffset parses the `Upload-Offset` HTTP header as a non-negative
// signed 64-bit decimal integer without sign prefixes, failing missing or
// invalid headers as [*lfs.EndpointUnavailableError].
func ParseTusUploadOffset(op, endpoint string, h http.Header) (int64, error) {
	endpoint = lfs.RedactEndpoint(endpoint)
	raw := strings.TrimSpace(h.Get("Upload-Offset"))
	if raw == "" {
		return 0, &lfs.EndpointUnavailableError{
			Op:       op,
			Endpoint: endpoint,
			Adapter:  "tus",
			Reason:   "missing Upload-Offset header in tus HEAD response",
		}
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, &lfs.EndpointUnavailableError{
				Op:       op,
				Endpoint: endpoint,
				Adapter:  "tus",
				Reason:   "invalid non-decimal Upload-Offset header in tus HEAD response",
			}
		}
	}
	off, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || off < 0 {
		return 0, &lfs.EndpointUnavailableError{
			Op:       op,
			Endpoint: endpoint,
			Adapter:  "tus",
			Reason:   "Upload-Offset overflows signed 64-bit integer",
		}
	}
	return off, nil
}

func (c *Client) uploadTusItem(
	ctx context.Context,
	store lfs.PayloadReader,
	initialObj BatchResponseObject,
	refName string,
	offered []string,
) ItemOutcome {
	b := c.engine.Bounds()
	pair := initialObj.Pair
	out := ItemOutcome{Pair: pair, Adapter: "tus"}

	upAct := initialObj.Actions["upload"]
	verAct, hasVer := initialObj.Actions["verify"]
	authenticated := initialObj.Authenticated.IsTrue()

	var lastErr error
	var everSentPatchBytes atomic.Bool

	for attempt := 0; attempt <= b.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			out.Err = err
			return out
		}
		if upAct.ExpiredAt(c.engine.Now()) {
			if attempt == b.MaxRetries {
				out.Err = &lfs.EndpointUnavailableError{
					Op:       "tus-upload",
					Endpoint: lfs.RedactEndpoint(upAct.Href),
					Adapter:  "tus",
					Reason:   "tus upload action remained expired after MaxRetries",
				}
				return out
			}
			_, refreshed, rErr := c.Batch(ctx, lfs.TransferUpload, []lfs.PayloadPair{pair}, refName, offered)
			if rErr != nil {
				out.Err = rErr
				return out
			}
			if refreshed[0].Error != nil {
				out.Err = ObjectErrorToErr(lfs.TransferUpload, c.engine.Endpoint(), pair, refreshed[0].Error)
				return out
			}
			if len(refreshed[0].Actions) == 0 {
				out.SkippedExisting = true
				return out
			}
			upAct = refreshed[0].Actions["upload"]
			verAct, hasVer = refreshed[0].Actions["verify"]
			authenticated = refreshed[0].Authenticated.IsTrue()
			continue
		}

		// Step 1: Always HEAD before sending or retrying PATCH!
		headResp, hDoErr := c.engine.Do(ctx, ExchangeRequest{
			Op:        "tus-head",
			Method:    http.MethodHead,
			URL:       upAct.Href,
			Origin:    urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: "lfs-tus-action", Base: c.engine.Endpoint()},
			Operation: lfs.TransferUpload,
			Headers: map[string]string{
				"Tus-Resumable": TusProtocolVersion,
			},
			ActionHeaders: upAct.Header(),
			Authenticated: authenticated,
		})
		if hDoErr != nil {
			if IsReplayableTransportError(hDoErr) && attempt < b.MaxRetries {
				lastErr = hDoErr
				if sErr := sleepCancellable(ctx, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now())); sErr != nil {
					out.Err = sErr
					return out
				}
				continue
			}
			if everSentPatchBytes.Load() {
				out.Err = &lfs.OutcomeUnknownError{
					Op:     "tus-upload",
					Pair:   pair,
					Reason: "failed querying tus Upload-Offset after interrupted PATCH",
					Cause:  hDoErr,
				}
				return out
			}
			out.Err = hDoErr
			return out
		}

		if IsRetryableHTTPStatus(headResp.StatusCode) && attempt < b.MaxRetries {
			wait := ComputeRetryWait(headResp.Header, attempt, b.MaxRetryDelay, c.engine.Now())
			lastErr = ParseStatusRejection("tus-head", upAct.Href, headResp, b.MaxJSONBytes, pair, "", false)
			if sErr := sleepCancellable(ctx, wait); sErr != nil {
				out.Err = sErr
				return out
			}
			continue
		}
		if headResp.StatusCode < 200 || headResp.StatusCode >= 300 {
			out.Err = ParseStatusRejection("tus-head", upAct.Href, headResp, b.MaxJSONBytes, pair, "", false)
			return out
		}
		offset, offErr := ParseTusUploadOffset("tus-head", upAct.Href, headResp.Header)
		drainAndCloseResponse(headResp)
		if offErr != nil {
			out.Err = offErr
			return out
		}

		// Offset >= size means already uploaded without PATCH or verify!
		if offset >= pair.Size {
			out.SkippedExisting = true
			return out
		}

		// Step 2: PATCH suffix `[offset, pair.Size)`.
		suffixLen := pair.Size - offset
		var localErrMu sync.Mutex
		var localErr error
		setLocalErr := func(e error) {
			localErrMu.Lock()
			localErr = e
			localErrMu.Unlock()
		}
		getLocalErr := func() error {
			localErrMu.Lock()
			defer localErrMu.Unlock()
			return localErr
		}
		var patchBytesSent atomic.Int64
		var openedOnce atomic.Bool

		patchResp, pDoErr := c.engine.Do(ctx, ExchangeRequest{
			Op:        "tus-patch",
			Method:    http.MethodPatch,
			URL:       upAct.Href,
			Origin:    urlpolicy.Origin{Kind: urlpolicy.OriginHelper, Source: "lfs-tus-action", Base: c.engine.Endpoint()},
			Operation: lfs.TransferUpload,
			Headers: map[string]string{
				"Tus-Resumable": TusProtocolVersion,
				"Upload-Offset": strconv.FormatInt(offset, 10),
				"Content-Type":  MediaTypeTusOffsetStream,
			},
			ActionHeaders: upAct.Header(),
			Authenticated: authenticated,
			OpenBody: func() (io.ReadCloser, int64, error) {
				if openedOnce.Load() && patchBytesSent.Load() > 0 {
					// Never blindly replay PATCH at an assumed offset once bytes were sent; force
					// outer retry loop to repeat HEAD first!
					return nil, 0, &tusNeedsHeadError{}
				}
				openedOnce.Store(true)
				rc, oErr := store.OpenPayload(ctx, pair, b.PayloadBounds)
				if oErr != nil {
					setLocalErr(oErr)
					return nil, 0, oErr
				}
				if offset > 0 {
					if seeker, ok := rc.(io.Seeker); ok {
						if _, seekErr := seeker.Seek(offset, io.SeekStart); seekErr != nil {
							_ = rc.Close()
							setLocalErr(seekErr)
							return nil, 0, seekErr
						}
					} else if _, skipErr := io.CopyN(io.Discard, rc, offset); skipErr != nil {
						_ = rc.Close()
						setLocalErr(skipErr)
						return nil, 0, skipErr
					}
				}
				return &countingReadCloser{
					rc: rc,
					onRead: func(n int) {
						patchBytesSent.Add(int64(n))
						everSentPatchBytes.Store(true)
					},
					onErr: setLocalErr,
				}, suffixLen, nil
			},
			KnownLength: opt.Of(suffixLen),
		})

		if pDoErr != nil {
			if lErr := getLocalErr(); lErr != nil {
				out.Err = lErr
				return out
			}
			var needsHead *tusNeedsHeadError
			if (errors.As(pDoErr, &needsHead) || IsReplayableTransportError(pDoErr)) && attempt < b.MaxRetries {
				lastErr = pDoErr
				if sErr := sleepCancellable(ctx, ComputeRetryWait(nil, attempt, b.MaxRetryDelay, c.engine.Now())); sErr != nil {
					out.Err = sErr
					return out
				}
				continue
			}
			if patchBytesSent.Load() > 0 || everSentPatchBytes.Load() {
				out.Err = &lfs.OutcomeUnknownError{
					Op:     "tus-patch",
					Pair:   pair,
					Reason: "lost HTTP response during tus PATCH upload",
					Cause:  pDoErr,
				}
				return out
			}
			out.Err = pDoErr
			return out
		}

		if (IsRetryableHTTPStatus(patchResp.StatusCode) || patchResp.StatusCode == http.StatusConflict) && attempt < b.MaxRetries {
			wait := ComputeRetryWait(patchResp.Header, attempt, b.MaxRetryDelay, c.engine.Now())
			lastErr = ParseStatusRejection("tus-patch", upAct.Href, patchResp, b.MaxJSONBytes, pair, "", false)
			if sErr := sleepCancellable(ctx, wait); sErr != nil {
				out.Err = sErr
				return out
			}
			continue
		}
		if patchResp.StatusCode < 200 || patchResp.StatusCode >= 300 {
			out.Err = ParseStatusRejection("tus-patch", upAct.Href, patchResp, b.MaxJSONBytes, pair, "", false)
			return out
		}
		drainAndCloseResponse(patchResp)

		// 2xx accepted without requiring response Upload-Offset or Tus-Resumable echo!
		out.Uploaded = true
		if hasVer {
			if vErr := c.VerifyAction(ctx, pair, verAct, authenticated, refName, offered); vErr != nil {
				out.Err = vErr
				return out
			}
			out.Verified = true
		}
		return out
	}

	if everSentPatchBytes.Load() && lastErr != nil {
		out.Err = &lfs.OutcomeUnknownError{
			Op:     "tus-patch",
			Pair:   pair,
			Reason: "exhausted tus upload retries after sending partial bytes",
			Cause:  lastErr,
		}
		return out
	}
	out.Err = lastErr
	return out
}

type tusNeedsHeadError struct{}

func (tusNeedsHeadError) Error() string {
	return "tus PATCH requires fresh HEAD offset query before replay"
}

// MemoryTusOptions configures [NewMemoryTusUploadStoreWithOptions] using plain
// scalar bounds paired with [DefaultMemoryTusOptions].
type MemoryTusOptions struct {
	MaxTotalBytes    int64
	MaxActiveUploads int
	IdleTTL          time.Duration
}

// DefaultMemoryTusOptions returns bounded defaults (`256 MiB` aggregate
// partial bytes, `1024` active uploads, and a `1h` idle TTL).
func DefaultMemoryTusOptions() MemoryTusOptions {
	return MemoryTusOptions{
		MaxTotalBytes:    256 << 20,
		MaxActiveUploads: 1024,
		IdleTTL:          time.Hour,
	}
}

type tusKey struct {
	repo lfs.RepositoryID
	pair lfs.PayloadPair
}

type memTusEntry struct {
	mu        sync.Mutex
	data      []byte
	updatedAt time.Time
	active    int
}

type memoryTusUploadStore struct {
	opts       MemoryTusOptions
	mu         sync.Mutex
	entries    map[tusKey]*memTusEntry
	totalBytes int64
}

// NewMemoryTusUploadStore constructs a bounded in-memory [lfs.TusUploadStore]
// initialized with [DefaultMemoryTusOptions].
func NewMemoryTusUploadStore() lfs.TusUploadStore {
	st, _ := NewMemoryTusUploadStoreWithOptions(DefaultMemoryTusOptions())
	return st
}

// NewMemoryTusUploadStoreWithOptions validates opts and constructs a bounded
// in-memory [lfs.TusUploadStore].
func NewMemoryTusUploadStoreWithOptions(opts MemoryTusOptions) (lfs.TusUploadStore, error) {
	if opts.MaxTotalBytes < 0 {
		return nil, &lfs.InvalidOptionsError{
			Op:     "memory-tus-store",
			Option: "MaxTotalBytes",
			Reason: "MaxTotalBytes must be non-negative",
		}
	}
	if opts.MaxActiveUploads < 0 {
		return nil, &lfs.InvalidOptionsError{
			Op:     "memory-tus-store",
			Option: "MaxActiveUploads",
			Reason: "MaxActiveUploads must be non-negative",
		}
	}
	if opts.IdleTTL < 0 {
		return nil, &lfs.InvalidOptionsError{
			Op:     "memory-tus-store",
			Option: "IdleTTL",
			Reason: "IdleTTL must be non-negative",
		}
	}
	return &memoryTusUploadStore{
		opts:    opts,
		entries: make(map[tusKey]*memTusEntry),
	}, nil
}

func (s *memoryTusUploadStore) evictExpiredLocked(cutoff time.Time) int {
	if cutoff.IsZero() {
		return 0
	}
	pruned := 0
	for k, e := range s.entries {
		if e.active > 0 {
			continue
		}
		if !e.updatedAt.IsZero() && e.updatedAt.Before(cutoff) {
			s.totalBytes -= int64(len(e.data))
			e.data = nil
			delete(s.entries, k)
			pruned++
		}
	}
	return pruned
}

func (s *memoryTusUploadStore) acquireExisting(repo lfs.RepositoryID, pair lfs.PayloadPair) (*memTusEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[tusKey{repo: repo, pair: pair}]
	if !ok {
		return nil, false
	}
	e.active++
	return e, true
}

func (s *memoryTusUploadStore) acquireOrCreate(repo lfs.RepositoryID, pair lfs.PayloadPair, now time.Time) (*memTusEntry, error) {
	effNow := now
	if effNow.IsZero() {
		effNow = time.Now().UTC()
	} else {
		effNow = effNow.UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opts.IdleTTL > 0 {
		s.evictExpiredLocked(effNow.Add(-s.opts.IdleTTL))
	}
	k := tusKey{repo: repo, pair: pair}
	e, ok := s.entries[k]
	if !ok {
		if len(s.entries) >= s.opts.MaxActiveUploads {
			return nil, &lfs.LimitExceededError{
				Op:          "serve-tus-patch",
				LimitName:   "MaxActiveUploads",
				Limit:       int64(s.opts.MaxActiveUploads),
				Observed:    int64(len(s.entries) + 1),
				HasObserved: true,
				Reason:      "in-memory tus active upload count exceeded MaxActiveUploads",
			}
		}
		e = &memTusEntry{updatedAt: effNow}
		s.entries[k] = e
	}
	e.active++
	return e, nil
}

func (s *memoryTusUploadStore) releaseActive(e *memTusEntry) {
	s.mu.Lock()
	e.active--
	s.mu.Unlock()
}

func (s *memoryTusUploadStore) reserveBytes(n int64, now time.Time) error {
	if n <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.totalBytes+n > s.opts.MaxTotalBytes {
		if s.opts.IdleTTL > 0 && !now.IsZero() {
			s.evictExpiredLocked(now.UTC().Add(-s.opts.IdleTTL))
		}
	}
	if s.totalBytes+n > s.opts.MaxTotalBytes {
		return &lfs.LimitExceededError{
			Op:          "serve-tus-patch",
			LimitName:   "MaxTotalBytes",
			Limit:       s.opts.MaxTotalBytes,
			Observed:    s.totalBytes + n,
			HasObserved: true,
			Reason:      "in-memory tus partial bytes exceeded MaxTotalBytes",
		}
	}
	s.totalBytes += n
	return nil
}

func (s *memoryTusUploadStore) dropEntryLocked(repo lfs.RepositoryID, pair lfs.PayloadPair, entry *memTusEntry) []byte {
	complete := entry.data
	freed := int64(len(complete))
	entry.data = nil
	s.mu.Lock()
	s.totalBytes -= freed
	delete(s.entries, tusKey{repo: repo, pair: pair})
	s.mu.Unlock()
	return complete
}

func (s *memoryTusUploadStore) CurrentOffset(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (int64, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in TusUploadStore.CurrentOffset is misuse")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	entry, ok := s.acquireExisting(repo, pair)
	if !ok {
		return 0, nil
	}
	defer s.releaseActive(entry)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return int64(len(entry.data)), nil
}

func (s *memoryTusUploadStore) AppendAndMaybePublish(
	ctx context.Context,
	repo lfs.RepositoryID,
	uploader lfs.PrincipalID,
	pair lfs.PayloadPair,
	expectedOffset int64,
	r io.Reader,
	bounds lfs.IOBounds,
	payloads lfs.ServerPayloadStore,
	now time.Time,
) (newOffset int64, published *lfs.PutPayloadResult, conflict bool, err error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in TusUploadStore.AppendAndMaybePublish is misuse")
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, false, err
	}
	effNow := now
	if effNow.IsZero() {
		effNow = time.Now().UTC()
	} else {
		effNow = effNow.UTC()
	}
	entry, aErr := s.acquireOrCreate(repo, pair, effNow)
	if aErr != nil {
		return 0, nil, false, aErr
	}
	defer s.releaseActive(entry)

	entry.mu.Lock()
	defer entry.mu.Unlock()

	cur := int64(len(entry.data))
	if expectedOffset != cur {
		if cur == 0 {
			s.dropEntryLocked(repo, pair, entry)
		}
		return cur, nil, true, nil
	}

	remaining := pair.Size - cur
	idleR := lfs.NewIdleBoundedReader(ctx, "serve-tus-patch", bounds.IdleTimeout, r)
	defer func() { _ = idleR.Close() }()
	var scratch [32 * 1024]byte
	for {
		if err := ctx.Err(); err != nil {
			if len(entry.data) == 0 {
				s.dropEntryLocked(repo, pair, entry)
				return 0, nil, false, err
			}
			s.mu.Lock()
			entry.updatedAt = effNow
			s.mu.Unlock()
			return int64(len(entry.data)), nil, false, err
		}
		maxRead := min(int64(len(scratch)), remaining-int64(len(entry.data)-int(cur))+1)
		if maxRead <= 0 {
			maxRead = 1
		}
		n, rErr := idleR.Read(scratch[:maxRead])
		if n > 0 {
			curLen := int64(len(entry.data))
			if curLen+int64(n) > bounds.MaxPayloadBytes {
				if len(entry.data) == 0 {
					s.dropEntryLocked(repo, pair, entry)
				}
				return curLen, nil, false, &lfs.LimitExceededError{
					Op:          "serve-tus-patch",
					LimitName:   "MaxPayloadBytes",
					Limit:       bounds.MaxPayloadBytes,
					Observed:    curLen + int64(n),
					HasObserved: true,
					Reason:      "tus PATCH exceeded MaxPayloadBytes",
				}
			}
			if (curLen-cur)+int64(n) > remaining {
				s.dropEntryLocked(repo, pair, entry)
				return 0, nil, false, &lfs.PayloadCorruptError{
					Op:            "serve-tus-patch",
					Repo:          repo,
					Expected:      pair,
					ActualSize:    curLen + int64(n),
					HasActualSize: true,
					Reason:        "tus PATCH exceeded declared payload size",
				}
			}
			if resErr := s.reserveBytes(int64(n), effNow); resErr != nil {
				if len(entry.data) == 0 {
					s.dropEntryLocked(repo, pair, entry)
				}
				return curLen, nil, false, resErr
			}
			entry.data = append(entry.data, scratch[:n]...)
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			if len(entry.data) == 0 {
				s.dropEntryLocked(repo, pair, entry)
				return 0, nil, false, rErr
			}
			// Retain bytes received prior to stream interruption so a subsequent HEAD +
			// PATCH can resume!
			s.mu.Lock()
			entry.updatedAt = effNow
			s.mu.Unlock()
			return int64(len(entry.data)), nil, false, rErr
		}
	}

	newOff := int64(len(entry.data))
	if newOff < pair.Size {
		s.mu.Lock()
		entry.updatedAt = effNow
		s.mu.Unlock()
		return newOff, nil, false, nil
	}

	// Complete bytes received: transfer slice ownership without cloning, verify SHA-256 + size, and atomically publish!
	complete := s.dropEntryLocked(repo, pair, entry)

	putRes, pubErr := payloads.UploadAvailablePayload(
		ctx,
		repo,
		uploader,
		bytes.NewReader(complete),
		pair,
		bounds,
		now,
	)
	if pubErr != nil {
		return 0, nil, false, fmt.Errorf("tus publish failed: %w", pubErr)
	}
	return newOff, &putRes, false, nil
}

func (s *memoryTusUploadStore) Abort(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) error {
	if ctx == nil {
		panic("lfs/http: nil context.Context in TusUploadStore.Abort is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	entry, ok := s.acquireExisting(repo, pair)
	if !ok {
		return nil
	}
	defer s.releaseActive(entry)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	s.dropEntryLocked(repo, pair, entry)
	return nil
}

func (s *memoryTusUploadStore) PruneExpired(ctx context.Context, cutoff time.Time) (int, error) {
	if ctx == nil {
		panic("lfs/http: nil context.Context in TusUploadStore.PruneExpired is misuse")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evictExpiredLocked(cutoff.UTC()), nil
}
