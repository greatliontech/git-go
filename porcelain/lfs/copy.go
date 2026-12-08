// Package lfs implements high-level Git LFS workflows over narrow lfs store
// and transfer capabilities, including store-to-store payload copying,
// pre-push upload and payload fetch orchestration, standalone-file transfers
// and agent servers, push-verdict checks, filter-process handlers, and
// reachable-pointer pruning. All store, transfer, and option dependencies are
// supplied explicitly without reading ambient configuration or OS globals.
//
// # Start Here
//
//   - [UploadBeforePush] and [FetchPayloads]: orchestrate multi-adapter LFS
//     payload uploads before push and payload downloads for pointer candidates.
//   - [CopyPayloads], [UploadStandaloneFile], [DownloadStandaloneFile], and
//     [ServeStandaloneFileAgent]: replicate payloads between stores and serve
//     local standalone-file transfers.
//   - [NewFilterProcessHandler] and [NewDelayedFilterProcessHandler]: build
//     version-2 filter-process handlers for clean and smudge workflows.
//   - [NewResolvablePointerVerdict] and [NewLockPushVerdict]: enforce pointer
//     resolvability and lock ownership checks during push admission.
//   - [Prune] and [ScanReachablePointers]: identify reachable LFS pointers
//     and prune unreferenced cached payloads.
package lfs

import (
	"bytes"
	"context"
	"io"

	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
)

// CopyOptions configures [CopyPayloads] using plain scalar fields paired with
// [DefaultCopyOptions].
type CopyOptions struct {
	Adapter string
	Bounds  lfs.IOBounds
}

// DefaultCopyOptions returns [CopyOptions] initialized with
// [lfs.DefaultIOBounds].
func DefaultCopyOptions() CopyOptions {
	return CopyOptions{
		Bounds: lfs.DefaultIOBounds(),
	}
}

// CopyPayloads copies or hard-links verified payload bytes for `pairs` from
// narrow `src` ([lfs.PayloadReader]) into narrow `dst` ([lfs.PayloadWriter]):
//   - skips writing any payload already held by `dst` when `dst` implements
//     [lfs.PayloadPresence] (discovered via [lfs.UnwrapPayloadAs]);
//   - attempts an atomic verified hard-link when `src` implements
//     [lfs.PayloadFileBorrower] and `dst` implements [lfs.PayloadFileLinker],
//     falling back to verified streaming `OpenPayload` -> `PutPayload` when
//     linking is unavailable or reports `linked == false`;
//   - confers zero shared-server repository availability (`RecordAvailability: false`).
func CopyPayloads(
	ctx context.Context,
	src lfs.PayloadReader,
	dst lfs.PayloadWriter,
	pairs []lfs.PayloadPair,
	opts CopyOptions,
) ([]lfshttp.ItemOutcome, error) {
	if ctx == nil {
		panic("porcelain/lfs: nil context.Context in CopyPayloads is misuse")
	}
	if src == nil {
		return nil, &lfs.InvalidOptionsError{Op: "copy-payloads", Option: "Source", Reason: "Source PayloadReader is required"}
	}
	if dst == nil {
		return nil, &lfs.InvalidOptionsError{Op: "copy-payloads", Option: "Destination", Reason: "Destination PayloadWriter is required"}
	}
	if err := lfs.ValidateIOBounds("copy-payloads", opts.Bounds); err != nil {
		return nil, err
	}
	dedupPairs, err := lfs.ValidateBatchPairs("copy-payloads", pairs)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	adapter := opts.Adapter
	if adapter == "" {
		adapter = "copy"
	}
	return copyPayloadsWithDirection(ctx, "copy-payloads", adapter, false, src, dst, dedupPairs, opts.Bounds)
}

func copyPayloadsWithDirection(
	ctx context.Context,
	opName string,
	adapter string,
	isUpload bool,
	src lfs.PayloadReader,
	dst lfs.PayloadWriter,
	dedupPairs []lfs.PayloadPair,
	bounds lfs.IOBounds,
) ([]lfshttp.ItemOutcome, error) {
	presence, hasPresence := lfs.UnwrapPayloadAs[lfs.PayloadPresence](dst)
	outcomes := make([]lfshttp.ItemOutcome, len(dedupPairs))
	var firstErr error
	for i, pair := range dedupPairs {
		outcomes[i].Pair = pair
		outcomes[i].Adapter = adapter
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		if err := lfs.CheckKnownSizeAdmission(opName, pair.Size, bounds); err != nil {
			outcomes[i].Err = err
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		if hasPresence && presence != nil {
			hasDst, hErr := presence.HasPayload(ctx, pair)
			if hErr != nil {
				outcomes[i].Err = hErr
				if firstErr == nil {
					firstErr = hErr
				}
				continue
			}
			if hasDst {
				outcomes[i].SkippedExisting = true
				if isUpload {
					outcomes[i].Uploaded = true
				}
				continue
			}
		}

		if pair.Size == 0 {
			if isUpload {
				outcomes[i].Uploaded = true
				continue
			}
			putRes, pErr := dst.PutPayload(ctx, bytes.NewReader(nil), lfs.PutPayloadOptions{
				Expected: pair,
				Bounds:   bounds,
			})
			if pErr != nil {
				outcomes[i].Err = pErr
				if firstErr == nil {
					firstErr = pErr
				}
				continue
			}
			outcomes[i].PutResult = putRes
			outcomes[i].Downloaded = true
			continue
		}

		putRes, cErr := copyOrHardLinkSinglePayload(ctx, src, dst, pair, bounds)
		if cErr != nil {
			outcomes[i].Err = cErr
			if firstErr == nil {
				firstErr = cErr
			}
			continue
		}
		outcomes[i].PutResult = putRes
		if isUpload {
			outcomes[i].Uploaded = true
		} else {
			outcomes[i].Downloaded = true
		}
	}
	return outcomes, firstErr
}

func copyOrHardLinkSinglePayload(
	ctx context.Context,
	src lfs.PayloadReader,
	dst lfs.PayloadWriter,
	pair lfs.PayloadPair,
	bounds lfs.IOBounds,
) (lfs.PutPayloadResult, error) {
	putOpts := lfs.PutPayloadOptions{
		Expected: pair,
		Bounds:   bounds,
	}
	if borrower, hasBorrow := lfs.UnwrapPayloadAs[lfs.PayloadFileBorrower](src); hasBorrow && borrower != nil {
		if dstLinker, hasDstLink := lfs.UnwrapPayloadAs[lfs.PayloadFileLinker](dst); hasDstLink && dstLinker != nil {
			srcPath, releaseFn, ok, bErr := borrower.BorrowPayloadFile(ctx, pair)
			if bErr != nil {
				return lfs.PutPayloadResult{}, bErr
			}
			if ok && srcPath != "" {
				putRes, linked, lErr := dstLinker.LinkVerifiedPayload(ctx, srcPath, putOpts)
				if releaseFn != nil {
					_ = releaseFn()
				}
				if lErr != nil {
					return lfs.PutPayloadResult{}, lErr
				}
				if linked {
					return putRes, nil
				}
			} else if releaseFn != nil {
				_ = releaseFn()
			}
		}
	}

	rc, err := src.OpenPayload(ctx, pair, bounds)
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}
	putRes, putErr := dst.PutPayload(ctx, wrapReaderOnly{rc}, putOpts)
	closeErr := rc.Close()
	if putErr != nil {
		return lfs.PutPayloadResult{}, putErr
	}
	return putRes, closeErr
}

type wrapReaderOnly struct {
	r io.Reader
}

func (w wrapReaderOnly) Read(p []byte) (int, error) {
	return w.r.Read(p)
}
