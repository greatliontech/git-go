package filetree

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

type treeFactory struct {
	name string
	open func(t *testing.T) Tree
}

func bothTreeFactories() []treeFactory {
	return []treeFactory{
		{
			name: "mem",
			open: func(t *testing.T) Tree {
				t.Helper()
				baseTime := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
				var tick atomic.Int64
				return NewMem(MemOptions{
					Now: func() time.Time {
						n := tick.Add(1)
						return baseTime.Add(time.Duration(n) * time.Millisecond)
					},
				})
			},
		},
		{
			name: "os",
			open: func(t *testing.T) Tree {
				t.Helper()
				dir := t.TempDir()
				tr, err := OpenOS(dir, OSOptions{})
				if err != nil {
					t.Fatalf("OpenOS: %v", err)
				}
				t.Cleanup(func() { _ = tr.Close() })
				return tr
			},
		},
	}
}

type failingAfterReader struct {
	prefix []byte
	err    error
	sent   bool
}

func (r *failingAfterReader) Read(p []byte) (int, error) {
	if !r.sent && len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	r.sent = true
	return 0, r.err
}

type cancellingOnEOFReader struct {
	data   []byte
	cancel context.CancelFunc
}

func (r *cancellingOnEOFReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	r.cancel()
	return 0, io.EOF
}

type reentrantTreeReader struct {
	tr     Tree
	path   string
	loaded bool
	buf    []byte
}

func (r *reentrantTreeReader) Read(p []byte) (int, error) {
	if !r.loaded {
		b, err := r.tr.ReadFile(context.Background(), r.path)
		if err != nil {
			return 0, err
		}
		r.buf = b
		r.loaded = true
	}
	if len(r.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}
