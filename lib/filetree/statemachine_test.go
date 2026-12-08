package filetree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

func classifyTreeErr(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrOutsideRoot):
		return "outside-root"
	case errors.Is(err, ErrNoEntry):
		return "no-entry"
	case errors.Is(err, ErrEntryExists):
		return "entry-exists"
	case errors.Is(err, ErrStorageFailure):
		return "storage-failure"
	default:
		return fmt.Sprintf("other:%T:%v", err, err)
	}
}

func genModelPath() *rapid.Generator[string] {
	seg := rapid.SampledFrom([]string{"a", "b", "c", "d"})
	return rapid.OneOf(
		seg,
		rapid.Map(rapid.SliceOfN(seg, 2, 3), func(parts []string) string {
			return strings.Join(parts, "/")
		}),
		rapid.SampledFrom([]string{"", "../esc", "/abs", "a//b", "a/./b"}),
	)
}

func genWriteOpts() *rapid.Generator[WriteOptions] {
	return rapid.Custom(func(t *rapid.T) WriteOptions {
		hasMod := rapid.Bool().Draw(t, "hasMod")
		var mod time.Time
		if hasMod {
			sec := rapid.Int64Range(1_700_000_000, 1_800_000_000).Draw(t, "sec")
			mod = time.Unix(sec, 0).UTC()
		}
		return WriteOptions{
			Executable:    rapid.Bool().Draw(t, "exec"),
			ReadOnly:      rapid.Bool().Draw(t, "ro"),
			CreateParents: rapid.Bool().Draw(t, "parents"),
			ModTime:       mod,
		}
	})
}

type treeDiffSM struct {
	osTree      *OSTree
	memTree     *MemTree
	exactMtimes map[string]bool
}

func (m *treeDiffSM) assertSameErr(t *rapid.T, op, path string, osErr, memErr error) bool {
	cOS := classifyTreeErr(osErr)
	cMem := classifyTreeErr(memErr)
	if cOS != cMem {
		t.Fatalf("%s(%q): OSTree err=%v (%s) != MemTree err=%v (%s)", op, path, osErr, cOS, memErr, cMem)
	}
	return osErr == nil
}

func (m *treeDiffSM) MkdirAll(t *rapid.T) {
	ctx := context.Background()
	p := genModelPath().Draw(t, "path")
	eOS := m.osTree.MkdirAll(ctx, p)
	eMem := m.memTree.MkdirAll(ctx, p)
	m.assertSameErr(t, "MkdirAll", p, eOS, eMem)
}

func (m *treeDiffSM) AddOrWriteStream(t *rapid.T) {
	ctx := context.Background()
	p := genModelPath().Draw(t, "path")
	data := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(t, "data")
	opts := genWriteOpts().Draw(t, "opts")
	useStream := rapid.Bool().Draw(t, "stream")

	var eOS, eMem error
	if useStream {
		eOS = m.osTree.WriteStream(ctx, p, bytes.NewReader(data), opts)
		eMem = m.memTree.WriteStream(ctx, p, bytes.NewReader(data), opts)
	} else {
		eOS = m.osTree.AddFile(ctx, p, data, opts)
		eMem = m.memTree.AddFile(ctx, p, data, opts)
	}
	if m.assertSameErr(t, "AddFile/WriteStream", p, eOS, eMem) {
		m.exactMtimes[p] = !opts.ModTime.IsZero()
	}
}

func (m *treeDiffSM) PublishOrStream(t *rapid.T) {
	ctx := context.Background()
	p := genModelPath().Draw(t, "path")
	data := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(t, "data")
	opts := genWriteOpts().Draw(t, "opts")
	useStream := rapid.Bool().Draw(t, "stream")

	var eOS, eMem error
	if useStream {
		eOS = m.osTree.PublishStream(ctx, p, bytes.NewReader(data), opts)
		eMem = m.memTree.PublishStream(ctx, p, bytes.NewReader(data), opts)
	} else {
		eOS = m.osTree.PublishFile(ctx, p, data, opts)
		eMem = m.memTree.PublishFile(ctx, p, data, opts)
	}
	if m.assertSameErr(t, "PublishFile/PublishStream", p, eOS, eMem) {
		m.exactMtimes[p] = !opts.ModTime.IsZero()
	}
}

func (m *treeDiffSM) PutSymlink(t *rapid.T) {
	ctx := context.Background()
	p := genModelPath().Draw(t, "path")
	target := rapid.SampledFrom([]string{
		"a", "b/c", "../a", "../../outside", "/abs/outside", "",
	}).Draw(t, "target")
	replace := rapid.Bool().Draw(t, "replace")

	eOS := m.osTree.PutSymlink(ctx, p, target, replace)
	eMem := m.memTree.PutSymlink(ctx, p, target, replace)
	if m.assertSameErr(t, "PutSymlink", p, eOS, eMem) {
		delete(m.exactMtimes, p)
	}
}

func (m *treeDiffSM) SetModTime(t *rapid.T) {
	ctx := context.Background()
	p := genModelPath().Draw(t, "path")
	sec := rapid.Int64Range(1_700_000_000, 1_800_000_000).Draw(t, "sec")
	ts := time.Unix(sec, 0).UTC()

	tOS, eOS := m.osTree.SetModTime(ctx, p, ts)
	tMem, eMem := m.memTree.SetModTime(ctx, p, ts)
	if m.assertSameErr(t, "SetModTime", p, eOS, eMem) {
		if !tOS.Truncate(time.Second).Equal(tMem.Truncate(time.Second)) {
			t.Fatalf("SetModTime(%q) returned %v vs %v", p, tOS, tMem)
		}
		m.exactMtimes[p] = true
	}
}

func (m *treeDiffSM) Remove(t *rapid.T) {
	ctx := context.Background()
	p := genModelPath().Draw(t, "path")
	eOS := m.osTree.Remove(ctx, p)
	eMem := m.memTree.Remove(ctx, p)
	if m.assertSameErr(t, "Remove", p, eOS, eMem) {
		delete(m.exactMtimes, p)
	}
}

func (m *treeDiffSM) InspectPath(t *rapid.T) {
	ctx := context.Background()
	p := genModelPath().Draw(t, "path")

	iOS, eOS := m.osTree.Lstat(ctx, p)
	iMem, eMem := m.memTree.Lstat(ctx, p)
	if m.assertSameErr(t, "Lstat", p, eOS, eMem) {
		execMatch := runtime.GOOS == "windows" || iOS.Executable == iMem.Executable
		if iOS.Name != iMem.Name || iOS.Kind != iMem.Kind || !execMatch || iOS.ReadOnly != iMem.ReadOnly || iOS.HasModTime != iMem.HasModTime {
			t.Fatalf("Lstat(%q) mismatch: os=%+v mem=%+v", p, iOS, iMem)
		}
		if iOS.Kind == KindRegular && iOS.Size != iMem.Size {
			t.Fatalf("Lstat(%q) regular size: os=%d mem=%d", p, iOS.Size, iMem.Size)
		}
		if m.exactMtimes[p] && iOS.Kind == KindRegular && !iOS.ModTime.Truncate(time.Second).Equal(iMem.ModTime.Truncate(time.Second)) {
			t.Fatalf("Lstat(%q) explicit ModTime: os=%v mem=%v", p, iOS.ModTime, iMem.ModTime)
		}
	}

	bOS, rEOS := m.osTree.ReadFile(ctx, p)
	bMem, rEMem := m.memTree.ReadFile(ctx, p)
	if m.assertSameErr(t, "ReadFile", p, rEOS, rEMem) && !bytes.Equal(bOS, bMem) {
		t.Fatalf("ReadFile(%q) bytes mismatch: %x vs %x", p, bOS, bMem)
	}

	rcOS, oEOS := m.osTree.Open(ctx, p)
	rcMem, oEMem := m.memTree.Open(ctx, p)
	if m.assertSameErr(t, "Open", p, oEOS, oEMem) {
		sOS, err1 := io.ReadAll(rcOS)
		_ = rcOS.Close()
		sMem, err2 := io.ReadAll(rcMem)
		_ = rcMem.Close()
		if err1 != nil || err2 != nil || !bytes.Equal(sOS, sMem) {
			t.Fatalf("Open(%q) stream mismatch: (%x, %v) vs (%x, %v)", p, sOS, err1, sMem, err2)
		}
	}

	lOS, lEOS := m.osTree.Readlink(ctx, p)
	lMem, lEMem := m.memTree.Readlink(ctx, p)
	if m.assertSameErr(t, "Readlink", p, lEOS, lEMem) && lOS != lMem {
		t.Fatalf("Readlink(%q): %q vs %q", p, lOS, lMem)
	}

	dOS, dEOS := m.osTree.ReadDir(ctx, p)
	dMem, dEMem := m.memTree.ReadDir(ctx, p)
	if m.assertSameErr(t, "ReadDir", p, dEOS, dEMem) {
		if len(dOS) != len(dMem) {
			t.Fatalf("ReadDir(%q) count: os=%d mem=%d", p, len(dOS), len(dMem))
		}
		names := make([]string, len(dOS))
		for i := range dOS {
			names[i] = dOS[i].Name
			execMatch := runtime.GOOS == "windows" || dOS[i].Executable == dMem[i].Executable
			if dOS[i].Name != dMem[i].Name || dOS[i].Kind != dMem[i].Kind || !execMatch || dOS[i].ReadOnly != dMem[i].ReadOnly {
				t.Fatalf("ReadDir(%q)[%d] mismatch: os=%+v mem=%+v", p, i, dOS[i], dMem[i])
			}
		}
		if !slices.IsSorted(names) {
			t.Fatalf("ReadDir(%q) not sorted: %v", p, names)
		}
	}
}

func (m *treeDiffSM) Check(t *rapid.T) {
	ctx := context.Background()
	m.checkSubtree(t, ctx, "")
}

func (m *treeDiffSM) checkSubtree(t *rapid.T, ctx context.Context, dir string) {
	dOS, eOS := m.osTree.ReadDir(ctx, dir)
	dMem, eMem := m.memTree.ReadDir(ctx, dir)
	if !m.assertSameErr(t, "Check.ReadDir", dir, eOS, eMem) {
		return
	}
	if len(dOS) != len(dMem) {
		t.Fatalf("Check.ReadDir(%q) len os=%d mem=%d", dir, len(dOS), len(dMem))
	}
	for i := range dOS {
		child := dOS[i].Name
		if dir != "" {
			child = dir + "/" + child
		}
		if dOS[i].Name != dMem[i].Name || dOS[i].Kind != dMem[i].Kind {
			t.Fatalf("Check child %q mismatch: os=%+v mem=%+v", child, dOS[i], dMem[i])
		}
		switch dOS[i].Kind {
		case KindDirectory:
			m.checkSubtree(t, ctx, child)
		case KindRegular:
			b1, err1 := m.osTree.ReadFile(ctx, child)
			b2, err2 := m.memTree.ReadFile(ctx, child)
			if err1 != nil || err2 != nil || !bytes.Equal(b1, b2) {
				t.Fatalf("Check regular %q mismatch: (%x, %v) vs (%x, %v)", child, b1, err1, b2, err2)
			}
		case KindSymlink:
			l1, err1 := m.osTree.Readlink(ctx, child)
			l2, err2 := m.memTree.Readlink(ctx, child)
			if err1 != nil || err2 != nil || l1 != l2 {
				t.Fatalf("Check symlink %q mismatch: (%q, %v) vs (%q, %v)", child, l1, err1, l2, err2)
			}
		}
	}
}

func TestRapidDifferentialOSTreeVsMemTree(t *testing.T) {
	t.Parallel()

	// Create one temp parent and open an isolated subdirectory per rapid trial so
	// t.TempDir() isn't called inside rapid's inner *rapid.T loop.
	parentDir := t.TempDir()
	var trialSeq atomic.Int64

	rapid.Check(t, func(rt *rapid.T) {
		dir := filepath.Join(parentDir, fmt.Sprintf("trial-%d", trialSeq.Add(1)))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			rt.Fatalf("MkdirAll trial dir: %v", err)
		}
		osTr, err := OpenOS(dir, OSOptions{})
		if err != nil {
			rt.Fatalf("OpenOS: %v", err)
		}
		defer func() { _ = osTr.Close() }()

		var tick atomic.Int64
		base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		memTr := NewMem(MemOptions{
			Now: func() time.Time {
				return base.Add(time.Duration(tick.Add(1)) * time.Second)
			},
		})

		sm := &treeDiffSM{
			osTree:      osTr,
			memTree:     memTr,
			exactMtimes: make(map[string]bool),
		}
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}
