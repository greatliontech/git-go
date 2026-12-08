package objloose

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
)

// ReadHeader reads and validates only the RFC 1950 zlib header and the
// `<type> <canonical-size>\x00` prefix of the loose file at path.
func ReadHeader(path string, id object.ID) (object.Kind, uint64, error) {
	f, err := fsio.OpenSharedRead(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return object.KindInvalid, 0, &object.MissingObjectError{ID: id}
		}
		return object.KindInvalid, 0, &object.StorageFailureError{ID: id, Location: path, Cause: err}
	}
	defer func() { _ = f.Close() }()
	return loose.ReadHeaderFrom(f, id, path)
}

// OpenFileStream opens a streaming content reader for the loose file at path.
func OpenFileStream(ctx context.Context, path string, id object.ID, expectedKind object.Kind, expectedSize uint64, staleOnMissing bool) (io.ReadCloser, error) {
	if err := object.ValidateKind(expectedKind); err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	if err := checkContext(ctx); err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	f, err := fsio.OpenSharedRead(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if staleOnMissing {
				return nil, &object.StaleError{ID: id, Detail: "loose file removed before open"}
			}
			return nil, &object.MissingObjectError{ID: id}
		}
		return nil, &object.StorageFailureError{ID: id, Location: path, Cause: err}
	}
	return loose.OpenStreamFrom(ctx, f, id, path, expectedKind, expectedSize)
}

func (s *Store) readTreeHeader(ctx context.Context, relPath string, id object.ID) (object.Kind, uint64, error) {
	rc, err := s.tree.Open(ctx, relPath)
	if err != nil {
		if c := filetree.Classify(err); c.Kind == filetree.KindNoEntry || errors.Is(err, os.ErrNotExist) {
			return object.KindInvalid, 0, &object.MissingObjectError{ID: id}
		}
		return object.KindInvalid, 0, wrapLooseTreeErr(relPath, id, true, err)
	}
	defer func() { _ = rc.Close() }()
	return loose.ReadHeaderFrom(rc, id, relPath)
}

func (s *Store) openTreeStream(ctx context.Context, relPath string, id object.ID, expectedKind object.Kind, expectedSize uint64, staleOnMissing bool) (io.ReadCloser, error) {
	if err := object.ValidateKind(expectedKind); err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	if err := checkContext(ctx); err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	rc, err := s.tree.Open(ctx, relPath)
	if err != nil {
		if c := filetree.Classify(err); c.Kind == filetree.KindNoEntry || errors.Is(err, os.ErrNotExist) {
			if staleOnMissing {
				return nil, &object.StaleError{ID: id, Detail: "loose file removed before open"}
			}
			return nil, &object.MissingObjectError{ID: id}
		}
		return nil, wrapLooseTreeErr(relPath, id, true, err)
	}
	return loose.OpenStreamFrom(ctx, rc, id, relPath, expectedKind, expectedSize)
}

// Has reports whether id is present as a valid loose object file on disk.
func (s *Store) Has(ctx context.Context, id object.ID) (bool, error) {
	_, _, err := s.ReadHeader(ctx, id)
	if errors.Is(err, object.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Object reads and returns the loose object for id.
func (s *Store) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if s.tree != nil {
		if err := object.AdmitLookup(ctx, s.format, id); err != nil {
			return nil, err
		}
		rel, err := relObjectPath(id)
		if err != nil {
			return nil, err
		}
		kind, size, err := s.readTreeHeader(ctx, rel, id)
		if err != nil {
			return nil, err
		}
		return object.NewLazyObject(id, kind, &looseFileContent{store: s, path: rel, id: id, kind: kind, size: size}, s)
	}
	p, err := s.lookupPath(ctx, id)
	if err != nil {
		return nil, err
	}
	kind, size, err := ReadHeader(p, id)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(id, kind, &looseFileContent{path: p, id: id, kind: kind, size: size}, s)
}

type looseFileContent struct {
	store *Store
	path  string
	id    object.ID
	kind  object.Kind
	size  uint64
}

func (c *looseFileContent) Size(ctx context.Context) (uint64, error) {
	if err := checkContext(ctx); err != nil {
		return 0, object.AttachSourceErrorID(c.id, err)
	}
	var (
		kind object.Kind
		size uint64
		err  error
	)
	if c.store != nil && c.store.tree != nil {
		kind, size, err = c.store.readTreeHeader(ctx, c.path, c.id)
	} else {
		kind, size, err = ReadHeader(c.path, c.id)
	}
	switch {
	case errors.Is(err, object.ErrNotFound):
		return 0, &object.StaleError{ID: c.id, Detail: "loose file removed"}
	case err != nil:
		return 0, err
	case kind != c.kind || size != c.size:
		return 0, &object.CorruptError{ID: c.id, Location: c.path, Detail: "loose object header changed after initial lookup"}
	default:
		return size, nil
	}
}

func (c *looseFileContent) Open(ctx context.Context) (io.ReadCloser, error) {
	if c.store != nil && c.store.tree != nil {
		return c.store.openTreeStream(ctx, c.path, c.id, c.kind, c.size, true)
	}
	return OpenFileStream(ctx, c.path, c.id, c.kind, c.size, true)
}

func (c *looseFileContent) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	rc, err := c.Open(ctx)
	if err != nil {
		return nil, 0, err
	}
	return rc, c.size, nil
}

// OpenObjectSized opens id's loose payload stream and returns its decoded
// [object.Kind] and declared byte size in a single file open.
func (s *Store) OpenObjectSized(ctx context.Context, id object.ID) (object.Kind, uint64, io.ReadCloser, error) {
	if s.tree != nil {
		if err := object.AdmitLookup(ctx, s.format, id); err != nil {
			return object.KindInvalid, 0, nil, err
		}
		rel, err := relObjectPath(id)
		if err != nil {
			return object.KindInvalid, 0, nil, err
		}
		rc, err := s.tree.Open(ctx, rel)
		if err != nil {
			if c := filetree.Classify(err); c.Kind == filetree.KindNoEntry || errors.Is(err, os.ErrNotExist) {
				return object.KindInvalid, 0, nil, &object.MissingObjectError{ID: id}
			}
			return object.KindInvalid, 0, nil, wrapLooseTreeErr(rel, id, true, err)
		}
		return loose.OpenAnyStreamFrom(ctx, rc, id, rel)
	}
	p, err := s.lookupPath(ctx, id)
	if err != nil {
		return object.KindInvalid, 0, nil, err
	}
	f, err := fsio.OpenSharedRead(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return object.KindInvalid, 0, nil, &object.MissingObjectError{ID: id}
		}
		return object.KindInvalid, 0, nil, &object.StorageFailureError{ID: id, Location: p, Cause: err}
	}
	return loose.OpenAnyStreamFrom(ctx, f, id, p)
}

// ReadHeader reads only the loose object kind and declared size for id without inflating the payload.
func (s *Store) ReadHeader(ctx context.Context, id object.ID) (object.Kind, uint64, error) {
	if s.tree != nil {
		if err := object.AdmitLookup(ctx, s.format, id); err != nil {
			return object.KindInvalid, 0, err
		}
		rel, err := relObjectPath(id)
		if err != nil {
			return object.KindInvalid, 0, err
		}
		return s.readTreeHeader(ctx, rel, id)
	}
	p, err := s.lookupPath(ctx, id)
	if err != nil {
		return object.KindInvalid, 0, err
	}
	return ReadHeader(p, id)
}

// StoredSize returns the exact on-disk file byte size of the loose object for id.
func (s *Store) StoredSize(ctx context.Context, id object.ID) (uint64, error) {
	if s.tree != nil {
		if err := object.AdmitLookup(ctx, s.format, id); err != nil {
			return 0, err
		}
		rel, err := relObjectPath(id)
		if err != nil {
			return 0, err
		}
		if _, _, err := s.readTreeHeader(ctx, rel, id); err != nil {
			return 0, err
		}
		info, stErr := s.tree.Lstat(ctx, rel)
		if stErr != nil {
			if errors.Is(stErr, filetree.ErrNoEntry) || errors.Is(stErr, os.ErrNotExist) {
				return 0, &object.MissingObjectError{ID: id}
			}
			return 0, wrapLooseTreeErr(rel, id, false, stErr)
		}
		return info.Size, nil
	}
	p, err := s.lookupPath(ctx, id)
	if err != nil {
		return 0, err
	}
	if _, _, err := ReadHeader(p, id); err != nil {
		return 0, err
	}
	fi, stErr := os.Stat(p)
	if stErr != nil {
		if errors.Is(stErr, os.ErrNotExist) {
			return 0, &object.MissingObjectError{ID: id}
		}
		return 0, &object.StorageFailureError{ID: id, Location: p, Cause: stErr}
	}
	return uint64(fi.Size()), nil
}

// ResolvePrefix resolves an abbreviated hex prefix to a unique loose object ID.
func (s *Store) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, s.minPrefixHexLen, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	var matches []object.ID
	if len(norm) >= 2 {
		shard, restPrefix := norm[:2], norm[2:]
		if s.tree != nil {
			entries, err := s.tree.ReadDir(ctx, shard)
			if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
				return object.ID{}, &object.MissingObjectError{}
			}
			if err != nil {
				return object.ID{}, wrapLooseTreeErr(shard, object.ID{}, false, err)
			}
			for _, ent := range entries {
				if err := checkContext(ctx); err != nil {
					return object.ID{}, err
				}
				if id, ok := loose.ParseObjectPath(s.format, shard, ent.Name); ent.Kind != filetree.KindDirectory && strings.HasPrefix(ent.Name, restPrefix) && ok {
					matches = append(matches, id)
				}
			}
		} else {
			shardDir := filepath.Join(s.objectsDir, shard)
			entries, err := os.ReadDir(shardDir)
			if errors.Is(err, os.ErrNotExist) {
				return object.ID{}, &object.MissingObjectError{}
			}
			if err != nil {
				return object.ID{}, &object.StorageFailureError{Location: shardDir, Cause: err}
			}
			for _, ent := range entries {
				if err := checkContext(ctx); err != nil {
					return object.ID{}, err
				}
				if id, ok := loose.ParseObjectPath(s.format, shard, ent.Name()); !ent.IsDir() && strings.HasPrefix(ent.Name(), restPrefix) && ok {
					matches = append(matches, id)
				}
			}
		}
	} else {
		err := s.walkShards(ctx, false, func(id object.ID, _ string, _ func() (time.Time, bool, error)) error {
			if object.MatchesPrefix(id, norm) {
				matches = append(matches, id)
			}
			return nil
		})
		if err != nil {
			return object.ID{}, err
		}
	}
	object.SortIDs(matches)
	matches = slices.Compact(matches)
	switch len(matches) {
	case 0:
		return object.ID{}, &object.MissingObjectError{}
	case 1:
		return matches[0], nil
	default:
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
}

// Each visits every loose object ID in canonical sorted order.
func (s *Store) Each(ctx context.Context, fn func(object.ID) error) error {
	if fn == nil {
		panic("objloose: nil Each callback is misuse")
	}
	var ids []object.ID
	if err := s.walkShards(ctx, false, func(id object.ID, _ string, _ func() (time.Time, bool, error)) error {
		ids = append(ids, id)
		return nil
	}); err != nil {
		return err
	}
	object.SortIDs(ids)
	for _, id := range slices.Compact(ids) {
		if err := checkContext(ctx); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) walkShards(ctx context.Context, needMeta bool, fn func(id object.ID, fullPath string, modTime func() (time.Time, bool, error)) error) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if s.tree != nil {
		entries, err := s.tree.ReadDir(ctx, "")
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return wrapLooseTreeErr("", object.ID{}, false, err)
		}
		var shards []string
		for _, shardEnt := range entries {
			if shardEnt.Kind == filetree.KindDirectory && loose.IsHexShardDir(shardEnt.Name) {
				shards = append(shards, shardEnt.Name)
			}
		}
		slices.Sort(shards)
		for _, shard := range shards {
			if err := checkContext(ctx); err != nil {
				return err
			}
			subEntries, err := s.tree.ReadDir(ctx, shard)
			if err != nil {
				if c := filetree.Classify(err); c.Kind == filetree.KindNoEntry || errors.Is(err, os.ErrNotExist) {
					continue
				}
				return wrapLooseTreeErr(shard, object.ID{}, false, err)
			}
			for _, ent := range subEntries {
				if err := checkContext(ctx); err != nil {
					return err
				}
				if id, ok := loose.ParseObjectPath(s.format, shard, ent.Name); ent.Kind != filetree.KindDirectory && ok {
					var rel string
					var modTimeFn func() (time.Time, bool, error)
					if needMeta {
						mt := ent.ModTime
						rel = shard + "/" + ent.Name
						modTimeFn = func() (time.Time, bool, error) { return mt, true, nil }
					}
					if err := fn(id, rel, modTimeFn); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	entries, err := os.ReadDir(s.objectsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &object.StorageFailureError{Location: s.objectsDir, Cause: err}
	}
	var shards []string
	for _, shardEnt := range entries {
		if shardEnt.IsDir() && loose.IsHexShardDir(shardEnt.Name()) {
			shards = append(shards, shardEnt.Name())
		}
	}
	slices.Sort(shards)
	for _, shard := range shards {
		if err := checkContext(ctx); err != nil {
			return err
		}
		shardDir := filepath.Join(s.objectsDir, shard)
		subEntries, err := os.ReadDir(shardDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return &object.StorageFailureError{Location: shardDir, Cause: err}
		}
		for _, ent := range subEntries {
			if err := checkContext(ctx); err != nil {
				return err
			}
			if id, ok := loose.ParseObjectPath(s.format, shard, ent.Name()); !ent.IsDir() && ok {
				var full string
				var modTimeFn func() (time.Time, bool, error)
				if needMeta {
					entCopy := ent
					full = filepath.Join(shardDir, ent.Name())
					modTimeFn = func() (time.Time, bool, error) {
						fi, iErr := entCopy.Info()
						if errors.Is(iErr, os.ErrNotExist) {
							return time.Time{}, false, nil
						}
						if iErr != nil {
							return time.Time{}, false, iErr
						}
						return fi.ModTime(), true, nil
					}
				}
				if err := fn(id, full, modTimeFn); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ScanInventory scans all 256 loose shard directories ("00".."ff") and returns sorted IDs and mtimes.
func (s *Store) ScanInventory(ctx context.Context) ([]object.ID, map[object.ID]time.Time, error) {
	var ids []object.ID
	mtimes := make(map[object.ID]time.Time)
	err := s.walkShards(ctx, true, func(id object.ID, fullPath string, modTime func() (time.Time, bool, error)) error {
		if mt, ok, err := modTime(); err != nil {
			return &object.StorageFailureError{Location: fullPath, Cause: err}
		} else if ok {
			ids, mtimes[id] = append(ids, id), mt
		}
		return nil
	})
	object.SortIDs(ids)
	return ids, mtimes, err
}

// ScanLoose enumerates loose objects and their modification times, satisfying
// [repack.LooseHost].
func (s *Store) ScanLoose(ctx context.Context) (map[object.ID]time.Time, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s.tree == nil {
		if _, err := os.Stat(s.objectsDir); err != nil {
			return nil, &object.StorageFailureError{Location: s.objectsDir, Cause: err}
		}
	} else if _, err := s.tree.ReadDir(ctx, ""); err != nil {
		return nil, wrapLooseTreeErr("", object.ID{}, false, err)
	}
	_, mtimes, err := s.ScanInventory(ctx)
	return mtimes, err
}

// CountShard counts valid loose object filenames in the given 2-character hex shard directory without opening their contents.
func (s *Store) CountShard(ctx context.Context, shard string) (int, error) {
	if ctx == nil {
		panic("objloose: nil context.Context is misuse")
	}
	norm := strings.ToLower(shard)
	if !loose.IsHexShardDir(norm) {
		return 0, &object.InvalidPrefixError{Format: s.format, Prefix: shard}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	shard = norm
	if s.tree != nil {
		if _, err := s.tree.ReadDir(ctx, ""); err != nil {
			return 0, wrapLooseTreeErr("", object.ID{}, false, err)
		}
		entries, err := s.tree.ReadDir(ctx, shard)
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
				return 0, nil
			}
			return 0, wrapLooseTreeErr(shard, object.ID{}, false, err)
		}
		count := 0
		for _, ent := range entries {
			if err := checkContext(ctx); err != nil {
				return 0, err
			}
			if _, ok := loose.ParseObjectPath(s.format, shard, ent.Name); ent.Kind != filetree.KindDirectory && ok {
				count++
			}
		}
		return count, nil
	}
	if _, err := os.Stat(s.objectsDir); err != nil {
		return 0, &object.StorageFailureError{Location: s.objectsDir, Cause: err}
	}
	shardDir := filepath.Join(s.objectsDir, shard)
	entries, err := fsio.ReadDir(shardDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, &object.StorageFailureError{Location: shardDir, Cause: err}
	}
	count := 0
	for _, ent := range entries {
		if err := checkContext(ctx); err != nil {
			return 0, err
		}
		if _, ok := loose.ParseObjectPath(s.format, shard, ent.Name()); !ent.IsDir() && ok {
			count++
		}
	}
	return count, nil
}

// CountLooseUpTo counts valid loose object filenames across all local 2-hex
// shard directories ("00".."ff") via directory listing without reading object
// payloads or statting entries. When limit > 0 and count reaches limit,
// traversal stops immediately and returns stoppedEarly=true (a lower bound).
func (s *Store) CountLooseUpTo(ctx context.Context, limit int) (count int, stoppedEarly bool, err error) {
	if err := checkContext(ctx); err != nil {
		return 0, false, err
	}
	if s == nil {
		return 0, false, &object.CapabilityUnavailableError{
			Capability: "objloose.Store",
			Subject:    "objloose.Store.CountLooseUpTo",
		}
	}
	if s.tree == nil {
		if _, err := os.Stat(s.objectsDir); err != nil {
			return 0, false, &object.StorageFailureError{Location: s.objectsDir, Cause: err}
		}
	} else if _, err := s.tree.ReadDir(ctx, ""); err != nil {
		return 0, false, wrapLooseTreeErr("", object.ID{}, false, err)
	}
	var errStopEarly = errors.New("stop early")
	wErr := s.walkShards(ctx, false, func(_ object.ID, _ string, _ func() (time.Time, bool, error)) error {
		count++
		if limit > 0 && count >= limit {
			stoppedEarly = true
			return errStopEarly
		}
		return nil
	})
	if errors.Is(wErr, errStopEarly) {
		return count, true, nil
	}
	return count, false, wErr
}
