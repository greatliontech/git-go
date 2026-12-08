package transport_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

type stubHelperHandler struct {
	mu         sync.Mutex
	listCalls  int
	fetchCalls int
	pushCalls  int
	closed     bool
	listRes    transport.ListResult
	listErr    error
	fetchRes   transport.FetchResult
	fetchErr   error
	pushRes    transport.PushResult
	pushErr    error
}

func (s *stubHelperHandler) ListRefsHelper(_ context.Context, svc transport.Service, _ object.Format, _ transport.ListRefsOptions) (transport.ListResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCalls++
	res := s.listRes
	res.Service = svc
	return res, s.listErr
}

func (s *stubHelperHandler) FetchHelper(_ context.Context, _ object.Format, _ transport.FetchOptions) (transport.FetchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetchCalls++
	return s.fetchRes, s.fetchErr
}

func (s *stubHelperHandler) PushHelper(_ context.Context, _ object.Format, _ transport.PushOptions) (transport.PushResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pushCalls++
	return s.pushRes, s.pushErr
}

func (s *stubHelperHandler) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

type stubRunningProcess struct {
	stdin  *bytes.Buffer
	stdout *bytes.Reader
	stderr []byte
}

type nopWriteCloserBuf struct {
	*bytes.Buffer
}

func (nopWriteCloserBuf) Close() error { return nil }

func (p *stubRunningProcess) Stdin() io.WriteCloser { return nopWriteCloserBuf{p.stdin} }
func (p *stubRunningProcess) Stdout() io.ReadCloser { return io.NopCloser(p.stdout) }
func (p *stubRunningProcess) Stderr() []byte        { return p.stderr }
func (p *stubRunningProcess) Wait() (int, error)    { return 0, nil }
func (p *stubRunningProcess) Close() error          { return nil }

func TestHelperDispatchAndQuarantineSeam(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-helper-dispatch",
		"REQ-transport-client-helper-delivery",
		"REQ-transport-client-helper-result",
		"REQ-carrier-helper-handoff",
	)

	ctx := context.Background()

	// 1. HelperCommandMode enum validity and string formatting.
	for m := transport.HelperModeNone; m <= transport.HelperModeExport+1; m++ {
		wantValid := m <= transport.HelperModeExport
		if m.Valid() != wantValid {
			t.Fatalf("HelperCommandMode(%d).Valid() = %v, want %v", m, m.Valid(), wantValid)
		}
		_ = m.String()
	}

	// 2. HelperFallbackError nil safety, sentinel matching, and secret redaction.
	var nilFB *transport.HelperFallbackError
	if nilFB.Is(transport.ErrHelperFallbackSelected) || nilFB.Error() == "" || nilFB.GoString() == "" || nilFB.Close() != nil {
		t.Fatalf("nil *HelperFallbackError failed safety checks")
	}

	mainRef := reference.MustNewName("refs/heads/main")
	stub := &stubHelperHandler{
		listRes: transport.ListResult{
			Recognition: transport.RecognitionPresent,
			Mode:        transport.TransferModeHelper,
			HelperMode:  transport.HelperModeImport,
			Format:      object.SHA1,
			Refs: []transport.ServedRef{
				{Name: mainRef, UnknownID: true},
			},
		},
		fetchRes: transport.FetchResult{
			Mode:       transport.TransferModeHelper,
			HelperMode: transport.HelperModeImport,
			Format:     object.SHA1,
		},
		pushRes: transport.PushResult{
			Mode:       transport.TransferModeHelper,
			HelperMode: transport.HelperModeExport,
			Format:     object.SHA1,
		},
	}

	fbErr := &transport.HelperFallbackError{
		Helper:      "testgit",
		Destination: "https://user:s3cr3t@example.com/repo.git",
		Service:     transport.ServiceUploadPack,
		Handler:     stub,
	}
	if !errors.Is(fbErr, transport.ErrHelperFallbackSelected) {
		t.Fatalf("HelperFallbackError must match ErrHelperFallbackSelected")
	}
	if strings.Contains(fbErr.Error(), "s3cr3t") || strings.Contains(fbErr.GoString(), "s3cr3t") {
		t.Fatalf("HelperFallbackError leaked secret: %q / %q", fbErr.Error(), fbErr.GoString())
	}

	// 3. Peer ListRefs -> Fetch session reuse, ObjectInfo refusal, and Push dispatch.
	carrier := transport.CarrierFunc(func(_ context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		return nil, &transport.HelperFallbackError{
			Helper:      "testgit",
			Destination: req.Address.Raw(),
			Service:     req.Service,
			Handler:     stub,
		}
	})
	dOpts := transport.DefaultDialOptions()
	dOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "testgit", Carrier: carrier})
	dOpts.SchemePolicy = transport.AllowSchemes("testgit")
	dOpts.UserInitiated = true

	peer, err := transport.Dial(ctx, "testgit::/tmp/repo", dOpts)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = peer.Close() }()

	// ObjectInfo over fallback helper fails with CapabilityMissingError.
	_, oiErr := peer.ObjectInfo(ctx, transport.DefaultObjectInfoOptions())
	if !errors.Is(oiErr, transport.ErrCapabilityMissing) {
		t.Fatalf("ObjectInfo expected ErrCapabilityMissing, got %v", oiErr)
	}

	stub.mu.Lock()
	stub.closed = false
	stub.mu.Unlock()

	lRes, err := peer.ListRefs(ctx, transport.DefaultListRefsOptions())
	if err != nil {
		t.Fatalf("ListRefs: %v", err)
	}
	if lRes.Mode != transport.TransferModeHelper || lRes.HelperMode != transport.HelperModeImport || len(lRes.Refs) != 1 || !lRes.Refs[0].UnknownID {
		t.Fatalf("unexpected ListRefs result: %+v", lRes)
	}

	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.UnpromotedDelivery = true
	fRes, err := peer.Fetch(ctx, fOpts)
	if err != nil || fRes.Mode != transport.TransferModeHelper || fRes.HelperMode != transport.HelperModeImport {
		t.Fatalf("Fetch expected helper import result, got (%+v, %v)", fRes, err)
	}
	stub.mu.Lock()
	if !stub.closed || stub.listCalls != 1 || stub.fetchCalls != 1 {
		t.Fatalf("expected reused helper closed after Fetch, got closed=%v list=%d fetch=%d", stub.closed, stub.listCalls, stub.fetchCalls)
	}
	stub.closed = false
	stub.mu.Unlock()

	pOpts := transport.DefaultPushOptions()
	pOpts.Format = object.SHA1
	pRes, err := peer.Push(ctx, pOpts)
	if err != nil || pRes.Mode != transport.TransferModeHelper || pRes.HelperMode != transport.HelperModeExport {
		t.Fatalf("Push expected helper export result, got (%+v, %v)", pRes, err)
	}

	// 4. NewHelperFetchQuarantine + FinalizeHelperFetchQuarantine unpromoted delivery.
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("helper-blob\n")))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	hq, err := transport.NewHelperFetchQuarantine(transport.HelperQuarantineParams{
		Format:       object.SHA1,
		MarkPromisor: true,
	})
	if err != nil {
		t.Fatalf("NewHelperFetchQuarantine: %v", err)
	}
	if err := hq.Staging().Persist(ctx, blob); err != nil {
		t.Fatalf("Staging.Persist: %v", err)
	}
	finOpts := transport.DefaultFetchOptions()
	finOpts.Format = object.SHA1
	finOpts.UnpromotedDelivery = true
	baseFetch := transport.FetchResult{
		Mode:         transport.TransferModeHelper,
		HelperMode:   transport.HelperModeFetch,
		Format:       object.SHA1,
		ObtainedIDs:  []object.ID{blob.ID()},
		MarkPromisor: true,
	}
	finRes, err := transport.FinalizeHelperFetchQuarantine(
		ctx, object.SHA1, finOpts, hq, transport.ShallowUpdate{}, false, []object.ID{blob.ID()}, &baseFetch,
	)
	if err != nil {
		t.Fatalf("FinalizeHelperFetchQuarantine: %v", err)
	}
	if finRes.Quarantine == nil || len(finRes.AdmittedIDs) != 1 || finRes.AdmittedIDs[0] != blob.ID() {
		t.Fatalf("unexpected finalized quarantine result: %+v", finRes)
	}
	_ = finRes.Quarantine.Discard()

	// 5. NewHelperStreamConversation drains prefetched bytes ahead of stdout.
	proc := &stubRunningProcess{
		stdin:  &bytes.Buffer{},
		stdout: bytes.NewReader([]byte("tail")),
	}
	conv := transport.NewHelperStreamConversation(
		"helper", transport.ServiceUploadPack, "testgit::/tmp/repo", proc, []byte("head-"), transport.DefaultCarrierBounds(), nil,
	)
	gotBytes, err := io.ReadAll(conv.Reader())
	if err != nil || string(gotBytes) != "head-tail" {
		t.Fatalf("NewHelperStreamConversation read = (%q, %v), want %q", gotBytes, err, "head-tail")
	}
	_ = conv.Close()

	code, wErr, timedOut := transport.WaitHelperProcessBounded(ctx, proc, time.Second)
	if code != 0 || wErr != nil || timedOut {
		t.Fatalf("WaitHelperProcessBounded = (%d, %v, %v)", code, wErr, timedOut)
	}
}
