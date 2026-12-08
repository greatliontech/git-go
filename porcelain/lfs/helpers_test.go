package lfs_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lfs"
	lfsagent "github.com/greatliontech/git-go/lfs/agent"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/git-go/transport"
)

type pipeSSHConv struct {
	r      io.Reader
	w      io.Writer
	closer io.Closer
}

func (c *pipeSSHConv) Kind() transport.ConversationKind { return transport.ConversationStream }
func (c *pipeSSHConv) Metadata() transport.CarrierMetadata {
	return transport.CarrierMetadata{Carrier: "ssh", Kind: transport.ConversationStream}
}
func (c *pipeSSHConv) Advertisement() io.Reader { return c.r }
func (c *pipeSSHConv) Reader() io.Reader        { return c.r }
func (c *pipeSSHConv) Writer() io.Writer        { return c.w }
func (c *pipeSSHConv) Round(context.Context, transport.RoundRequest) (io.ReadCloser, error) {
	return nil, io.EOF
}
func (c *pipeSSHConv) Close() error { return c.closer.Close() }

type narrowMapReader struct {
	mu   sync.Mutex
	data map[lfs.PayloadPair][]byte
}

func (r *narrowMapReader) OpenPayload(ctx context.Context, pair lfs.PayloadPair, _ lfs.IOBounds) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	b, ok := r.data[pair]
	r.mu.Unlock()
	if !ok {
		return nil, &lfs.PayloadMissingError{Op: "open", Pair: pair}
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

type narrowMapWriter struct {
	mu   sync.Mutex
	data map[lfs.PayloadPair][]byte
}

func (w *narrowMapWriter) PutPayload(ctx context.Context, r io.Reader, opts lfs.PutPayloadOptions) (lfs.PutPayloadResult, error) {
	var buf bytes.Buffer
	pair, err := lfs.ConsumeAndVerifyInput(ctx, "put", r, opts.Expected, opts.Bounds, &buf)
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}
	w.mu.Lock()
	if w.data == nil {
		w.data = make(map[lfs.PayloadPair][]byte)
	}
	w.data[pair] = bytes.Clone(buf.Bytes())
	w.mu.Unlock()
	return lfs.PutPayloadResult{Pair: pair}, nil
}

type narrowMapReadWriter struct {
	*narrowMapReader
	*narrowMapWriter
}

type failingPresenceWriter struct {
	lfs.PayloadWriter
	err error
}

func (f failingPresenceWriter) HasPayload(context.Context, lfs.PayloadPair) (bool, error) {
	return false, f.err
}

type decoratedFileTree struct {
	inner filetree.Tree
}

func (d decoratedFileTree) UnwrapTree() any { return d.inner }
func (d decoratedFileTree) Close() error    { return d.inner.Close() }
func (d decoratedFileTree) Open(ctx context.Context, rel string) (io.ReadCloser, error) {
	return d.inner.Open(ctx, rel)
}
func (d decoratedFileTree) Lstat(ctx context.Context, rel string) (filetree.EntryInfo, error) {
	return d.inner.Lstat(ctx, rel)
}
func (d decoratedFileTree) ReadFile(ctx context.Context, rel string) ([]byte, error) {
	return d.inner.ReadFile(ctx, rel)
}
func (d decoratedFileTree) Readlink(ctx context.Context, rel string) (string, error) {
	return d.inner.Readlink(ctx, rel)
}
func (d decoratedFileTree) ReadDir(ctx context.Context, rel string) ([]filetree.EntryInfo, error) {
	return d.inner.ReadDir(ctx, rel)
}
func (d decoratedFileTree) SetModTime(ctx context.Context, rel string, modTime time.Time) (time.Time, error) {
	return d.inner.SetModTime(ctx, rel, modTime)
}
func (d decoratedFileTree) AddFile(ctx context.Context, rel string, data []byte, opts filetree.WriteOptions) error {
	return d.inner.AddFile(ctx, rel, data, opts)
}
func (d decoratedFileTree) WriteStream(ctx context.Context, rel string, r io.Reader, opts filetree.WriteOptions) error {
	return d.inner.WriteStream(ctx, rel, r, opts)
}
func (d decoratedFileTree) PublishFile(ctx context.Context, rel string, data []byte, opts filetree.WriteOptions) error {
	return d.inner.PublishFile(ctx, rel, data, opts)
}
func (d decoratedFileTree) PublishStream(ctx context.Context, rel string, r io.Reader, opts filetree.WriteOptions) error {
	return d.inner.PublishStream(ctx, rel, r, opts)
}
func (d decoratedFileTree) LockFile(ctx context.Context, rel string, opts filetree.LockOptions) (filetree.FileLock, error) {
	return d.inner.LockFile(ctx, rel, opts)
}
func (d decoratedFileTree) PutSymlink(ctx context.Context, rel, target string, replace bool) error {
	return d.inner.PutSymlink(ctx, rel, target, replace)
}
func (d decoratedFileTree) MkdirAll(ctx context.Context, rel string) error {
	return d.inner.MkdirAll(ctx, rel)
}
func (d decoratedFileTree) Remove(ctx context.Context, rel string) error {
	return d.inner.Remove(ctx, rel)
}

type prefixedStagingTree struct {
	inner  filetree.Tree
	prefix string
}

func (p prefixedStagingTree) UnwrapTree() any { return p.inner }
func (p prefixedStagingTree) pfx(rel string) string {
	if rel == "" {
		return strings.TrimSuffix(p.prefix, "/")
	}
	return p.prefix + rel
}
func (p prefixedStagingTree) Close() error { return p.inner.Close() }
func (p prefixedStagingTree) Open(ctx context.Context, rel string) (io.ReadCloser, error) {
	return p.inner.Open(ctx, p.pfx(rel))
}
func (p prefixedStagingTree) Lstat(ctx context.Context, rel string) (filetree.EntryInfo, error) {
	return p.inner.Lstat(ctx, p.pfx(rel))
}
func (p prefixedStagingTree) ReadFile(ctx context.Context, rel string) ([]byte, error) {
	return p.inner.ReadFile(ctx, p.pfx(rel))
}
func (p prefixedStagingTree) Readlink(ctx context.Context, rel string) (string, error) {
	return p.inner.Readlink(ctx, p.pfx(rel))
}
func (p prefixedStagingTree) ReadDir(ctx context.Context, rel string) ([]filetree.EntryInfo, error) {
	return p.inner.ReadDir(ctx, p.pfx(rel))
}
func (p prefixedStagingTree) SetModTime(ctx context.Context, rel string, modTime time.Time) (time.Time, error) {
	return p.inner.SetModTime(ctx, p.pfx(rel), modTime)
}
func (p prefixedStagingTree) AddFile(ctx context.Context, rel string, data []byte, opts filetree.WriteOptions) error {
	opts.CreateParents = true
	return p.inner.AddFile(ctx, p.pfx(rel), data, opts)
}
func (p prefixedStagingTree) WriteStream(ctx context.Context, rel string, r io.Reader, opts filetree.WriteOptions) error {
	opts.CreateParents = true
	return p.inner.WriteStream(ctx, p.pfx(rel), r, opts)
}
func (p prefixedStagingTree) PublishFile(ctx context.Context, rel string, data []byte, opts filetree.WriteOptions) error {
	opts.CreateParents = true
	return p.inner.PublishFile(ctx, p.pfx(rel), data, opts)
}
func (p prefixedStagingTree) PublishStream(ctx context.Context, rel string, r io.Reader, opts filetree.WriteOptions) error {
	opts.CreateParents = true
	return p.inner.PublishStream(ctx, p.pfx(rel), r, opts)
}
func (p prefixedStagingTree) LockFile(ctx context.Context, rel string, opts filetree.LockOptions) (filetree.FileLock, error) {
	opts.CreateParents = true
	return p.inner.LockFile(ctx, p.pfx(rel), opts)
}
func (p prefixedStagingTree) PutSymlink(ctx context.Context, rel, target string, replace bool) error {
	return p.inner.PutSymlink(ctx, p.pfx(rel), target, replace)
}
func (p prefixedStagingTree) MkdirAll(ctx context.Context, rel string) error {
	return p.inner.MkdirAll(ctx, p.pfx(rel))
}
func (p prefixedStagingTree) Remove(ctx context.Context, rel string) error {
	return p.inner.Remove(ctx, p.pfx(rel))
}

type readerBorrowerOnly struct {
	reader   *lfsfs.Store
	onBorrow func()
}

func (r *readerBorrowerOnly) OpenPayload(ctx context.Context, pair lfs.PayloadPair, bounds lfs.IOBounds) (io.ReadCloser, error) {
	return r.reader.OpenPayload(ctx, pair, bounds)
}

func (r *readerBorrowerOnly) BorrowPayloadFile(ctx context.Context, pair lfs.PayloadPair) (string, func() error, bool, error) {
	if r.onBorrow != nil {
		r.onBorrow()
	}
	return r.reader.BorrowPayloadFile(ctx, pair)
}

type lockedBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

type pipeAgentProcess struct {
	stdinW   *io.PipeWriter
	stdinR   *io.PipeReader
	stdoutR  *io.PipeReader
	stdoutW  *io.PipeWriter
	done     chan struct{}
	serveErr *error
}

func (p *pipeAgentProcess) Stdin() io.WriteCloser { return p.stdinW }
func (p *pipeAgentProcess) Stdout() io.ReadCloser { return p.stdoutR }
func (p *pipeAgentProcess) Stderr() io.Reader     { return strings.NewReader("") }
func (p *pipeAgentProcess) Wait() (int, error) {
	<-p.done
	return 0, *p.serveErr
}
func (p *pipeAgentProcess) Close() error {
	_ = p.stdinW.Close()
	_ = p.stdinR.Close()
	_ = p.stdoutR.Close()
	_ = p.stdoutW.Close()
	<-p.done
	return nil
}

type inMemoryCustomAgentHandler struct {
	stageDir string
	storage  map[string][]byte
	onBefore func(req lfsagent.ItemRequest) error
}

func (h *inMemoryCustomAgentHandler) Init(context.Context, lfsagent.InitRequest) *lfsagent.WireError {
	return nil
}

func (h *inMemoryCustomAgentHandler) Transfer(_ context.Context, req lfsagent.ItemRequest, _ lfsagent.ProgressReporter) (lfsagent.ServerItemResult, error) {
	if h.onBefore != nil {
		if err := h.onBefore(req); err != nil {
			return lfsagent.ServerItemResult{Error: &lfsagent.WireError{Code: 1, Message: err.Error()}}, nil
		}
	}
	if req.Event == lfsagent.OperationUpload {
		b, err := os.ReadFile(req.Path)
		if err != nil {
			return lfsagent.ServerItemResult{Error: &lfsagent.WireError{Code: 1, Message: err.Error()}}, nil
		}
		h.storage[req.OID] = b
		return lfsagent.ServerItemResult{}, nil
	}
	b, ok := h.storage[req.OID]
	if !ok {
		return lfsagent.ServerItemResult{Error: &lfsagent.WireError{Code: 404, Message: "missing"}}, nil
	}
	outPath := filepath.Join(h.stageDir, "dl-"+req.OID)
	if err := os.WriteFile(outPath, b, 0o600); err != nil {
		return lfsagent.ServerItemResult{Error: &lfsagent.WireError{Code: 1, Message: err.Error()}}, nil
	}
	return lfsagent.ServerItemResult{DownloadPath: outPath}, nil
}

type foreignProgramRefusedErr struct{ msg string }

func (e foreignProgramRefusedErr) Error() string          { return e.msg }
func (e foreignProgramRefusedErr) IsProgramRefusal() bool { return true }
