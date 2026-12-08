package filter_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/worktree"
)

// chunkedReader partitions data into variable-sized chunks on successive Read
// calls and optionally injects an error after delivering all configured bytes
// or tracks Close invocations.
type chunkedReader struct {
	data       []byte
	pos        int
	chunkSizes []int
	step       int
	terminal   error
	closeErr   error

	mu     sync.Mutex
	reads  int
	closed bool
	closes int
	onRead func(readIndex int)
}

func newChunkedReader(data []byte, chunkSizes ...int) *chunkedReader {
	return &chunkedReader{
		data:       data,
		chunkSizes: chunkSizes,
	}
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	r.reads++
	idx := r.reads
	hook := r.onRead
	r.mu.Unlock()

	if hook != nil {
		hook(idx)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.pos >= len(r.data) {
		if r.terminal != nil {
			return 0, r.terminal
		}
		return 0, io.EOF
	}
	limit := len(p)
	if len(r.chunkSizes) > 0 {
		sz := r.chunkSizes[r.step%len(r.chunkSizes)]
		r.step++
		if sz > 0 && sz < limit {
			limit = sz
		}
	}
	rem := len(r.data) - r.pos
	if rem < limit {
		limit = rem
	}
	n := copy(p, r.data[r.pos:r.pos+limit])
	r.pos += n
	return n, nil
}

func (r *chunkedReader) Close() error {
	r.mu.Lock()
	r.closed = true
	r.closes++
	r.mu.Unlock()
	return r.closeErr
}

func (r *chunkedReader) readCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

func (r *chunkedReader) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closes
}

func readInChunks(r io.Reader, chunkSizes ...int) ([]byte, error) {
	var out []byte
	step := 0
	for {
		sz := 16
		if len(chunkSizes) > 0 {
			sz = chunkSizes[step%len(chunkSizes)]
			step++
			if sz <= 0 {
				sz = 1
			}
		}
		buf := make([]byte, sz)
		n, err := r.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return out, err
		}
	}
}

type fakeProgramRefusalError struct {
	program string
	refused bool
}

func (e *fakeProgramRefusalError) Error() string {
	return "program refused: " + e.program
}

func (e *fakeProgramRefusalError) IsProgramRefusal() bool {
	return e != nil && e.refused
}

func mustComputeBlobID(tb testing.TB, format object.Format, data []byte) object.ID {
	tb.Helper()
	id, err := object.HashObject(context.Background(), format, object.KindBlob, int64(len(data)), strings.NewReader(string(data)))
	if err != nil {
		tb.Fatalf("HashObject: %v", err)
	}
	return id
}

func singlePathAttrs(path string, attrs map[string]attr.State) attr.Reader {
	return attr.MapReader(map[string]map[string]attr.State{
		path: attrs,
	})
}

type testReporter interface {
	Helper()
	Fatalf(format string, args ...any)
}

func mustConvertBytes(
	tb testReporter,
	conv *filter.Converter,
	req filter.Request,
	data []byte,
) ([]byte, filter.Result) {
	tb.Helper()
	s, err := conv.ConvertStream(context.Background(), req, newChunkedReader(data, 7, 3, 19))
	if err != nil {
		tb.Fatalf("ConvertStream(%q, %s): %v", req.Path, req.Direction, err)
	}
	out, err := readInChunks(s, 5, 11, 2)
	if err != nil {
		_ = s.Close()
		tb.Fatalf("Read(%q, %s): %v", req.Path, req.Direction, err)
	}
	if err := s.Close(); err != nil {
		tb.Fatalf("Close(%q, %s): %v", req.Path, req.Direction, err)
	}
	res, ok := s.Result()
	if !ok {
		tb.Fatalf("Result(%q, %s) not marked complete after clean EOF", req.Path, req.Direction)
	}
	return out, res
}

func failingSourceErr(msg string) error {
	return &worktree.WorkspaceError{
		Kind:  worktree.ErrStorageFailure,
		Op:    "read",
		Path:  "input.txt",
		Cause: errors.New(msg),
	}
}
