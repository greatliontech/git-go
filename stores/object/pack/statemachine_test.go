package objpack_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/stores/object/pack"
	"pgregory.net/rapid"
)

type packStateMachine struct {
	t     *testing.T
	ctx   context.Context
	store *objpack.Store
	model map[object.ID][]byte
	pool  []object.Object
}

func (m *packStateMachine) Check(t *rapid.T) {
	var gotIDs []object.ID
	if err := m.store.Each(m.ctx, func(id object.ID) error {
		gotIDs = append(gotIDs, id)
		return nil
	}); err != nil {
		t.Fatalf("Each: %v", err)
	}
	wantIDs := slices.Collect(maps.Keys(m.model))
	object.SortIDs(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("Each = %v, want %v", gotIDs, wantIDs)
	}
	for _, id := range wantIDs {
		ok, err := m.store.Has(m.ctx, id)
		if err != nil || !ok {
			t.Fatalf("Has(%s) = (%v, %v)", id, ok, err)
		}
		obj, err := m.store.Object(m.ctx, id)
		if err != nil {
			t.Fatalf("Object(%s): %v", id, err)
		}
		data, err := object.ReadAll(m.ctx, obj)
		if err != nil || !bytes.Equal(data, m.model[id]) {
			t.Fatalf("ReadAll(%s) = (%q, %v), want %q", id, data, err, m.model[id])
		}
		resolved, err := m.store.ResolvePrefix(m.ctx, id.String())
		if err != nil || resolved != id {
			t.Fatalf("ResolvePrefix(%s) = (%s, %v)", id, resolved, err)
		}
	}
}

func (m *packStateMachine) PersistBlob(t *rapid.T) {
	obj := m.pool[rapid.IntRange(0, len(m.pool)-1).Draw(t, "idx")]
	data, err := object.ReadAll(m.ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.store.Persist(m.ctx, obj); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	m.model[obj.ID()] = data
}

func (m *packStateMachine) IngestPackBlob(t *rapid.T) {
	obj := m.pool[rapid.IntRange(0, len(m.pool)-1).Draw(t, "idx")]
	data, err := object.ReadAll(m.ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	srcStore, err := objpack.Open(context.Background(), m.t.TempDir(), object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcStore.Close() }()
	if err := srcStore.Persist(m.ctx, obj); err != nil {
		t.Fatal(err)
	}
	wr, err := pack.Write(m.ctx, srcStore, []object.ID{obj.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.IngestPack(m.ctx, bytes.NewReader(wr.PackBytes), objpack.PackPublishOptions{}); err != nil {
		t.Fatalf("IngestPack: %v", err)
	}
	m.model[obj.ID()] = data
}

func TestRapidPackStoreDifferentialStateMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var pool []object.Object
	for i := range 6 {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(fmt.Sprintf("pack-sm-blob-%d-%s", i, strings.Repeat("x", 16*(i+1))))))
		if err != nil {
			t.Fatal(err)
		}
		pool = append(pool, b)
	}
	baseDir := t.TempDir()
	seq := 0
	rapid.Check(t, func(rt *rapid.T) {
		seq++
		dir := filepath.Join(baseDir, fmt.Sprintf("run-%d", seq))
		ps, err := objpack.Open(context.Background(), dir, object.SHA1, objpack.Options{})
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { _ = ps.Close() }()
		sm := &packStateMachine{
			t:     t,
			ctx:   ctx,
			store: ps,
			model: make(map[object.ID][]byte),
			pool:  pool,
		}
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}
