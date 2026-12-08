package agent_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs/agent"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type testAgentServer struct {
	initErr *agent.WireError
	fn      func(ctx context.Context, req agent.ItemRequest, report agent.ProgressReporter) (agent.ServerItemResult, error)
}

func (s *testAgentServer) Init(_ context.Context, _ agent.InitRequest) *agent.WireError {
	return s.initErr
}

func (s *testAgentServer) Transfer(ctx context.Context, req agent.ItemRequest, report agent.ProgressReporter) (agent.ServerItemResult, error) {
	return s.fn(ctx, req, report)
}

func TestProtocolExactJSONWireKeyOrderEscapingBoundsAndServeLoop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-agent-package",
		"REQ-lfs-transfer-agent-server",
		"REQ-lfs-transfer-agent-lines",
		"REQ-lfs-transfer-agent-bounds",
		"REQ-lfs-transfer-agent-init",
		"REQ-lfs-transfer-agent-request",
		"REQ-lfs-transfer-agent-action",
		"REQ-lfs-transfer-agent-progress",
		"REQ-lfs-transfer-agent-complete",
		"REQ-lfs-transfer-agent-error",
		"REQ-lfs-transfer-agent-terminate",
		"REQ-lfs-transfer-standalone-exchange",
		"REQ-lfs-transfer-standalone-file-wire",
	)

	// 1. Exact key ordering & HTML/line-separator/control escaping (`REQ-lfs-transfer-agent-lines`, `REQ-lfs-transfer-agent-init`, `REQ-lfs-transfer-agent-request`, `REQ-lfs-transfer-agent-action`).
	initLine, err := agent.FormatInitLine(agent.InitRequest{
		Operation:           agent.OperationUpload,
		Remote:              "origin<&>\u2028\u2029\x01",
		Concurrent:          true,
		ConcurrentTransfers: 8,
	}, false)
	if err != nil {
		t.Fatalf("FormatInitLine: %v", err)
	}
	wantInit := "{\"event\":\"init\",\"operation\":\"upload\",\"remote\":\"origin\\u003c\\u0026\\u003e\\u2028\\u2029\\u0001\",\"concurrent\":true,\"concurrenttransfers\":8}\n"
	if string(initLine) != wantInit {
		t.Fatalf("FormatInitLine =\n%s\nwant:\n%s", initLine, wantInit)
	}

	// Standalone-file wire forces `concurrent:false` and omits `code` on errors (`REQ-lfs-transfer-standalone-file-wire`).
	sfInitLine, err := agent.FormatInitLine(agent.InitRequest{
		Operation:           agent.OperationDownload,
		Remote:              "/srv/repo.git",
		Concurrent:          true,
		ConcurrentTransfers: 8,
	}, true)
	if err != nil || !strings.Contains(string(sfInitLine), `"concurrent":false`) {
		t.Fatalf("standalone-file FormatInitLine = (%s, %v)", sfInitLine, err)
	}
	oid := strings.Repeat("a1", 32)
	sfErrLine, err := agent.FormatCompleteLine(agent.CompleteEvent{
		OID:   oid,
		Error: &agent.WireError{Code: 404, Message: "missing"},
	}, true)
	if err != nil || string(sfErrLine) != `{"event":"complete","oid":"`+oid+`","error":{"message":"missing"}}`+"\n" {
		t.Fatalf("standalone-file FormatCompleteLine = (%s, %v)", sfErrLine, err)
	}

	// Upload item request with non-null action (lexical headers + zero-expiry `0001-01-01T00:00:00Z`) vs download standalone request (`action:null`, NO `path`!).
	upLine, err := agent.FormatItemRequestLine(agent.ItemRequest{
		Event: agent.OperationUpload,
		OID:   oid,
		Size:  4096,
		Path:  "/tmp/staged.bin",
		Action: &agent.Action{
			Href: "https://storage.example.com/put",
			Header: map[string]string{
				"Z-Custom":      "z",
				"Authorization": "Bearer tok",
			},
			ExpiresIn: 600,
		},
	})
	if err != nil {
		t.Fatalf("FormatItemRequestLine(upload): %v", err)
	}
	wantUp := `{"event":"upload","oid":"` + oid + `","size":4096,"path":"/tmp/staged.bin","action":{"href":"https://storage.example.com/put","header":{"Authorization":"Bearer tok","Z-Custom":"z"},"expires_at":"0001-01-01T00:00:00Z","expires_in":600}}` + "\n"
	if string(upLine) != wantUp {
		t.Fatalf("upload line =\n%s\nwant:\n%s", upLine, wantUp)
	}

	dlStandalone, err := agent.FormatItemRequestLine(agent.ItemRequest{
		Event:  agent.OperationDownload,
		OID:    oid,
		Size:   99,
		Action: nil,
	})
	if err != nil || string(dlStandalone) != `{"event":"download","oid":"`+oid+`","size":99,"action":null}`+"\n" {
		t.Fatalf("download standalone line = (%s, %v)", dlStandalone, err)
	}

	// Invalid UTF-8 path refused BEFORE emitting any message (`REQ-lfs-transfer-agent-lines`)!
	if _, err := agent.FormatItemRequestLine(agent.ItemRequest{
		Event: agent.OperationUpload,
		OID:   oid,
		Size:  1,
		Path:  string([]byte{'/', 'b', 'a', 'd', 0xff}),
	}); !errors.Is(err, agent.ErrInvalidOptions) {
		t.Fatalf("invalid UTF-8 upload path expected ErrInvalidOptions, got %v", err)
	}

	// 2. Duplicate JSON member rejection & bounds enforcement (`REQ-lfs-transfer-agent-bounds`).
	ctx := context.Background()
	dupReader, err := agent.NewLineReader(strings.NewReader(`{"event":"complete","event":"complete","oid":"`+oid+`"}`+"\n"), agent.DefaultBounds())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := dupReader.ReadObjectLine(ctx, "test-agent"); !errors.Is(err, agent.ErrAgentFailed) {
		t.Fatalf("duplicate JSON key expected ErrAgentFailed, got %v", err)
	}

	tightBounds := agent.DefaultBounds()
	tightBounds.MaxLineBytes = 16
	tightReader, _ := agent.NewLineReader(strings.NewReader(`{"event":"terminate"}`+"\n"), tightBounds)
	if _, _, err := tightReader.ReadObjectLine(ctx, "test-agent"); !errors.Is(err, agent.ErrLimitExceeded) {
		t.Fatalf("oversized line expected ErrLimitExceeded, got %v", err)
	}

	// Literal zero Bounds are admitted by ValidateBounds and fail with ErrLimitExceeded on non-empty lines.
	zeroReader, err := agent.NewLineReader(strings.NewReader("{}\n"), agent.Bounds{})
	if err != nil {
		t.Fatalf("NewLineReader(zero Bounds): %v", err)
	}
	if _, _, err := zeroReader.ReadObjectLine(ctx, "test-agent"); !errors.Is(err, agent.ErrLimitExceeded) {
		t.Fatalf("zero Bounds ReadObjectLine = %v, want ErrLimitExceeded", err)
	}
	if err := agent.ValidateBounds("test", agent.Bounds{MaxLineBytes: -1}); !errors.Is(err, agent.ErrInvalidOptions) {
		t.Fatalf("negative MaxLineBytes ValidateBounds = %v, want ErrInvalidOptions", err)
	}

	// 3. Symmetric `Serve` loop (`REQ-lfs-transfer-agent-server`).
	var clientIn bytes.Buffer
	clientIn.Write(sfInitLine)
	clientIn.Write(dlStandalone)
	clientIn.Write(agent.FormatTerminateLine())

	var srvOut bytes.Buffer
	srv := &testAgentServer{
		fn: func(_ context.Context, req agent.ItemRequest, report agent.ProgressReporter) (agent.ServerItemResult, error) {
			if req.Action != nil {
				return agent.ServerItemResult{}, errors.New("expected standalone nil action")
			}
			if err := report(50, 50); err != nil {
				return agent.ServerItemResult{}, err
			}
			if err := report(99, 49); err != nil {
				return agent.ServerItemResult{}, err
			}
			return agent.ServerItemResult{DownloadPath: "/tmp/dl-" + req.OID[:8]}, nil
		},
	}
	sOpts := agent.DefaultServeOptions()
	sOpts.StandaloneFileWire = true
	if err := agent.Serve(ctx, &clientIn, &srvOut, srv, sOpts); err != nil {
		t.Fatalf("agent.Serve: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(srvOut.String(), "\n"), "\n")
	if len(lines) != 4 ||
		lines[0] != "{}" ||
		!strings.Contains(lines[1], `"event":"progress"`) ||
		!strings.Contains(lines[2], `"bytesSoFar":99`) ||
		lines[3] != `{"event":"complete","oid":"`+oid+`","path":"/tmp/dl-`+oid[:8]+`"}` {
		t.Fatalf("unexpected Serve output lines:\n%s", srvOut.String())
	}

	// Negative nonzero expires_in in [-2147483647, 2147483647] is permitted; > 2147483647 is rejected (`REQ-lfs-transfer-action-wire`, `REQ-lfs-transfer-agent-action`).
	negActLine, err := agent.FormatItemRequestLine(agent.ItemRequest{
		Event:  agent.OperationDownload,
		OID:    oid,
		Size:   99,
		Action: &agent.Action{Href: "https://lfs.example.com/dl", ExpiresIn: -60},
	})
	if err != nil || !strings.Contains(string(negActLine), `"expires_in":-60`) {
		t.Fatalf("negative expires_in encoding = (%q, %v)", negActLine, err)
	}
	if _, err := agent.FormatItemRequestLine(agent.ItemRequest{
		Event:  agent.OperationDownload,
		OID:    oid,
		Size:   99,
		Action: &agent.Action{Href: "https://lfs.example.com/dl", ExpiresIn: 2147483648},
	}); !errors.Is(err, agent.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions on expires_in > 2147483647, got %v", err)
	}

	// Nil LineReader safety.
	var nilLR *agent.LineReader
	if nilLR.TotalBytes() != 0 || nilLR.MessageCount() != 0 {
		t.Fatalf("expected zero accessors on nil LineReader")
	}
	if _, _, err := nilLR.ReadObjectLine(ctx, "x"); !errors.Is(err, agent.ErrInvalidOptions) {
		t.Fatalf("nil LineReader.ReadObjectLine = %v, want ErrInvalidOptions", err)
	}
	_ = time.Now()
	_ = io.EOF
}

func TestEncodeJSONStringRoundTripProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-lfs-transfer-agent-lines")

	rapid.Check(t, func(rt *rapid.T) {
		s := rapid.String().Draw(rt, "s")
		var buf bytes.Buffer
		if err := agent.EncodeJSONString(&buf, s); err != nil {
			rt.Fatalf("EncodeJSONString(%q): %v", s, err)
		}
		raw := buf.String()
		if strings.ContainsAny(raw, "<>&\n\r\u2028\u2029") {
			rt.Fatalf("forbidden unescaped character in %s", raw)
		}
		lr, err := agent.NewLineReader(strings.NewReader(`{"v":`+raw+"}\n"), agent.DefaultBounds())
		if err != nil {
			rt.Fatal(err)
		}
		fields, _, err := lr.ReadObjectLine(context.Background(), "prop")
		if err != nil {
			rt.Fatalf("ReadObjectLine: %v", err)
		}
		if len(fields["v"]) == 0 {
			rt.Fatalf("missing decoded field v")
		}
	})
}

type blockingAgentNonCloser struct {
	unblock <-chan struct{}
}

func (r blockingAgentNonCloser) Read([]byte) (int, error) {
	<-r.unblock
	return 0, io.EOF
}

type zeroNilAgentReader struct {
	stop <-chan struct{}
}

func (r zeroNilAgentReader) Read([]byte) (int, error) {
	select {
	case <-r.stop:
		return 0, io.EOF
	default:
		return 0, nil
	}
}

type borrowedAgentReadCloser struct {
	unblock <-chan struct{}
	closed  bool
}

func (r *borrowedAgentReadCloser) Read([]byte) (int, error) {
	<-r.unblock
	return 0, io.EOF
}

func (r *borrowedAgentReadCloser) Close() error {
	r.closed = true
	return nil
}

func TestLineReaderAndServeNonClosingBorrowedAndNonCloserStreams(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	unblock := make(chan struct{})
	defer close(unblock)

	b := agent.DefaultBounds()
	b.IdleTimeout = 20 * time.Millisecond

	// 1. Caller-borrowed io.ReadCloser is NOT closed by Serve or LineReader on IdleTimeout!
	borrowed := &borrowedAgentReadCloser{unblock: unblock}
	sOpts := agent.DefaultServeOptions()
	sOpts.Bounds = b
	sErr := agent.Serve(ctx, borrowed, &bytes.Buffer{}, &testAgentServer{}, sOpts)
	if !errors.Is(sErr, agent.ErrLimitExceeded) {
		t.Fatalf("Serve(stalled borrowed ReadCloser) = %v, want ErrLimitExceeded", sErr)
	}
	if borrowed.closed {
		t.Fatal("Serve closed caller-borrowed io.ReadCloser")
	}

	// 2. Non-io.Closer blocking io.Reader honors both IdleTimeout and ctx cancellation without hanging!
	nonCloserLR, err := agent.NewLineReader(blockingAgentNonCloser{unblock: unblock}, b)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nonCloserLR.Close() }()
	if _, _, rErr := nonCloserLR.ReadObjectLine(ctx, "nc"); !errors.Is(rErr, agent.ErrLimitExceeded) {
		t.Fatalf("ReadObjectLine(non-Closer IdleTimeout) = %v, want ErrLimitExceeded", rErr)
	}

	cancelCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	longB := agent.DefaultBounds()
	longB.IdleTimeout = 5 * time.Second
	cancelLR, err := agent.NewLineReader(blockingAgentNonCloser{unblock: unblock}, longB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cancelLR.Close() }()
	if _, _, cErr := cancelLR.ReadObjectLine(cancelCtx, "nc"); !errors.Is(cErr, context.DeadlineExceeded) {
		t.Fatalf("ReadObjectLine(non-Closer ctx cancel) = %v, want context.DeadlineExceeded", cErr)
	}

	// 3. Blocking stream with IdleTimeout == 0 fails immediately with ErrLimitExceeded.
	zeroIdleB := agent.DefaultBounds()
	zeroIdleB.IdleTimeout = 0
	zeroIdleLR, err := agent.NewLineReader(blockingAgentNonCloser{unblock: unblock}, zeroIdleB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zeroIdleLR.Close() }()
	if _, _, zErr := zeroIdleLR.ReadObjectLine(ctx, "nc"); !errors.Is(zErr, agent.ErrLimitExceeded) {
		t.Fatalf("ReadObjectLine(blocking stream IdleTimeout=0) = %v, want ErrLimitExceeded", zErr)
	}

	// 4. ReadObjectLine after Close() (both before and after pump start) fails immediately with FailedError wrapping io.ErrClosedPipe without spawning or hanging!
	preClosedLR, err := agent.NewLineReader(blockingAgentNonCloser{unblock: unblock}, longB)
	if err != nil {
		t.Fatal(err)
	}
	if err := preClosedLR.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, pErr := preClosedLR.ReadObjectLine(ctx, "nc"); !errors.Is(pErr, agent.ErrAgentFailed) || !errors.Is(pErr, io.ErrClosedPipe) {
		t.Fatalf("ReadObjectLine(after unopened Close) = %v, want ErrAgentFailed wrapping io.ErrClosedPipe", pErr)
	}

	pR, pW := io.Pipe()
	defer func() { _ = pR.Close(); _ = pW.Close() }()
	startedPipe := make(chan struct{})
	var pipeWg sync.WaitGroup
	pipeWg.Add(1)
	go func() {
		close(startedPipe)
		defer pipeWg.Done()
		_, _ = pW.Write([]byte("{}\n"))
	}()
	<-startedPipe
	defer pipeWg.Wait()
	postClosedLR, err := agent.NewLineReader(pR, longB)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, rErr := postClosedLR.ReadObjectLine(ctx, "nc"); rErr != nil {
		t.Fatalf("first ReadObjectLine before Close: %v", rErr)
	}
	if err := postClosedLR.Close(); err != nil {
		t.Fatal(err)
	}
	startClosedRead := time.Now()
	if _, _, pErr := postClosedLR.ReadObjectLine(ctx, "nc"); !errors.Is(pErr, agent.ErrAgentFailed) || !errors.Is(pErr, io.ErrClosedPipe) || time.Since(startClosedRead) > time.Second {
		t.Fatalf("ReadObjectLine(after started Close) = %v in %v, want immediate ErrAgentFailed wrapping io.ErrClosedPipe", pErr, time.Since(startClosedRead))
	}

	// 5. Repeated (0, nil) empty reads do not reset IdleTimeout.
	stopZeroNil := make(chan struct{})
	defer close(stopZeroNil)
	zeroNilLR, err := agent.NewLineReader(zeroNilAgentReader{stop: stopZeroNil}, b)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zeroNilLR.Close() }()
	if _, _, znErr := zeroNilLR.ReadObjectLine(ctx, "nc"); !errors.Is(znErr, agent.ErrLimitExceeded) {
		t.Fatalf("ReadObjectLine(repeated (0,nil) empty reads) = %v, want ErrLimitExceeded", znErr)
	}
}
