package objloose

import (
	"bytes"
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"pgregory.net/rapid"
)

type looseStateMachine struct {
	ctx   context.Context
	store *Store
	model map[object.ID][]byte
	pool  []object.Object
}

func (m *looseStateMachine) Check(t *rapid.T) {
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
			t.Fatalf("Has(%s) = (%v, %v), want (true, nil)", id, ok, err)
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

func (m *looseStateMachine) PersistBlob(t *rapid.T) {
	idx := rapid.IntRange(0, len(m.pool)-1).Draw(t, "idx")
	obj := m.pool[idx]
	data, err := object.ReadAll(m.ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.store.Persist(m.ctx, obj); err != nil {
		t.Fatalf("Persist(%s): %v", obj.ID(), err)
	}
	m.model[obj.ID()] = data
}

func (m *looseStateMachine) DeleteBlob(t *rapid.T) {
	idx := rapid.IntRange(0, len(m.pool)-1).Draw(t, "idx")
	id := m.pool[idx].ID()
	if err := m.store.Delete(m.ctx, id); err != nil {
		t.Fatalf("Delete(%s): %v", id, err)
	}
	delete(m.model, id)
}

func (m *looseStateMachine) CollectReachable(t *rapid.T) {
	var roots []object.ID
	for id := range m.model {
		if rapid.Bool().Draw(t, "keep_"+id.String()[:6]) {
			roots = append(roots, id)
		}
	}
	res, err := gc.Collect(m.ctx, m.store, gc.CollectOptions{
		RootSources: []gc.RootSource{gc.StaticRoots(roots...)},
	})
	if err != nil {
		t.Fatalf("gc.Collect: %v", err)
	}
	keepSet := make(map[object.ID]bool, len(roots))
	for _, r := range roots {
		keepSet[r] = true
	}
	for id := range m.model {
		if !keepSet[id] {
			delete(m.model, id)
		}
	}
	if len(res.RetainedIDs) != len(m.model) {
		t.Fatalf("Collect RetainedIDs = %d, want %d", len(res.RetainedIDs), len(m.model))
	}
}

func TestRapidLooseStoreDifferentialStateMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var pool []object.Object
	for i := range 6 {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(strings.Repeat("loose-blob-", i+1))))
		if err != nil {
			t.Fatal(err)
		}
		pool = append(pool, b)
	}
	baseTemp := t.TempDir()
	seq := 0
	rapid.Check(t, func(rt *rapid.T) {
		seq++
		dir := filepath.Join(baseTemp, strings.Repeat("s", 1)+string(rune('a'+(seq%26)))+filepath.Base(t.Name()), time.Now().Format("150405.000000000"))
		s, err := Open(context.Background(), dir, object.SHA1, Options{CreateDir: true})
		if err != nil {
			rt.Fatal(err)
		}
		sm := &looseStateMachine{
			ctx:   ctx,
			store: s,
			model: make(map[object.ID][]byte),
			pool:  pool,
		}
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}
