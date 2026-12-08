package objmidx_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/stores/object/midx"
	"pgregory.net/rapid"
)

type midxStateMachine struct {
	t      *testing.T
	ctx    context.Context
	dir    string
	ps     *testPackSource
	ms     *objmidx.Store
	allMap map[object.ID][]byte
	midxOn bool
	pool   []object.Object
}

func (m *midxStateMachine) Check(rt *rapid.T) {
	if !m.midxOn {
		return
	}
	var gotIDs []object.ID
	if err := m.ms.Each(m.ctx, func(id object.ID) error {
		gotIDs = append(gotIDs, id)
		return nil
	}); err != nil {
		rt.Fatalf("ms.Each: %v", err)
	}
	wantIDs := slices.Collect(maps.Keys(m.allMap))
	object.SortIDs(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		rt.Fatalf("ms.Each = %v, want %v", gotIDs, wantIDs)
	}
	for _, id := range wantIDs {
		ok, err := m.ms.Has(m.ctx, id)
		if err != nil || !ok {
			rt.Fatalf("ms.Has(%s) = (%v, %v)", id, ok, err)
		}
		obj, err := m.ms.Object(m.ctx, id)
		if err != nil {
			rt.Fatalf("ms.Object(%s): %v", id, err)
		}
		sz, err := obj.Size(m.ctx)
		if err != nil || sz != uint64(len(m.allMap[id])) {
			rt.Fatalf("ms.Object(%s).Size = (%d, %v), want %d", id, sz, err, len(m.allMap[id]))
		}
		data, err := object.ReadAll(m.ctx, obj)
		if err != nil || !bytes.Equal(data, m.allMap[id]) {
			rt.Fatalf("ms.Object(%s) payload = (%q, %v), want %q", id, data, err, m.allMap[id])
		}
		resolved, err := m.ms.ResolvePrefix(m.ctx, id.String())
		if err != nil || resolved != id {
			rt.Fatalf("ms.ResolvePrefix(%s) = (%s, %v)", id, resolved, err)
		}
	}
}

func (m *midxStateMachine) PersistAndRefreshMIDX(rt *rapid.T) {
	obj := m.pool[rapid.IntRange(0, len(m.pool)-1).Draw(rt, "idx")]
	data, err := object.ReadAll(m.ctx, obj)
	if err != nil {
		rt.Fatal(err)
	}
	m.ps.persistPack(rt, m.ctx, obj)
	m.allMap[obj.ID()] = data
	cands := candidatesFromPacks(rt, m.dir, m.ps.handles())
	incremental := rapid.Bool().Draw(rt, "incremental")
	if _, err := m.ms.WriteCandidates(m.ctx, cands, midx.CandidateWriteOptions{
		Incremental:       incremental,
		WriteReverseIndex: true,
	}, 2, 8); err != nil {
		rt.Fatalf("ms.WriteCandidates: %v", err)
	}
	m.midxOn = true
}

func TestMIDXStoreReadTierAndRapidStateMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var pool []object.Object
	for i := range 5 {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte(fmt.Sprintf("midx-tier-blob-%d", i))))
		if err != nil {
			t.Fatal(err)
		}
		pool = append(pool, b)
	}
	baseDir := t.TempDir()
	seq := 0
	rapid.Check(t, func(rt *rapid.T) {
		seq++
		dir := filepath.Join(baseDir, fmt.Sprintf("midx-run-%d", seq))
		ps := newTestPackSource(dir, object.SHA1)
		msMin4, err := objmidx.Open(context.Background(), dir, object.SHA1, ps, objmidx.Options{
			SharedPerm:      fsio.SharedPerm{},
			MinPrefixHexLen: 4,
		})
		if err != nil {
			rt.Fatal(err)
		}
		if _, err := msMin4.ResolvePrefix(ctx, "abc"); !errors.Is(err, object.ErrInvalidPrefix) {
			rt.Fatalf("ResolvePrefix(<4 chars) = %v, want ErrInvalidPrefix", err)
		}
		ms, err := objmidx.Open(context.Background(), dir, object.SHA1, ps, objmidx.Options{
			SharedPerm: fsio.SharedPerm{},
		})
		if err != nil {
			rt.Fatal(err)
		}
		sm := &midxStateMachine{
			t:      t,
			ctx:    ctx,
			dir:    dir,
			ps:     ps,
			ms:     ms,
			allMap: make(map[object.ID][]byte),
			pool:   pool,
		}
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}
