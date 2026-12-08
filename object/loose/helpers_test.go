package loose

import "io"

type failingReaderAt struct {
	data    []byte
	pos     int
	failPos int
	err     error
	reads   int
	closed  bool
	closeFn func() error
}

func (r *failingReaderAt) Read(p []byte) (int, error) {
	r.reads++
	if r.pos >= r.failPos {
		return 0, r.err
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	avail := min(len(p), r.failPos-r.pos, len(r.data)-r.pos)
	copy(p, r.data[r.pos:r.pos+avail])
	r.pos += avail
	return avail, nil
}

func (r *failingReaderAt) Close() error {
	r.closed = true
	if r.closeFn != nil {
		return r.closeFn()
	}
	return nil
}

type bogusCountReader struct {
	count int
	err   error
}

func (b bogusCountReader) Read([]byte) (int, error) {
	return b.count, b.err
}
