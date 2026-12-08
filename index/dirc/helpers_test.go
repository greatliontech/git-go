package dirc_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
)

var testEntryValidator = index.EntryValidatorFunc(func(path string, mode object.Mode, stage index.Stage) error {
	for seg := range strings.SplitSeq(path, "/") {
		if strings.EqualFold(seg, ".git") {
			return &index.InvalidEntryError{Path: path, Stage: stage, Reason: "reserved .git component"}
		}
	}
	if mode == object.ModeSymlink {
		base := path
		if slash := strings.LastIndexByte(path, '/'); slash >= 0 {
			base = path[slash+1:]
		}
		if strings.EqualFold(base, ".gitmodules") || strings.EqualFold(base, ".gitattributes") || strings.EqualFold(base, ".gitignore") {
			return &index.InvalidEntryError{Path: path, Stage: stage, Reason: "symbolic link to metadata file"}
		}
	}
	return nil
})

func mustID(t testing.TB, format object.Format, hexStr string) object.ID {
	t.Helper()
	id, err := object.ParseID(format, hexStr)
	if err != nil {
		t.Fatalf("ParseID(%v, %q): %v", format, hexStr, err)
	}
	return id
}

func isZeroID(id object.ID) bool {
	return !id.IsSet() || id.IsAbsent()
}

type memObjectStore struct {
	format object.Format
	mu     sync.RWMutex
	objs   map[object.ID]object.Object
}

func newMemObjectStore(format object.Format) *memObjectStore {
	return &memObjectStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *memObjectStore) Format() object.Format {
	return s.format
}

func (s *memObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.objs[id]
	return ok, nil
}

func (s *memObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	obj, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func (s *memObjectStore) Persist(ctx context.Context, roots ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, s.format, s, nil, roots...)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range batch {
		s.objs[entry.Object.ID()] = object.BindReader(entry.Object, s)
	}
	return nil
}
