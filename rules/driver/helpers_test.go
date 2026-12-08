package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
)

func computeObjectID(format object.Format, kind object.Kind, payload []byte) object.ID {
	if !format.Valid() {
		format = object.SHA1
	}
	h, err := object.NewRawHasher(format)
	if err != nil {
		panic(err)
	}
	hdr := fmt.Sprintf("%s %d\x00", kind.String(), len(payload))
	_, _ = h.Write([]byte(hdr))
	_, _ = h.Write(payload)
	id, err := h.SumID()
	if err != nil {
		panic(err)
	}
	return id
}

func sampleObjectID(b byte) object.ID {
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = b
	}
	id, err := object.IDFromRawBytes(object.SHA1, raw)
	if err != nil {
		panic(err)
	}
	return id
}

type testBlob struct {
	format    object.Format
	id        object.ID
	data      []byte
	openCalls atomic.Int64
}

func newTestBlob(format object.Format, data []byte) *testBlob {
	if !format.Valid() {
		format = object.SHA1
	}
	return &testBlob{
		format: format,
		id:     computeObjectID(format, object.KindBlob, data),
		data:   bytes.Clone(data),
	}
}

func (b *testBlob) Format() object.Format { return b.format }
func (b *testBlob) Kind() object.Kind     { return object.KindBlob }
func (b *testBlob) ID() object.ID         { return b.id }

func (b *testBlob) Size(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return uint64(len(b.data)), nil
}

func (b *testBlob) Open(ctx context.Context) (io.ReadCloser, error) {
	b.openCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(b.data)), nil
}

type memTextconvCache struct {
	mu        sync.Mutex
	entries   map[driver.TextconvCacheKey][]byte
	lookups   int
	stores    int
	lookupErr error
	storeErr  error
}

func newMemTextconvCache() *memTextconvCache {
	return &memTextconvCache{
		entries: make(map[driver.TextconvCacheKey][]byte),
	}
}

func (c *memTextconvCache) Lookup(ctx context.Context, key driver.TextconvCacheKey) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lookups++
	if c.lookupErr != nil {
		return nil, false, c.lookupErr
	}
	v, ok := c.entries[key]
	return v, ok, nil
}

func (c *memTextconvCache) Store(ctx context.Context, key driver.TextconvCacheKey, converted []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stores++
	if c.storeErr != nil {
		return c.storeErr
	}
	c.entries[key] = converted
	return nil
}

type mapAttrReader struct {
	attrs map[string]attr.State
	err   error
}

func (m *mapAttrReader) CheckAttrs(ctx context.Context, path string, names []string) ([]attr.State, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.err != nil {
		return nil, m.err
	}
	out := make([]attr.State, len(names))
	for i, n := range names {
		if st, ok := m.attrs[path+":"+n]; ok {
			out[i] = st
		} else if st, ok := m.attrs[path]; ok && n == "diff" {
			out[i] = st
		} else {
			out[i] = attr.UnspecifiedState()
		}
	}
	return out, nil
}

type testRegexCompiler struct{}

func (testRegexCompiler) Compile(ctx context.Context, pattern string, opts regex.CompileOptions) (regex.Matcher, error) {
	expr := pattern
	var flags strings.Builder
	if opts.Newline {
		flags.WriteByte('m')
	}
	if opts.CaseInsensitive {
		flags.WriteByte('i')
	}
	if flags.Len() > 0 {
		expr = "(?" + flags.String() + ")" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	re.Longest()
	return &testConcurrentMatcher{re: re}, nil
}

type testConcurrentMatcher struct {
	re *regexp.Regexp
}

func (m *testConcurrentMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{
		Ranges:         true,
		Captures:       true,
		UTF8:           true,
		ConcurrentSafe: true,
	}
}

func (m *testConcurrentMatcher) Search(ctx context.Context, req regex.Request) (regex.Match, error) {
	if err := ctx.Err(); err != nil {
		return regex.Match{}, err
	}
	start, end, ok := req.Bounds()
	if !ok {
		return regex.Match{}, &regex.EngineFailedError{Detail: "invalid bounds"}
	}
	idx := m.re.FindStringSubmatchIndex(req.Subject[start:end])
	if idx == nil {
		return regex.Match{}, nil
	}
	overall := regex.Span{Start: start + idx[0], End: start + idx[1], Matched: true}
	if req.MaxGroups == 0 {
		return regex.Match{Matched: true, Range: overall}, nil
	}
	groups := len(idx) / 2
	if req.MaxGroups > 0 && groups > req.MaxGroups {
		groups = req.MaxGroups
	}
	spans := make([]regex.Span, groups)
	for g := 0; g < groups; g++ {
		s, e := idx[2*g], idx[2*g+1]
		if s >= 0 && e >= s {
			spans[g] = regex.Span{Start: start + s, End: start + e, Matched: true}
		}
	}
	return regex.Match{
		Matched: true,
		Range:   overall,
		Groups:  spans,
	}, nil
}
