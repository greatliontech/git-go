// Package objloose implements a single-mechanism loose-object store brick over
// a Git "<objectsDir>/00/..ff/" fanout directory hierarchy.
package objloose

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/repack"
)

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("objloose: nil context.Context is misuse")
	}
	return ctx.Err()
}

func formatObjectPathWithPrefix(prefix string, sep byte, id object.ID) string {
	var rawBuf [32]byte
	raw := id.AppendRawBytes(rawBuf[:0])
	hexLen := len(raw) * 2
	total := len(prefix) + hexLen + 1
	var stack [192]byte
	buf := stack[:0]
	if total <= len(stack) {
		buf = stack[:total]
	} else {
		buf = make([]byte, total)
	}
	n := copy(buf, prefix)
	hex.Encode(buf[n:n+2], raw[:1])
	buf[n+2] = sep
	hex.Encode(buf[n+3:], raw[1:])
	return string(buf)
}

func joinPrefixForObjectsDir(objectsDir string) string {
	joined := filepath.Join(objectsDir, "aa")
	return joined[:len(joined)-2]
}

// ObjectPath returns the host filesystem path `<objectsDir>/<hex[:2]>/<hex[2:]>`
// for a non-absent, non-null id.
func ObjectPath(objectsDir string, id object.ID) (string, error) {
	if !id.IsSet() || id.IsNull() {
		return "", &object.InvalidLookupArgumentError{ID: id}
	}
	return formatObjectPathWithPrefix(joinPrefixForObjectsDir(objectsDir), filepath.Separator, id), nil
}

func relObjectPath(id object.ID) (string, error) {
	if !id.IsSet() || id.IsNull() {
		return "", &object.InvalidLookupArgumentError{ID: id}
	}
	var rawBuf [32]byte
	raw := id.AppendRawBytes(rawBuf[:0])
	var hexBuf [65]byte
	hex.Encode(hexBuf[:2], raw[:1])
	hexBuf[2] = '/'
	n := 3 + hex.Encode(hexBuf[3:], raw[1:])
	return string(hexBuf[:n]), nil
}

func wrapLooseTreeErr(location string, id object.ID, attachSource bool, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, object.ErrOutcomeUnknown) ||
		errors.Is(err, object.ErrStorageFailure) ||
		errors.Is(err, object.ErrLockHeld) ||
		errors.Is(err, object.ErrCorrupt) {
		return err
	}
	c := filetree.Classify(err)
	switch c.Kind {
	case filetree.KindNone:
		return nil
	case filetree.KindCanceled:
		if attachSource && id.IsSet() {
			return object.AttachSourceErrorID(id, c.Cause)
		}
		return c.Cause
	case filetree.KindOutcomeUnknown:
		return &object.OutcomeUnknownError{
			Subject:         location,
			RenameCompleted: c.RenameCompleted,
			Cause:           cmp.Or(c.CombinedCause(), errors.New(err.Error())),
		}
	case filetree.KindOutsideRoot:
		return &object.StorageFailureError{
			ID:       id,
			Location: location,
			Cause:    err,
		}
	default:
		if c.CleanupErr != nil && c.PriorErr != nil {
			return &object.StorageFailureError{
				ID:         id,
				Location:   location,
				Cause:      c.CleanupErr,
				PriorCause: c.PriorErr,
			}
		}
		return &object.StorageFailureError{
			ID:       id,
			Location: location,
			Cause:    cmp.Or(c.CombinedCause(), errors.New(err.Error())),
		}
	}
}

func removeLooseHostFile(path string) (removed bool, err error) {
	_, id, stErr := fsio.LstatWithIdentity(path)
	if stErr != nil {
		if errors.Is(stErr, os.ErrNotExist) {
			return false, nil
		}
		return false, stErr
	}
	if rmErr := fsio.UnlinkOwnedOpenFile(path, nil, id); rmErr != nil {
		return false, rmErr
	}
	return true, nil
}

// Options configures a loose-object Store.
type Options struct {
	Clock           object.Clock
	MinPrefixHexLen int
	SharedPerm      fsio.SharedPerm
	CreateDir       bool
	OnTouchShard    func(shard string)
}

// DefaultOptions returns standard [Options] for [Open] and [OpenTree].
func DefaultOptions() Options {
	return Options{}
}

// Store is a single-mechanism loose-object store backed by "<objectsDir>/00/..ff/"
// or a confined [filetree.Tree].
type Store struct {
	mu              sync.RWMutex
	tree            filetree.Tree
	objectsDir      string
	joinPrefix      string
	format          object.Format
	clock           object.Clock
	minPrefixHexLen int
	sharedPerm      fsio.SharedPerm
	onTouchShard    func(shard string)
	syncDir         func(string) error
}

var (
	_ object.Store     = (*Store)(nil)
	_ object.Deleter   = (*Store)(nil)
	_ repack.LooseHost = (*Store)(nil)
)

// Open opens a loose-object Store directory over objectsDir for format,
// creating objectsDir when opts.CreateDir is true.
func Open(ctx context.Context, objectsDir string, format object.Format, opts Options) (*Store, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	switch {
	case !format.Valid():
		return nil, &object.InvalidIDError{Format: format}
	case opts.MinPrefixHexLen < 0 || opts.MinPrefixHexLen > format.HexSize():
		return nil, &object.InvalidPrefixError{Format: format, Prefix: "min=" + strconv.Itoa(opts.MinPrefixHexLen)}
	case strings.TrimSpace(objectsDir) == "":
		return nil, &object.StorageFailureError{Cause: errors.New("empty objectsDir")}
	}
	if opts.CreateDir {
		if err := fsio.EnsureDir(objectsDir, opts.SharedPerm); err != nil {
			return nil, &object.StorageFailureError{Location: objectsDir, Cause: err}
		}
	}
	fi, err := os.Stat(objectsDir)
	if err != nil {
		return nil, &object.StorageFailureError{Location: objectsDir, Cause: err}
	}
	if !fi.IsDir() {
		return nil, &object.StorageFailureError{Location: objectsDir, Cause: errors.New("objectsDir is not a directory")}
	}
	return &Store{
		objectsDir:      objectsDir,
		joinPrefix:      joinPrefixForObjectsDir(objectsDir),
		format:          format,
		clock:           cmp.Or(opts.Clock, object.SystemClock()),
		minPrefixHexLen: max(0, opts.MinPrefixHexLen),
		sharedPerm:      opts.SharedPerm,
		onTouchShard:    opts.OnTouchShard,
	}, nil
}

// OpenTree opens a loose-object Store over a confined [filetree.Tree] without
// taking Close ownership of tree.
func OpenTree(ctx context.Context, tree filetree.Tree, format object.Format, opts Options) (*Store, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	switch {
	case !format.Valid():
		return nil, &object.InvalidIDError{Format: format}
	case opts.MinPrefixHexLen < 0 || opts.MinPrefixHexLen > format.HexSize():
		return nil, &object.InvalidPrefixError{Format: format, Prefix: "min=" + strconv.Itoa(opts.MinPrefixHexLen)}
	case tree == nil:
		return nil, &object.StorageFailureError{Cause: errors.New("nil filetree.Tree in OpenTree")}
	}
	if _, err := tree.ReadDir(ctx, ""); err != nil {
		return nil, &object.StorageFailureError{Cause: err}
	}
	return &Store{
		tree:            tree,
		format:          format,
		clock:           cmp.Or(opts.Clock, object.SystemClock()),
		minPrefixHexLen: max(0, opts.MinPrefixHexLen),
		sharedPerm:      opts.SharedPerm,
		onTouchShard:    opts.OnTouchShard,
	}, nil
}

func (s *Store) touchShardID(id object.ID) {
	if s.onTouchShard == nil {
		return
	}
	var rawBuf [32]byte
	raw := id.AppendRawBytes(rawBuf[:0])
	var shardBuf [2]byte
	hex.Encode(shardBuf[:], raw[:1])
	s.onTouchShard(string(shardBuf[:]))
}

func (s *Store) storeObjectPath(id object.ID) (finalPath, shardDir string, err error) {
	if !id.IsSet() || id.IsNull() {
		return "", "", &object.InvalidLookupArgumentError{ID: id}
	}
	prefix := s.joinPrefix
	if prefix == "" && s.objectsDir != "" {
		prefix = joinPrefixForObjectsDir(s.objectsDir)
	}
	finalPath = formatObjectPathWithPrefix(prefix, filepath.Separator, id)
	shardDir = finalPath[:len(prefix)+2]
	return finalPath, shardDir, nil
}

// ObjectsDir returns the root loose object directory path.
func (s *Store) ObjectsDir() string { return s.objectsDir }

// Format returns the object hash format of s.
func (s *Store) Format() object.Format { return s.format }
func (s *Store) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}

func (s *Store) lookupPath(ctx context.Context, id object.ID) (string, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return "", err
	}
	p, _, err := s.storeObjectPath(id)
	return p, err
}

func statLoose(p string, id object.ID) (os.FileInfo, error) {
	fi, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, &object.MissingObjectError{ID: id}
	}
	if err != nil {
		return nil, &object.StorageFailureError{Location: p, Cause: err}
	}
	return fi, nil
}

func mapFileStorageErr(path string, err error) (bool, error) {
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return err == nil, nil
	}
	return false, &object.StorageFailureError{Location: path, Cause: err}
}
