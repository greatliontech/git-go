package lfsfs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
)

// TusOptions configures [OpenTusTree] and [OpenTusStore] using plain scalar
// fields paired with [DefaultTusOptions].
type TusOptions struct {
	LockTimeout   time.Duration
	UnboundedWait bool
	CreateRoot    bool
	SharedPerm    fsio.SharedPerm
}

// DefaultTusOptions returns standard [TusOptions] with a 2s lock timeout and
// `CreateRoot: true`.
func DefaultTusOptions() TusOptions {
	return TusOptions{
		LockTimeout: DefaultLockTimeout,
		CreateRoot:  true,
	}
}

func validateTusOptions(opts TusOptions) error {
	if !opts.UnboundedWait && opts.LockTimeout < 0 {
		return &lfs.InvalidOptionsError{
			Op:     "open-fs-tus",
			Option: "LockTimeout",
			Reason: "LockTimeout must be non-negative unless UnboundedWait is true",
		}
	}
	return nil
}

type persistedTusMeta struct {
	Repo      string `json:"repo"`
	OID       string `json:"oid"`
	Size      int64  `json:"size"`
	UpdatedAt string `json:"updated_at"`
}

// TusStore is a confined directory-backed [lfs.TusUploadStore] streaming tus
// 1.0.0 partial uploads under `tus/` inside a [filetree.Tree] without buffering
// partial payloads in memory.
type TusStore struct {
	tree     filetree.Tree
	ownsTree bool
	opts     TusOptions

	mu     sync.Mutex
	closed bool
}

var _ lfs.TusUploadStore = (*TusStore)(nil)

// OpenTusTree constructs a confined [*TusStore] over `tree` without taking
// ownership of `tree.Close()`.
func OpenTusTree(ctx context.Context, tree filetree.Tree, opts TusOptions) (*TusStore, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in OpenTusTree is misuse")
	}
	if tree == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "open-fs-tus",
			Option: "Tree",
			Reason: "nil filetree.Tree",
		}
	}
	if err := validateTusOptions(opts); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &TusStore{
		tree: tree,
		opts: opts,
	}, nil
}

// OpenTusStore opens a confined OS directory [*TusStore] rooted at `rootDir`
// via [filetree.OpenOS].
func OpenTusStore(ctx context.Context, rootDir string, opts TusOptions) (*TusStore, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in OpenTusStore is misuse")
	}
	if err := validateTusOptions(opts); err != nil {
		return nil, err
	}
	if rootDir == "" || strings.ContainsRune(rootDir, '\x00') {
		return nil, &lfs.InvalidOptionsError{
			Op:     "open-fs-tus",
			Option: "RootDir",
			Reason: "tus store root directory path is empty or contains NUL",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "open-fs-tus",
			Option: "RootDir",
			Reason: "cannot resolve tus store root path",
			Cause:  err,
		}
	}
	tr, err := filetree.OpenOS(absRoot, filetree.OSOptions{
		CreateRoot: opts.CreateRoot,
		Perm:       opts.SharedPerm,
	})
	if err != nil {
		return nil, translateStorageError("open-fs-tus", lfs.PayloadPair{}, err)
	}
	ts, err := OpenTusTree(ctx, tr, opts)
	if err != nil {
		_ = tr.Close()
		return nil, err
	}
	ts.ownsTree = true
	return ts, nil
}

// Close closes the underlying [filetree.Tree] if owned by s.
func (s *TusStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	owns := s.ownsTree
	tr := s.tree
	s.mu.Unlock()
	if owns && tr != nil {
		return tr.Close()
	}
	return nil
}

func (s *TusStore) checkReady(op string) error {
	if s == nil || s.tree == nil {
		return &lfs.InvalidOptionsError{Op: op, Option: "TusStore", Reason: "nil lfsfs.TusStore"}
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return &filetree.StorageFailureError{Op: op, Err: os.ErrClosed}
	}
	return nil
}

func tusEntryPaths(repo lfs.RepositoryID, pair lfs.PayloadPair) (partRel, metaRel, lockRel string) {
	repoDigest, _ := lfs.HashBytes([]byte(repo))
	rh := repoDigest.OID.Hex()
	base := "tus/" + rh[0:2] + "/" + rh[2:4] + "/" + rh + "/" + pair.OID.Hex() + "-" + strconv.FormatInt(pair.Size, 10)
	return base + ".part", base + ".json", base + ".lock"
}

func (s *TusStore) withUploadLock(ctx context.Context, op string, repo lfs.RepositoryID, pair lfs.PayloadPair, fn func(partRel, metaRel string) error) error {
	partRel, metaRel, lockRel := tusEntryPaths(repo, pair)
	relLock, err := acquireConfinedTreeLock(
		ctx,
		s.tree,
		lockRel,
		effectiveWait(s.opts.LockTimeout, s.opts.UnboundedWait),
	)
	if err != nil {
		return translateStorageError(op, pair, err)
	}
	defer func() { _ = relLock() }()
	return fn(partRel, metaRel)
}

func (s *TusStore) removeEntryUnlocked(ctx context.Context, partRel, metaRel string) {
	bg := context.WithoutCancel(ctx)
	_ = s.tree.Remove(bg, partRel)
	_ = s.tree.Remove(bg, metaRel)
}

func (s *TusStore) inspectOffsetUnlocked(ctx context.Context, op string, repo lfs.RepositoryID, pair lfs.PayloadPair, partRel, metaRel string) (int64, error) {
	info, err := s.tree.Lstat(ctx, partRel)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, translateStorageError(op, pair, err)
	}
	if info.Kind != filetree.KindRegular {
		return 0, &lfs.PayloadCorruptError{
			Op:       op,
			Repo:     repo,
			Expected: pair,
			Reason:   "tus partial upload entry is not a regular file",
		}
	}
	if metaRaw, mErr := s.tree.ReadFile(ctx, metaRel); mErr == nil && len(bytes.TrimSpace(metaRaw)) > 0 {
		var meta persistedTusMeta
		if uErr := json.Unmarshal(metaRaw, &meta); uErr != nil || (meta.Repo != "" && meta.Repo != repo.String()) {
			return 0, &lfs.PayloadCorruptError{
				Op:       op,
				Repo:     repo,
				Expected: pair,
				Reason:   "corrupt or mismatched tus partial upload metadata",
				Cause:    uErr,
			}
		}
	}
	sz := int64(info.Size)
	if sz > pair.Size {
		s.removeEntryUnlocked(ctx, partRel, metaRel)
		return 0, &lfs.PayloadCorruptError{
			Op:            op,
			Repo:          repo,
			Expected:      pair,
			ActualSize:    sz,
			HasActualSize: true,
			Reason:        "stored tus partial upload exceeds declared payload size",
		}
	}
	return sz, nil
}

func (s *TusStore) writeMetaUnlocked(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair, metaRel string, now time.Time) error {
	raw, err := json.Marshal(persistedTusMeta{
		Repo:      repo.String(),
		OID:       pair.OID.Hex(),
		Size:      pair.Size,
		UpdatedAt: normalizedNowRFC3339(now),
	})
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := s.tree.PublishFile(context.WithoutCancel(ctx), metaRel, raw, filetree.WriteOptions{
		CreateParents: true,
	}); err != nil {
		return translateStorageError("tus-write-meta", pair, err)
	}
	return nil
}

// CurrentOffset returns the persisted byte offset of `(repo, pair)` in s.
func (s *TusStore) CurrentOffset(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (int64, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in TusStore.CurrentOffset is misuse")
	}
	if err := s.checkReady("tus-head"); err != nil {
		return 0, err
	}
	if repo.IsZero() {
		return 0, &lfs.InvalidOptionsError{Op: "tus-head", Option: "Repo", Reason: "repository identity is required"}
	}
	if err := pair.ValidateForStorage("tus-head"); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if pair.Size == 0 {
		return 0, nil
	}

	var cur int64
	err := s.withUploadLock(ctx, "tus-head", repo, pair, func(partRel, metaRel string) error {
		var iErr error
		cur, iErr = s.inspectOffsetUnlocked(ctx, "tus-head", repo, pair, partRel, metaRel)
		return iErr
	})
	return cur, err
}

// AppendAndMaybePublish streams a tus `PATCH` body onto disk at
// `expectedOffset`, retaining bytes received before any mid-stream interruption
// and verifying + publishing into `payloads` once `newOffset == pair.Size`.
func (s *TusStore) AppendAndMaybePublish(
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
		panic("lfsfs: nil context.Context in TusStore.AppendAndMaybePublish is misuse")
	}
	if err := s.checkReady("serve-tus-patch"); err != nil {
		return 0, nil, false, err
	}
	if repo.IsZero() {
		return 0, nil, false, &lfs.InvalidOptionsError{Op: "serve-tus-patch", Option: "Repo", Reason: "repository identity is required"}
	}
	if uploader.IsZero() {
		return 0, nil, false, &lfs.InvalidOptionsError{Op: "serve-tus-patch", Option: "Uploader", Repo: repo, Reason: "uploader principal identity is required"}
	}
	if err := pair.ValidateForStorage("serve-tus-patch"); err != nil {
		return 0, nil, false, err
	}
	if err := lfs.CheckKnownSizeAdmission("serve-tus-patch", pair.Size, bounds); err != nil {
		return 0, nil, false, err
	}
	if expectedOffset < 0 || expectedOffset > pair.Size {
		return 0, nil, false, &lfs.InvalidOptionsError{
			Op:     "serve-tus-patch",
			Option: "ExpectedOffset",
			Repo:   repo,
			Reason: "expected tus offset outside [0, pair.Size]",
		}
	}
	if r == nil {
		return 0, nil, false, &lfs.InvalidOptionsError{Op: "serve-tus-patch", Option: "Reader", Reason: "nil tus PATCH reader"}
	}
	if payloads == nil {
		return 0, nil, false, &lfs.InvalidOptionsError{Op: "serve-tus-patch", Option: "Payloads", Reason: "nil ServerPayloadStore"}
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, false, err
	}

	err = s.withUploadLock(ctx, "serve-tus-patch", repo, pair, func(partRel, metaRel string) error {
		cur, iErr := s.inspectOffsetUnlocked(ctx, "serve-tus-patch", repo, pair, partRel, metaRel)
		if iErr != nil {
			return iErr
		}
		if expectedOffset != cur {
			newOffset = cur
			conflict = true
			return nil
		}

		remaining := pair.Size - cur
		if remaining == 0 {
			idleR := lfs.NewIdleBoundedReader(ctx, "serve-tus-patch", bounds.IdleTimeout, r)
			defer func() { _ = idleR.Close() }()
			var extra [1]byte
			n, rErr := idleR.Read(extra[:])
			if n > 0 {
				s.removeEntryUnlocked(ctx, partRel, metaRel)
				newOffset = 0
				return &lfs.PayloadCorruptError{
					Op:            "serve-tus-patch",
					Repo:          repo,
					Expected:      pair,
					ActualSize:    cur + int64(n),
					HasActualSize: true,
					Reason:        "tus PATCH exceeded declared payload size",
				}
			}
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				newOffset = cur
				return rErr
			}
			newOffset = cur
		} else {
			pr, pw := io.Pipe()
			pubDone := make(chan error, 1)
			bgCtx := context.WithoutCancel(ctx)

			go func() {
				var src io.Reader = pr
				var existingWrap *closeOnEOFReader
				if cur > 0 {
					opened, oErr := s.tree.Open(bgCtx, partRel)
					if oErr != nil {
						_ = pr.CloseWithError(oErr)
						pubDone <- oErr
						return
					}
					existingWrap = &closeOnEOFReader{rc: opened}
					src = io.MultiReader(existingWrap, pr)
				}
				pErr := s.tree.PublishStream(bgCtx, partRel, src, filetree.WriteOptions{
					CreateParents: true,
				})
				existingWrap.close()
				_ = pr.CloseWithError(pErr)
				pubDone <- pErr
			}()

			pwJoined := false
			defer func() {
				if !pwJoined {
					_ = pw.CloseWithError(errors.New("lfsfs: tus PATCH stream aborted"))
					<-pubDone
				}
			}()

			idleR := lfs.NewIdleBoundedReader(ctx, "serve-tus-patch", bounds.IdleTimeout, r)
			defer func() { _ = idleR.Close() }()
			var scratch [32 * 1024]byte
			var appended int64
			var readFailure error
			var fatalDiscard error

			for {
				if cErr := ctx.Err(); cErr != nil {
					readFailure = cErr
					break
				}
				maxRead := min(int64(len(scratch)), remaining-appended+1)
				if maxRead <= 0 {
					maxRead = 1
				}
				n, rErr := idleR.Read(scratch[:maxRead])
				if n > 0 {
					if cur+appended+int64(n) > bounds.MaxPayloadBytes {
						fatalDiscard = &lfs.LimitExceededError{
							Op:          "serve-tus-patch",
							LimitName:   "MaxPayloadBytes",
							Limit:       bounds.MaxPayloadBytes,
							Observed:    cur + appended + int64(n),
							HasObserved: true,
							Reason:      "tus PATCH exceeded MaxPayloadBytes",
						}
						break
					}
					if appended+int64(n) > remaining {
						fatalDiscard = &lfs.PayloadCorruptError{
							Op:            "serve-tus-patch",
							Repo:          repo,
							Expected:      pair,
							ActualSize:    cur + appended + int64(n),
							HasActualSize: true,
							Reason:        "tus PATCH exceeded declared payload size",
						}
						break
					}
					if _, wErr := pw.Write(scratch[:n]); wErr != nil {
						fatalDiscard = translateStorageError("serve-tus-patch", pair, wErr)
						break
					}
					appended += int64(n)
				}
				if rErr != nil {
					if errors.Is(rErr, io.EOF) {
						break
					}
					readFailure = rErr
					break
				}
			}

			if fatalDiscard != nil {
				pwJoined = true
				_ = pw.CloseWithError(fatalDiscard)
				<-pubDone
				var corrupt *lfs.PayloadCorruptError
				if errors.As(fatalDiscard, &corrupt) {
					s.removeEntryUnlocked(ctx, partRel, metaRel)
					newOffset = 0
				} else {
					newOffset = cur
				}
				return fatalDiscard
			}

			pwJoined = true
			_ = pw.Close()
			if pErr := <-pubDone; pErr != nil {
				newOffset = cur
				return translateStorageError("serve-tus-patch", pair, pErr)
			}

			newOffset = cur + appended
			if newOffset > 0 {
				if mErr := s.writeMetaUnlocked(ctx, repo, pair, metaRel, now); mErr != nil {
					return mErr
				}
			}
			if readFailure != nil {
				return readFailure
			}
			if newOffset < pair.Size {
				return nil
			}
		}

		var completeSrc io.Reader = bytes.NewReader(nil)
		var partRC io.ReadCloser
		if pair.Size > 0 {
			opened, oErr := s.tree.Open(ctx, partRel)
			if oErr != nil {
				return translateStorageError("serve-tus-patch", pair, oErr)
			}
			partRC = opened
			completeSrc = opened
		}
		putRes, pubErr := payloads.UploadAvailablePayload(
			ctx,
			repo,
			uploader,
			completeSrc,
			pair,
			bounds,
			now,
		)
		if partRC != nil {
			_ = partRC.Close()
		}
		if pubErr != nil {
			if errors.Is(pubErr, lfs.ErrPayloadCorrupt) {
				s.removeEntryUnlocked(ctx, partRel, metaRel)
				newOffset = 0
			}
			return fmt.Errorf("tus publish failed: %w", pubErr)
		}
		s.removeEntryUnlocked(ctx, partRel, metaRel)
		published = &putRes
		return nil
	})
	return newOffset, published, conflict, err
}

// Abort deletes any staged partial tus upload for `(repo, pair)`.
func (s *TusStore) Abort(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) error {
	if ctx == nil {
		panic("lfsfs: nil context.Context in TusStore.Abort is misuse")
	}
	if err := s.checkReady("tus-abort"); err != nil {
		return err
	}
	if repo.IsZero() {
		return &lfs.InvalidOptionsError{Op: "tus-abort", Option: "Repo", Reason: "repository identity is required"}
	}
	if err := pair.ValidateForStorage("tus-abort"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.withUploadLock(ctx, "tus-abort", repo, pair, func(partRel, metaRel string) error {
		pErr := s.tree.Remove(ctx, partRel)
		if pErr != nil && !errors.Is(pErr, filetree.ErrNoEntry) && !errors.Is(pErr, os.ErrNotExist) {
			return translateStorageError("tus-abort", pair, pErr)
		}
		mErr := s.tree.Remove(ctx, metaRel)
		if mErr != nil && !errors.Is(mErr, filetree.ErrNoEntry) && !errors.Is(mErr, os.ErrNotExist) {
			return translateStorageError("tus-abort", pair, mErr)
		}
		return nil
	})
}

// PruneExpired removes idle partial tus uploads whose last update timestamp is
// strictly older than `cutoff`, skipping any upload currently locked by an
// in-flight `PATCH` or `HEAD` operation.
func (s *TusStore) PruneExpired(ctx context.Context, cutoff time.Time) (int, error) {
	if ctx == nil {
		panic("lfsfs: nil context.Context in TusStore.PruneExpired is misuse")
	}
	if err := s.checkReady("tus-prune"); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	lvl1, err := s.tree.ReadDir(ctx, "tus")
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, translateStorageError("tus-prune", lfs.PayloadPair{}, err)
	}

	pruned := 0
	for _, d1 := range lvl1 {
		if err := ctx.Err(); err != nil {
			return pruned, err
		}
		if d1.Kind != filetree.KindDirectory || len(d1.Name) != 2 {
			continue
		}
		lvl2, err2 := s.tree.ReadDir(ctx, "tus/"+d1.Name)
		if err2 != nil {
			if errors.Is(err2, filetree.ErrNoEntry) || errors.Is(err2, os.ErrNotExist) {
				continue
			}
			return pruned, translateStorageError("tus-prune", lfs.PayloadPair{}, err2)
		}
		for _, d2 := range lvl2 {
			if d2.Kind != filetree.KindDirectory || len(d2.Name) != 2 {
				continue
			}
			repoDirs, err3 := s.tree.ReadDir(ctx, "tus/"+d1.Name+"/"+d2.Name)
			if err3 != nil {
				if errors.Is(err3, filetree.ErrNoEntry) || errors.Is(err3, os.ErrNotExist) {
					continue
				}
				return pruned, translateStorageError("tus-prune", lfs.PayloadPair{}, err3)
			}
			for _, rd := range repoDirs {
				if rd.Kind != filetree.KindDirectory || len(rd.Name) != 64 {
					continue
				}
				dirRel := "tus/" + d1.Name + "/" + d2.Name + "/" + rd.Name
				entries, err4 := s.tree.ReadDir(ctx, dirRel)
				if err4 != nil {
					if errors.Is(err4, filetree.ErrNoEntry) || errors.Is(err4, os.ErrNotExist) {
						continue
					}
					return pruned, translateStorageError("tus-prune", lfs.PayloadPair{}, err4)
				}
				seenStems := make(map[string]struct{}, len(entries))
				var stems []string
				for _, ent := range entries {
					if ent.Kind != filetree.KindRegular {
						continue
					}
					var stem string
					switch {
					case strings.HasSuffix(ent.Name, ".json"):
						stem = strings.TrimSuffix(ent.Name, ".json")
					case strings.HasSuffix(ent.Name, ".part"):
						stem = strings.TrimSuffix(ent.Name, ".part")
					default:
						continue
					}
					if stem == "" {
						continue
					}
					if _, dup := seenStems[stem]; !dup {
						seenStems[stem] = struct{}{}
						stems = append(stems, stem)
					}
				}
				for _, stem := range stems {
					lockRel := dirRel + "/" + stem + ".lock"
					relLock, lErr := acquireConfinedTreeLock(ctx, s.tree, lockRel, 0)
					if lErr != nil {
						if errors.Is(lErr, lockfile.ErrLockHeld) {
							continue
						}
						return pruned, translateStorageError("tus-prune", lfs.PayloadPair{}, lErr)
					}
					metaRel := dirRel + "/" + stem + ".json"
					partRel := dirRel + "/" + stem + ".part"
					metaRaw, mErr := s.tree.ReadFile(ctx, metaRel)
					if mErr == nil {
						var meta persistedTusMeta
						if json.Unmarshal(metaRaw, &meta) == nil {
							if updated, tErr := time.Parse(time.RFC3339Nano, meta.UpdatedAt); tErr == nil && updated.Before(cutoff) {
								s.removeEntryUnlocked(ctx, partRel, metaRel)
								pruned++
							}
						}
					} else if errors.Is(mErr, filetree.ErrNoEntry) || errors.Is(mErr, os.ErrNotExist) {
						if pInfo, pErr := s.tree.Lstat(ctx, partRel); pErr == nil && pInfo.Kind == filetree.KindRegular && !pInfo.ModTime.IsZero() && pInfo.ModTime.Before(cutoff) {
							s.removeEntryUnlocked(ctx, partRel, metaRel)
							pruned++
						}
					}
					_ = relLock()
				}
			}
		}
	}
	return pruned, nil
}
