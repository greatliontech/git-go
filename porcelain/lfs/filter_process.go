package lfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/worktree/filterproto"
)

// NewFilterProcessHandler constructs a version-2 pkt-line [filterproto.Handler]
// serving `clean` and `smudge` over [filterproto.Serve] without advertising
// `delay`.
func NewFilterProcessHandler(opts lfs.FilterOptions) (filterproto.Handler, error) {
	if err := lfs.ValidateIOBounds("filter-process", opts.Bounds); err != nil {
		return nil, err
	}
	if _, err := lfs.ValidateExtensions(opts.Extensions); err != nil {
		return nil, err
	}
	return filterproto.HandlerFunc(func(ctx context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
		switch req.Direction {
		case filterproto.DirectionClean:
			res, err := lfs.Clean(ctx, req.Pathname, content, opts)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return filterproto.Response{}, err
				}
				return filterproto.Response{Status: filterproto.StatusError}, nil
			}
			return filterproto.Response{
				Status:  filterproto.StatusSuccess,
				Content: bytes.NewReader(res.PointerBytes),
			}, nil
		case filterproto.DirectionSmudge:
			var out bytes.Buffer
			if _, err := lfs.Smudge(ctx, req.Pathname, content, &out, opts); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return filterproto.Response{}, err
				}
				return filterproto.Response{Status: filterproto.StatusError}, nil
			}
			return filterproto.Response{
				Status:  filterproto.StatusSuccess,
				Content: bytes.NewReader(out.Bytes()),
			}, nil
		default:
			return filterproto.Response{Status: filterproto.StatusError}, nil
		}
	}), nil
}

// DelayedSmudgeScheduler coordinates background payload acquisition for a
// version-2 `filter-process` server advertising `delay`.
type DelayedSmudgeScheduler interface {
	StartDelayedSmudge(ctx context.Context, path string, ptr lfs.Pointer) error
	ReadyPaths(ctx context.Context) ([]string, error)
}

// NewDelayedFilterProcessHandler constructs a version-2
// [filterproto.DelayHandler] advertising `delay` only when an explicit
// [DelayedSmudgeScheduler] is supplied.
func NewDelayedFilterProcessHandler(opts lfs.FilterOptions, scheduler DelayedSmudgeScheduler) (filterproto.DelayHandler, error) {
	if scheduler == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "filter-process",
			Option: "Scheduler",
			Reason: "DelayedSmudgeScheduler is required to advertise delay capability",
		}
	}
	base, err := NewFilterProcessHandler(opts)
	if err != nil {
		return nil, err
	}

	var mu sync.Mutex
	delayedPtrs := make(map[string]lfs.Pointer)

	return filterproto.NewDelayHandler(
		func(ctx context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
			if req.Direction == filterproto.DirectionSmudge {
				// Read up to MaxPointerBytes+1 to distinguish:
				// (a) final empty-content retrieval call (`CanDelay == false`) for an already-delayed pathname,
				// (b) initial `can-delay=1` smudge enqueue for a missing payload, and
				// (c) ordinary immediate smudge.
				raw, rErr := io.ReadAll(io.LimitReader(content, lfs.MaxPointerBytes+1))
				if rErr != nil {
					return filterproto.Response{}, rErr
				}
				if len(raw) == 0 {
					mu.Lock()
					savedPtr, wasDelayed := delayedPtrs[req.Pathname]
					if wasDelayed {
						delete(delayedPtrs, req.Pathname)
					}
					mu.Unlock()
					if wasDelayed {
						var out bytes.Buffer
						if _, sErr := lfs.Smudge(ctx, req.Pathname, bytes.NewReader(savedPtr.RawBytes()), &out, opts); sErr != nil {
							if errors.Is(sErr, context.Canceled) || errors.Is(sErr, context.DeadlineExceeded) {
								return filterproto.Response{}, sErr
							}
							return filterproto.Response{Status: filterproto.StatusError}, nil
						}
						return filterproto.Response{
							Status:  filterproto.StatusSuccess,
							Content: bytes.NewReader(out.Bytes()),
						}, nil
					}
				}
				if len(raw) > 0 {
					mu.Lock()
					_, alreadyQueued := delayedPtrs[req.Pathname]
					mu.Unlock()
					if alreadyQueued {
						return filterproto.Response{Status: filterproto.StatusError}, nil
					}
				}
				if req.CanDelay && len(raw) < lfs.MaxPointerBytes {
					if ptr, isPtr := lfs.RecognizePointer(raw); isPtr && !ptr.IsZeroSize() && opts.Selection.Selects(req.Pathname) && opts.Store != nil {
						pair := ptr.Pair()
						if pair.ValidateForStorage("smudge") == nil && lfs.CheckKnownSizeAdmission("smudge", ptr.Size(), opts.Bounds) == nil {
							hasLocal, hErr := opts.Store.HasPayload(ctx, pair)
							if hErr == nil && !hasLocal {
								if dErr := scheduler.StartDelayedSmudge(ctx, req.Pathname, ptr); dErr != nil {
									if errors.Is(dErr, context.Canceled) || errors.Is(dErr, context.DeadlineExceeded) {
										return filterproto.Response{}, dErr
									}
									var fbBuf bytes.Buffer
									if _, fbErr := lfs.HandleSmudgeFallback(req.Pathname, ptr, &fbBuf, opts, dErr); fbErr == nil {
										return filterproto.Response{
											Status:  filterproto.StatusSuccess,
											Content: bytes.NewReader(fbBuf.Bytes()),
										}, nil
									}
									return filterproto.Response{Status: filterproto.StatusError}, nil
								}
								mu.Lock()
								delayedPtrs[req.Pathname] = ptr
								mu.Unlock()
								return filterproto.Response{Status: filterproto.StatusDelayed}, nil
							}
						}
					}
				}
				return base.HandleFilter(ctx, req, io.MultiReader(bytes.NewReader(raw), content))
			}
			return base.HandleFilter(ctx, req, content)
		},
		func(ctx context.Context) ([]string, filterproto.ResponseStatus, error) {
			paths, err := scheduler.ReadyPaths(ctx)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, 0, err
				}
				return nil, filterproto.StatusError, nil
			}
			return paths, filterproto.StatusSuccess, nil
		},
	)
}
