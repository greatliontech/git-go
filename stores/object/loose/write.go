package objloose

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
)

type stagedLooseObject struct {
	id        object.ID
	kind      object.Kind
	size      uint64
	finalPath string
	shardDir  string
	tmp       *lockfile.TempFile
	encoded   []byte
}

// Persist writes objs (and any unpersisted in-memory children) as loose object files in bottom-up dependency order.
func (s *Store) Persist(ctx context.Context, objs ...object.Object) error {
	rootSet := make(map[object.ID]bool, len(objs))
	for _, obj := range objs {
		if obj == nil {
			panic("objloose: nil Object in Persist is misuse")
		}
		if !obj.Format().Valid() {
			return &object.InvalidIDError{Format: obj.Format()}
		}
		if obj.Format() != s.format {
			return &object.FormatMismatchError{Expected: s.format, Actual: obj.Format(), ID: obj.ID()}
		}
		if err := object.ValidateKind(obj.Kind()); err != nil {
			return err
		}
		rootSet[obj.ID()] = true
	}
	if err := checkContext(ctx); err != nil || len(objs) == 0 {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	var (
		staged      []*stagedLooseObject
		byID        = make(map[object.ID]*stagedLooseObject)
		mismatchIDs []object.ID
		refreshIDs  []object.ID
	)
	defer func() {
		for _, st := range staged {
			if st.tmp != nil {
				_ = st.tmp.Cleanup()
			}
		}
	}()

	checkFormat := func(obj object.Object) error {
		if !obj.Format().Valid() {
			return &object.InvalidIDError{Format: obj.Format()}
		}
		if obj.Format() != s.format {
			return &object.FormatMismatchError{Expected: s.format, Actual: obj.Format(), ID: obj.ID()}
		}
		return nil
	}

	err := object.WalkObjectGraph(ctx, s, func(obj object.Object) error {
		if err := checkFormat(obj); err != nil {
			return err
		}
		id, kind := obj.ID(), obj.Kind()
		size, err := obj.Size(ctx)
		if err != nil {
			if !rootSet[id] && errors.Is(err, object.ErrNotFound) {
				return nil
			}
			return object.AttachSourceErrorID(id, err)
		}
		rc, err := obj.Open(ctx)
		if err != nil {
			if !rootSet[id] && errors.Is(err, object.ErrNotFound) {
				return nil
			}
			return object.AttachSourceErrorID(id, err)
		}
		checked := object.NewCheckedContentStream(ctx, id, size, rc)
		defer func() { _ = checked.Close() }()

		hasher, err := object.NewObjectHasher(s.format, kind, size)
		if err != nil {
			return object.AttachSourceErrorID(id, err)
		}
		if s.tree != nil {
			relPath, err := relObjectPath(id)
			if err != nil {
				return err
			}
			var buf bytes.Buffer
			if err := encodeLooseWriter(ctx, &buf, id, kind, size, io.TeeReader(checked, hasher)); err != nil {
				return err
			}
			if err := checked.Close(); err != nil {
				return object.AttachSourceErrorID(id, err)
			}
			computedID, err := hasher.SumID()
			if err != nil {
				return object.AttachSourceErrorID(id, err)
			}
			if computedID != id {
				mismatchIDs = append(mismatchIDs, id)
			}
			st := &stagedLooseObject{
				id:        id,
				kind:      kind,
				size:      size,
				finalPath: relPath,
				encoded:   buf.Bytes(),
			}
			staged = append(staged, st)
			byID[id] = st
			return nil
		}
		finalPath, shardDir, err := s.storeObjectPath(id)
		if err != nil {
			return err
		}
		tmp, err := createLooseTemp(ctx, shardDir, id, s.sharedPerm, now)
		if err != nil {
			return err
		}
		st := &stagedLooseObject{
			id:        id,
			kind:      kind,
			size:      size,
			finalPath: finalPath,
			shardDir:  shardDir,
			tmp:       tmp,
		}
		staged = append(staged, st)
		if err := encodeLooseToTemp(ctx, tmp, id, kind, size, io.TeeReader(checked, hasher)); err != nil {
			return err
		}
		if err := checked.Close(); err != nil {
			return object.AttachSourceErrorID(id, err)
		}
		computedID, err := hasher.SumID()
		if err != nil {
			return object.AttachSourceErrorID(id, err)
		}
		if computedID != id {
			mismatchIDs = append(mismatchIDs, id)
		}
		byID[id] = st
		return nil
	}, func(obj object.Object, alreadyHeld bool) error {
		if err := checkFormat(obj); err != nil {
			return err
		}
		id := obj.ID()
		if !alreadyHeld {
			prev, ok := byID[id]
			if !ok {
				return nil
			}
			return object.CompareObjectWithReader(ctx, s.format, obj, rootSet[id], prev.kind, prev.size, func() (io.ReadCloser, error) {
				if s.tree != nil {
					return loose.OpenStreamFrom(ctx, io.NopCloser(bytes.NewReader(prev.encoded)), prev.id, prev.finalPath, prev.kind, prev.size)
				}
				return OpenFileStream(ctx, prev.tmp.Path(), prev.id, prev.kind, prev.size, false)
			})
		}
		if !rootSet[id] && !object.HasInMemoryPayload(obj) && object.HasAuthoritativeReader(obj, func(cur object.Reader) bool {
			br, ok := cur.(*Store)
			return ok && br == s
		}) {
			refreshIDs = append(refreshIDs, id)
			return nil
		}
		if s.tree != nil {
			relPath, err := relObjectPath(id)
			if err != nil {
				return err
			}
			existingKind, existingSize, err := s.readTreeHeader(ctx, relPath, id)
			if err != nil {
				return err
			}
			if err := object.CompareObjectWithReader(ctx, s.format, obj, rootSet[id], existingKind, existingSize, func() (io.ReadCloser, error) {
				return s.openTreeStream(ctx, relPath, id, existingKind, existingSize, false)
			}); err != nil {
				return err
			}
			refreshIDs = append(refreshIDs, id)
			return nil
		}
		existingPath, err := s.lookupPath(ctx, id)
		if err != nil {
			return err
		}
		existingKind, existingSize, err := ReadHeader(existingPath, id)
		if err != nil {
			return err
		}
		if err := object.CompareObjectWithReader(ctx, s.format, obj, rootSet[id], existingKind, existingSize, func() (io.ReadCloser, error) {
			return OpenFileStream(ctx, existingPath, id, existingKind, existingSize, false)
		}); err != nil {
			return err
		}
		refreshIDs = append(refreshIDs, id)
		return nil
	}, objs...)
	if err != nil {
		return err
	}
	if len(mismatchIDs) > 0 {
		return &object.CorruptError{ID: mismatchIDs[0], Detail: "persisted object digest mismatch"}
	}
	for _, id := range refreshIDs {
		if err := s.Refresh(ctx, id); err != nil && !errors.Is(err, object.ErrNotFound) {
			return err
		}
	}
	for _, st := range staged {
		if s.tree != nil {
			if err := s.publishTreeLoose(ctx, st.finalPath, st.id, st.kind, st.size, st.encoded, now); err != nil {
				return err
			}
		} else {
			if _, err := publishLooseTemp(ctx, s.objectsDir, st.shardDir, st.finalPath, st.tmp, st.id, st.kind, st.size, now, s.sharedPerm, s.syncDir); err != nil {
				return err
			}
		}
		s.touchShardID(st.id)
	}
	return nil
}

// Age returns the filesystem modification time of the loose object file for id.
func (s *Store) Age(ctx context.Context, id object.ID) (time.Time, error) {
	if s.tree != nil {
		if err := object.AdmitLookup(ctx, s.format, id); err != nil {
			return time.Time{}, err
		}
		rel, err := relObjectPath(id)
		if err != nil {
			return time.Time{}, err
		}
		info, sErr := s.tree.Lstat(ctx, rel)
		if errors.Is(sErr, filetree.ErrNoEntry) || errors.Is(sErr, os.ErrNotExist) {
			return time.Time{}, &object.MissingObjectError{ID: id}
		}
		if sErr != nil {
			return time.Time{}, wrapLooseTreeErr(rel, object.ID{}, false, sErr)
		}
		return info.ModTime, nil
	}
	p, err := s.lookupPath(ctx, id)
	fi, sErr := statLoose(p, id)
	if err := cmp.Or(err, sErr); err != nil {
		return time.Time{}, err
	}
	return fi.ModTime(), nil
}

// Refresh updates the modification time of the loose object file for id to at least now.
func (s *Store) Refresh(ctx context.Context, id object.ID) error {
	mt, err := s.Age(ctx, id)
	if err != nil {
		return err
	}
	return s.UpdateAge(ctx, id, object.RefreshAge(mt, s.now(), s.clock.Step()))
}

// WriteObject writes a single loose object file with explicit modTime.
func (s *Store) WriteObject(ctx context.Context, id object.ID, kind object.Kind, payload []byte, modTime time.Time) error {
	return s.WriteObjectStream(ctx, id, kind, uint64(len(payload)), bytes.NewReader(payload), modTime)
}

// WriteLooseObject writes a single loose object file with explicit modTime,
// satisfying [repack.LooseHost].
func (s *Store) WriteLooseObject(ctx context.Context, id object.ID, kind object.Kind, payload []byte, modTime time.Time) error {
	return s.WriteObject(ctx, id, kind, payload, modTime)
}

// WriteObjectStream streams a single loose object file of declared size with explicit modTime.
func (s *Store) WriteObjectStream(ctx context.Context, id object.ID, kind object.Kind, size uint64, payload io.Reader, modTime time.Time) error {
	if ctx == nil {
		panic("objloose: nil context.Context is misuse")
	}
	if err := object.ValidateLookupID(s.format, id); err != nil {
		return err
	}
	if s.tree != nil {
		if err := checkContext(ctx); err != nil {
			return object.AttachSourceErrorID(id, err)
		}
		rel, err := relObjectPath(id)
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := encodeLooseWriter(ctx, &buf, id, kind, size, payload); err != nil {
			return err
		}
		if err := s.publishTreeLoose(ctx, rel, id, kind, size, buf.Bytes(), modTime); err != nil {
			return err
		}
		s.touchShardID(id)
		return nil
	}
	finalPath, shardDir, err := s.storeObjectPath(id)
	if err != nil {
		return err
	}
	if _, err := writeLooseStreamAt(ctx, s.objectsDir, shardDir, finalPath, id, kind, size, payload, s.sharedPerm, modTime, s.syncDir); err != nil {
		return err
	}
	s.touchShardID(id)
	return nil
}

// UpdateAge updates the modification time of the loose object file for id to modTime, breaking hardlinks first.
func (s *Store) UpdateAge(ctx context.Context, id object.ID, modTime time.Time) error {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return err
	}
	if s.tree != nil {
		rel, err := relObjectPath(id)
		if err != nil {
			return err
		}
		raw, err := s.tree.ReadFile(ctx, rel)
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
			return &object.MissingObjectError{ID: id}
		}
		if err != nil {
			return wrapLooseTreeErr(rel, object.ID{}, false, err)
		}
		pErr := s.tree.PublishFile(ctx, rel, raw, filetree.WriteOptions{
			ReadOnly:      true,
			CreateParents: true,
			ModTime:       modTime,
		})
		if pErr != nil {
			return wrapLooseTreeErr(rel, object.ID{}, false, pErr)
		}
		return nil
	}
	p, _, err := s.storeObjectPath(id)
	if err != nil {
		return err
	}
	found, err := updateFileModTimePrivateCtx(ctx, p, modTime, s.sharedPerm)
	if err == nil && !found {
		return &object.MissingObjectError{ID: id}
	}
	return err
}

func (s *Store) publishTreeLoose(ctx context.Context, relPath string, id object.ID, kind object.Kind, size uint64, encoded []byte, modTime time.Time) error {
	if err := checkContext(ctx); err != nil {
		return object.AttachSourceErrorID(id, err)
	}
	addErr := s.tree.AddFile(ctx, relPath, encoded, filetree.WriteOptions{
		ReadOnly:      true,
		CreateParents: true,
		ModTime:       modTime,
	})
	if addErr == nil {
		return nil
	}
	if !errors.Is(addErr, filetree.ErrEntryExists) && !errors.Is(addErr, os.ErrExist) {
		return wrapLooseTreeErr(relPath, id, true, addErr)
	}
	existingKind, existingSize, hErr := s.readTreeHeader(ctx, relPath, id)
	if hErr != nil {
		return hErr
	}
	if existingKind != kind || existingSize != size {
		return &object.IDCollisionError{ID: id, ExpectedKind: existingKind, ActualKind: kind}
	}
	candRC, err := loose.OpenStreamFrom(ctx, io.NopCloser(bytes.NewReader(encoded)), id, relPath, kind, size)
	if err != nil {
		return err
	}
	defer func() { _ = candRC.Close() }()
	expRC, oErr := s.openTreeStream(ctx, relPath, id, existingKind, existingSize, false)
	if oErr != nil {
		return oErr
	}
	defer func() { _ = expRC.Close() }()
	if err := object.ComparePayloads(ctx, id, existingKind, kind, existingSize, candRC, expRC); err != nil {
		return err
	}
	if !modTime.IsZero() {
		info, lErr := s.tree.Lstat(ctx, relPath)
		if lErr == nil && modTime.After(info.ModTime) {
			return s.UpdateAge(ctx, id, modTime)
		}
	}
	return nil
}

// UpdateLooseAge updates the modification time of the loose object file for id,
// satisfying [repack.LooseHost].
func (s *Store) UpdateLooseAge(ctx context.Context, id object.ID, modTime time.Time) error {
	return s.UpdateAge(ctx, id, modTime)
}

func syncDirs(subject string, renameCompleted bool, customSyncDir func(string) error, dirs ...string) error {
	syncFn := fsio.SyncDir
	if customSyncDir != nil {
		syncFn = customSyncDir
	}
	for _, dir := range dirs {
		if err := syncFn(dir); err != nil {
			return &object.OutcomeUnknownError{Subject: subject, RenameCompleted: renameCompleted, Cause: err}
		}
	}
	return nil
}

func createLooseTemp(ctx context.Context, shardDir string, id object.ID, perm fsio.SharedPerm, modTime time.Time) (*lockfile.TempFile, error) {
	tmp, err := lockfile.CreateTemp(ctx, shardDir, "obj", lockfile.TempOptions{
		Perm:          perm,
		BaseMode:      0o444,
		ReadOnlyFinal: true,
		CreateParents: true,
		ModTime:       modTime,
	})
	if err != nil {
		c := lockfile.Classify(err)
		if c.Kind == lockfile.KindCanceled {
			return nil, object.AttachSourceErrorID(id, c.Cause)
		}
		return nil, &object.StorageFailureError{ID: id, Location: c.Path, Cause: c.CombinedCause()}
	}
	return tmp, nil
}

func encodeLooseWriter(ctx context.Context, w io.Writer, id object.ID, kind object.Kind, size uint64, payload io.Reader) error {
	err := loose.EncodeStream(ctx, w, kind, size, payload, zlibstream.DefaultCompression)
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, object.ErrInvalidKind) || errors.Is(err, object.ErrCorrupt) ||
		errors.Is(err, object.ErrLengthMismatch) || errors.Is(err, object.ErrInvalidContentRead) ||
		errors.Is(err, object.ErrStorageFailure) || errors.Is(err, object.ErrStale) ||
		errors.Is(err, object.ErrNotFound):
		return object.AttachSourceErrorID(id, err)
	default:
		return &object.StorageFailureError{ID: id, Cause: err}
	}
}

func encodeLooseToTemp(ctx context.Context, tmp *lockfile.TempFile, id object.ID, kind object.Kind, size uint64, payload io.Reader) error {
	return encodeLooseWriter(ctx, tmp, id, kind, size, payload)
}

func publishLooseTemp(ctx context.Context, objectsDir, shardDir, finalPath string, tmp *lockfile.TempFile, id object.ID, kind object.Kind, size uint64, modTime time.Time, perm fsio.SharedPerm, customSyncDir func(string) error) (string, error) {
	if err := checkContext(ctx); err != nil {
		return "", object.AttachSourceErrorID(id, err)
	}
	openTmpPayload := func() (io.ReadCloser, error) {
		return OpenFileStream(ctx, tmp.Path(), id, kind, size, false)
	}
	if fi, statErr := os.Stat(finalPath); statErr == nil {
		tmpRC, oErr := openTmpPayload()
		if oErr != nil {
			return "", oErr
		}
		defer func() { _ = tmpRC.Close() }()
		return finalizeExistingLooseFile(ctx, objectsDir, shardDir, finalPath, fi, id, kind, size, tmpRC, modTime, perm, customSyncDir)
	}
	existed, err := tmp.PublishIfAbsentOrKeep(ctx, finalPath)
	if err != nil {
		c := lockfile.Classify(err)
		if c.Kind == lockfile.KindCanceled {
			return "", object.AttachSourceErrorID(id, c.Cause)
		}
		if c.Kind == lockfile.KindOutcomeUnknown {
			return "", &object.OutcomeUnknownError{Subject: finalPath, RenameCompleted: c.RenameCompleted, Cause: c.CombinedCause()}
		}
		return "", &object.StorageFailureError{ID: id, Location: finalPath, Cause: c.CombinedCause()}
	}
	if existed {
		fi, sErr := os.Stat(finalPath)
		if sErr != nil {
			return "", &object.StorageFailureError{ID: id, Location: finalPath, Cause: sErr}
		}
		tmpRC, oErr := openTmpPayload()
		if oErr != nil {
			return "", oErr
		}
		defer func() { _ = tmpRC.Close() }()
		return finalizeExistingLooseFile(ctx, objectsDir, shardDir, finalPath, fi, id, kind, size, tmpRC, modTime, perm, customSyncDir)
	}
	return finalPath, syncDirs(finalPath, true, customSyncDir, objectsDir)
}

func writeLooseStreamAt(ctx context.Context, objectsDir, shardDir, finalPath string, id object.ID, kind object.Kind, size uint64, payload io.Reader, perm fsio.SharedPerm, modTime time.Time, customSyncDir func(string) error) (string, error) {
	if err := checkContext(ctx); err != nil {
		return "", object.AttachSourceErrorID(id, err)
	}
	if fi, statErr := os.Stat(finalPath); statErr == nil {
		return finalizeExistingLooseFile(ctx, objectsDir, shardDir, finalPath, fi, id, kind, size, payload, modTime, perm, customSyncDir)
	}
	tmp, err := createLooseTemp(ctx, shardDir, id, perm, modTime)
	if err != nil {
		return "", err
	}
	defer func() { _ = tmp.Cleanup() }()
	if err := encodeLooseToTemp(ctx, tmp, id, kind, size, payload); err != nil {
		return "", err
	}
	return publishLooseTemp(ctx, objectsDir, shardDir, finalPath, tmp, id, kind, size, modTime, perm, customSyncDir)
}

func finalizeExistingLooseFile(ctx context.Context, objectsDir, shardDir, finalPath string, fi os.FileInfo, id object.ID, kind object.Kind, size uint64, payload io.Reader, modTime time.Time, perm fsio.SharedPerm, customSyncDir func(string) error) (string, error) {
	existingKind, existingSize, hErr := ReadHeader(finalPath, id)
	if hErr != nil {
		return "", hErr
	}
	if existingKind != kind || existingSize != size {
		return "", &object.IDCollisionError{ID: id, ExpectedKind: existingKind, ActualKind: kind}
	}
	if payload != nil {
		expRC, oErr := OpenFileStream(ctx, finalPath, id, existingKind, existingSize, false)
		if oErr != nil {
			return "", oErr
		}
		defer func() { _ = expRC.Close() }()
		if err := object.ComparePayloads(ctx, id, existingKind, kind, existingSize, payload, expRC); err != nil {
			return "", err
		}
	}
	var renamed bool
	if !modTime.IsZero() && modTime.After(fi.ModTime()) {
		hardLinked := fsio.PathHardLinkCount(finalPath, fi) > 1
		found, err := updateFileModTimePrivateCtx(ctx, finalPath, modTime, perm)
		if err != nil {
			return "", err
		}
		renamed = found && hardLinked
	}
	return finalPath, syncDirs(finalPath, renamed, customSyncDir, shardDir, objectsDir)
}

func updateFileModTimePrivateCtx(ctx context.Context, path string, mtime time.Time, sharedPerm fsio.SharedPerm) (bool, error) {
	err := lockfile.UpdateFileModTimePrivate(ctx, path, mtime, sharedPerm)
	if err == nil {
		return true, nil
	}
	c := lockfile.Classify(err)
	if c.Kind == lockfile.KindCanceled {
		return false, c.Cause
	}
	if c.Kind == lockfile.KindOutcomeUnknown {
		return false, &object.OutcomeUnknownError{Subject: path, RenameCompleted: c.RenameCompleted, Cause: c.CombinedCause()}
	}
	return mapFileStorageErr(path, c.CombinedCause())
}
