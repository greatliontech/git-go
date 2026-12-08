package filterproto_test

import (
	"bytes"
	"context"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/worktree/filterproto"
)

func transformXOR(in []byte, key byte) []byte {
	out := make([]byte, len(in))
	for i, b := range in {
		out[i] = b ^ key
	}
	return out
}

type failingReader struct {
	prefix []byte
	offset int
	err    error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.offset < len(r.prefix) {
		n := copy(p, r.prefix[r.offset:])
		r.offset += n
		return n, nil
	}
	return 0, r.err
}

type smallChunkReader struct {
	data  []byte
	pos   int
	chunk int
}

func (r *smallChunkReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := min(len(p), max(1, r.chunk), len(r.data)-r.pos)
	copy(p, r.data[r.pos:r.pos+n])
	r.pos += n
	return n, nil
}

func buildTextPackets(tb testing.TB, lines ...string) []byte {
	tb.Helper()
	var out []byte
	for _, line := range lines {
		if line == "0000" {
			var err error
			out, err = pktline.AppendControlPacket(out, pktline.KindFlush)
			if err != nil {
				tb.Fatalf("AppendControlPacket(flush): %v", err)
			}
			continue
		}
		if line == "0001" {
			var err error
			out, err = pktline.AppendControlPacket(out, pktline.KindDelim)
			if err != nil {
				tb.Fatalf("AppendControlPacket(delim): %v", err)
			}
			continue
		}
		var err error
		out, err = pktline.AppendTextPacket(out, line)
		if err != nil {
			tb.Fatalf("AppendTextPacket(%q): %v", line, err)
		}
	}
	return out
}

type recordedCall struct {
	req  filterproto.ServerRequest
	body []byte
}

type delayedRule struct {
	pollsBeforeReady int
	dropFromList     bool
	extraUnexpected  string
	retrieveStatus   filterproto.ResponseStatus
	retrieveFinal    filterproto.ResponseStatus
}

type scriptedDelayServer struct {
	mu          sync.Mutex
	xorKey      byte
	rules       map[string]delayedRule
	pathStatus  map[string]filterproto.ResponseStatus
	pathFinal   map[string]filterproto.ResponseStatus
	listStatus  filterproto.ResponseStatus
	listBatches [][]string
	useBatches  bool
	batchIdx    int
	pending     map[string]*serverPendingItem
	calls       []recordedCall
	listCount   int
}

type serverPendingItem struct {
	pollsLeft int
	output    []byte
	rule      delayedRule
	ready     bool
}

func newScriptedDelayServer(xorKey byte) *scriptedDelayServer {
	return &scriptedDelayServer{
		xorKey:     xorKey,
		rules:      make(map[string]delayedRule),
		pathStatus: make(map[string]filterproto.ResponseStatus),
		pathFinal:  make(map[string]filterproto.ResponseStatus),
		pending:    make(map[string]*serverPendingItem),
	}
}

type trackingReadCloser struct {
	r      *bytes.Reader
	closed atomic.Int32
}

func newTrackingReadCloser(data []byte) *trackingReadCloser {
	return &trackingReadCloser{r: bytes.NewReader(data)}
}

func (t *trackingReadCloser) Read(p []byte) (int, error) {
	return t.r.Read(p)
}

func (t *trackingReadCloser) Close() error {
	t.closed.Add(1)
	return nil
}

func (s *scriptedDelayServer) recordedCalls() []recordedCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func (s *scriptedDelayServer) listCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listCount
}

func (s *scriptedDelayServer) HandleFilter(_ context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
	body, err := io.ReadAll(content)
	if err != nil {
		return filterproto.Response{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.calls = append(s.calls, recordedCall{
		req:  req,
		body: body,
	})

	if st, ok := s.pathStatus[req.Pathname]; ok {
		return filterproto.Response{Status: st}, nil
	}

	if req.Direction == filterproto.DirectionSmudge {
		if item, exists := s.pending[req.Pathname]; exists && !req.CanDelay {
			delete(s.pending, req.Pathname)
			if item.rule.retrieveStatus != 0 && item.rule.retrieveStatus != filterproto.StatusSuccess {
				return filterproto.Response{Status: item.rule.retrieveStatus}, nil
			}
			return filterproto.Response{
				Status:      filterproto.StatusSuccess,
				Content:     bytes.NewReader(item.output),
				FinalStatus: item.rule.retrieveFinal,
			}, nil
		}
		if rule, hasRule := s.rules[req.Pathname]; hasRule && req.CanDelay {
			polls := max(1, rule.pollsBeforeReady)
			s.pending[req.Pathname] = &serverPendingItem{
				pollsLeft: polls,
				output:    transformXOR(body, s.xorKey),
				rule:      rule,
			}
			return filterproto.Response{Status: filterproto.StatusDelayed}, nil
		}
	}

	finalSt := s.pathFinal[req.Pathname]
	return filterproto.Response{
		Status:      filterproto.StatusSuccess,
		Content:     bytes.NewReader(transformXOR(body, s.xorKey)),
		FinalStatus: finalSt,
	}, nil
}

func (s *scriptedDelayServer) ListAvailableBlobs(_ context.Context) ([]string, filterproto.ResponseStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.listCount++
	if s.listStatus != 0 && s.listStatus != filterproto.StatusSuccess {
		return nil, s.listStatus, nil
	}
	if s.useBatches {
		if s.batchIdx >= len(s.listBatches) {
			return nil, filterproto.StatusSuccess, nil
		}
		batch := slices.Clone(s.listBatches[s.batchIdx])
		s.batchIdx++
		return batch, filterproto.StatusSuccess, nil
	}

	var avail []string
	for {
		keys := make([]string, 0, len(s.pending))
		for k := range s.pending {
			keys = append(keys, k)
		}
		slices.Sort(keys)

		waitable := 0
		for _, k := range keys {
			item := s.pending[k]
			if item.ready {
				continue
			}
			item.pollsLeft--
			if item.rule.extraUnexpected != "" {
				avail = append(avail, item.rule.extraUnexpected)
			}
			if item.rule.dropFromList {
				delete(s.pending, k)
				continue
			}
			if item.pollsLeft <= 0 {
				item.ready = true
				avail = append(avail, k)
			} else {
				waitable++
			}
		}
		if len(avail) > 0 || waitable == 0 {
			break
		}
	}
	return avail, filterproto.StatusSuccess, nil
}
