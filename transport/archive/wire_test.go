package archive_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestEncodeReadDecodeArchiveArgumentsAndBounds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-archive-program",
		"REQ-remote-archive-packets",
		"REQ-remote-archive-arguments",
		"REQ-remote-archive-format-hint",
		"REQ-remote-archive-argument-bounds",
		"REQ-remote-archive-argument-read",
		"REQ-remote-archive-options",
		"REQ-remote-archive-list",
		"REQ-remote-archive-precedence",
	)

	ctx := context.Background()

	// 1. OutputHint injects `--format=tar.gz` BEFORE explicit `--format=zip` so explicit format wins!
	args, err := archive.EncodeArchiveArguments(archive.RemoteArchiveRequest{
		Treeish:            "main",
		Paths:              []string{"dir with space/file.txt"},
		Format:             "zip",
		OutputHint:         "release.tar.gz",
		Prefix:             opt.Of("rel/"),
		MTime:              "1700000000",
		CompressionLevel:   opt.Of(9),
		Verbose:            true,
		WorktreeAttributes: true,
	})
	if err != nil {
		t.Fatalf("EncodeArchiveArguments: %v", err)
	}
	wantArgs := []string{
		"--format=tar.gz",
		"--format=zip",
		"--prefix=rel/",
		"--mtime=1700000000",
		"-9",
		"-v",
		"--worktree-attributes",
		"main",
		"--",
		"dir with space/file.txt",
	}
	if !slices.Equal(args, wantArgs) {
		t.Fatalf("got args %v, want %v", args, wantArgs)
	}

	// Verify `.tar.gz` alone (no filename stem before `.`) injects NO format hint.
	noHintArgs, err := archive.EncodeArchiveArguments(archive.RemoteArchiveRequest{
		Treeish:    "main",
		OutputHint: ".tar.gz",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(noHintArgs, []string{"main"}) {
		t.Fatalf("unexpected hint from '.tar.gz': %v", noHintArgs)
	}

	// 2. WriteArchiveRequest + ReadArchiveArguments stops strictly at first `0000` without consuming trailing bytes!
	bounds := archive.DefaultWireBounds()
	var wire bytes.Buffer
	if err := archive.WriteArchiveRequest(ctx, &wire, args, bounds); err != nil {
		t.Fatalf("WriteArchiveRequest: %v", err)
	}
	trailingSentinel := "TRAILING_BYTES_AFTER_FLUSH"
	wire.WriteString(trailingSentinel)

	rd := bytes.NewReader(wire.Bytes())
	gotArgs, nRead, err := archive.ReadArchiveArguments(ctx, rd, bounds)
	if err != nil {
		t.Fatalf("ReadArchiveArguments: %v", err)
	}
	if !slices.Equal(gotArgs, args) {
		t.Fatalf("round-trip args=%v, want %v", gotArgs, args)
	}
	remBytes, _ := io.ReadAll(rd)
	if string(remBytes) != trailingSentinel {
		t.Fatalf("ReadArchiveArguments consumed bytes past flush (nRead=%d, rem=%q)", nRead, remBytes)
	}

	// 3. DecodeArchiveArguments resolves explicit format override (`zip`) and rejects forbidden remote/host flags!
	dec, err := archive.DecodeArchiveArguments(gotArgs)
	if err != nil {
		t.Fatalf("DecodeArchiveArguments: %v", err)
	}
	if dec.Format != "zip" || dec.Prefix != "rel/" || dec.CompressionLevel != 9 || !dec.Verbose || !dec.WorktreeAttributes || dec.Treeish != "main" || !slices.Equal(dec.Paths, []string{"dir with space/file.txt"}) {
		t.Fatalf("unexpected decoded args: %+v", dec)
	}

	for _, forbidden := range [][]string{
		{"--remote=https://evil.example/repo", "main"},
		{"--exec=/bin/sh", "main"},
		{"-o", "/etc/passwd", "main"},
		{"--output=/tmp/out.tar", "main"},
		{"--add-file=/etc/hosts", "main"},
		{"--add-virtual-file=a:b", "main"},
		{"--unknown-flag", "main"},
		{"--list", "extra-operand"},
	} {
		if _, dErr := archive.DecodeArchiveArguments(forbidden); !errors.Is(dErr, archive.ErrInvalidRemoteArchiveRequest) {
			t.Fatalf("expected ErrInvalidRemoteArchiveRequest for %v, got %v", forbidden, dErr)
		}
	}

	// 4. Reject `0004` empty data, `0001` delim, `0002` response-end, NUL byte, and >64 arguments as `transport.ErrProtocol`.
	for _, badWire := range []string{
		"00040000",
		"00010000",
		"00020000",
		"0010not-argument0000",
		"0010argument a\x00\n0000",
	} {
		if _, _, rErr := archive.ReadArchiveArguments(ctx, strings.NewReader(badWire), bounds); !errors.Is(rErr, transport.ErrProtocol) {
			t.Fatalf("expected transport.ErrProtocol for %q, got %v", badWire, rErr)
		}
	}

	args64 := make([]string, 64)
	for i := range 64 {
		args64[i] = "-v"
	}
	args64[63] = "main"
	var wire64 bytes.Buffer
	if err := archive.WriteArchiveRequest(ctx, &wire64, args64, bounds); err != nil {
		t.Fatalf("64 arguments must be admitted: %v", err)
	}
	if _, _, err := archive.ReadArchiveArguments(ctx, bytes.NewReader(wire64.Bytes()), bounds); err != nil {
		t.Fatalf("server must admit 64 wire arguments: %v", err)
	}

	args65 := append(slices.Clone(args64[:63]), "-v", "main")
	if err := archive.WriteArchiveRequest(ctx, &bytes.Buffer{}, args65, bounds); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol writing 65 arguments under 64 limit, got %v", err)
	}
}

func TestServeUploadArchiveClientHTTPAndAuthority(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-archive-client-inputs",
		"REQ-remote-archive-connect",
		"REQ-remote-archive-ack",
		"REQ-remote-archive-nack",
		"REQ-remote-archive-client-ack",
		"REQ-remote-archive-sideband",
		"REQ-remote-archive-terminal",
		"REQ-remote-archive-client-events",
		"REQ-remote-archive-server-inputs",
		"REQ-remote-archive-server-call",
		"REQ-remote-archive-approval",
		"REQ-remote-archive-view",
		"REQ-remote-archive-authority",
		"REQ-remote-archive-unavailable",
		"REQ-remote-archive-syntax",
		"REQ-remote-archive-generate",
		"REQ-remote-archive-readonly",
		"REQ-remote-archive-adapters",
		"REQ-remote-archive-success",
		"REQ-remote-archive-guarantee",
		"REQ-remote-archive-outcomes",
		"REQ-remote-archive-error-data",
		"REQ-remote-archive-live",
		"REQ-remote-archive-release",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	parentTree := mustBuildTree(t, store, []treeFileSpec{
		{path: "hello.txt", mode: object.ModeRegular, data: []byte("parent-hello\n")},
	})
	parentCm := mustBuildCommit(t, store, parentTree, nil, 1700000100, "parent\n")

	mainTree := mustBuildTree(t, store, []treeFileSpec{
		{path: "hello.txt", mode: object.ModeRegular, data: []byte("main-hello\n")},
		{path: "sub/nested.txt", mode: object.ModeRegular, data: []byte("sub-nested\n")},
	})
	mainCm := mustBuildCommit(t, store, mainTree, []object.Commit{parentCm}, 1700000200, "main\n")

	// Unreachable secret commit in the same object store!
	secretTree := mustBuildTree(t, store, []treeFileSpec{
		{path: "secret.txt", mode: object.ModeRegular, data: []byte("top-secret-data\n")},
	})
	secretCm := mustBuildCommit(t, store, secretTree, nil, 1700000300, "secret\n")

	refs := newMemRefStore()
	mainVal, _ := reference.NewDirect(mainCm.ID())
	secretVal, _ := reference.NewDirect(secretCm.ID())
	headSym, _ := reference.NewSymbolic(reference.MustNewName("refs/heads/main"))
	refs.Set("HEAD", headSym)
	refs.Set("refs/heads/main", mainVal)
	refs.Set("refs/secret/hidden", secretVal)

	hideSecret := transport.RefPredicateFunc(func(name reference.Name) bool {
		return strings.HasPrefix(name.String(), "refs/secret/")
	})

	srvOpts := archive.DefaultServeArchiveOptions()
	srvOpts.Format = object.SHA1
	srvOpts.Objects = store
	srvOpts.References = refs
	srvOpts.IsHidden = hideSecret
	srvOpts.Clock = fixedClock(1700000500)

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = store
	upOpts.References = refs
	upOpts.NativeAuthority = &transport.NativeUploadAuthority{
		AllReferences: refs,
		IsHidden:      hideSecret,
	}

	baseHandler := transport.ServiceHandlerFunc(func(sCtx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		if req.Service == transport.ServiceUploadPack {
			_, err := transport.ServeUploadPack(sCtx, transport.ServerExchange{
				Kind:            req.Kind,
				AdvertiseOnly:   req.AdvertiseOnly,
				Version:         opt.Of(req.Version),
				ExtraParameters: req.ExtraParameters,
				RepositoryPath:  req.RepositoryPath,
				Reader:          streams.Reader,
				Writer:          streams.Writer,
			}, upOpts)
			return err
		}
		return errors.New("unhandled service")
	})
	combinedHandler := archive.NewServiceHandler(srvOpts, baseHandler)

	// Stand up Smart HTTP server with v2 upload-pack discovery + upload-archive enabled!
	httpSrvOpts := transport.DefaultHTTPServerOptions()
	httpSrvOpts.Services = transport.ResolveHTTPServiceEnablement(
		transport.HTTPServiceConfigOption{Set: true, Enabled: true},
		transport.HTTPServiceConfigOption{},
		transport.HTTPServiceConfigOption{Set: true, Enabled: true},
		"",
	)
	httpSrvOpts.SmartHandler = combinedHandler

	ts := httptest.NewServer(transport.NewHTTPHandler(httpSrvOpts, nil))
	defer ts.Close()

	httpCarrier, err := transport.NewHTTPCarrierFromSettings(transport.DefaultHTTPClientSettings(), transport.HTTPCarrierOptions{})
	if err != nil {
		t.Fatal(err)
	}
	clientOpts := archive.DefaultClientOptions()
	clientOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "http", Carrier: httpCarrier})
	clientOpts.RemoteProgram = "/custom/git-upload-archive" // over HTTP, reported as IgnoredRemoteProgram!

	// 1. Remote `--list` over Smart HTTP v2 stateless-connect!
	listRes, err := archive.ListFormats(ctx, ts.URL, clientOpts)
	if err != nil {
		t.Fatalf("ListFormats over HTTP v2: %v", err)
	}
	if !slices.Equal(listRes.Formats, []string{"tar", "tgz", "tar.gz", "zip"}) {
		t.Fatalf("unexpected remote formats: %v", listRes.Formats)
	}
	if listRes.IgnoredRemoteProgram != "/custom/git-upload-archive" {
		t.Fatalf("expected IgnoredRemoteProgram to be recorded over HTTP, got %q", listRes.IgnoredRemoteProgram)
	}

	// 2. Remote archive of `main` with `-v` progress over Smart HTTP v2!
	var tarOut bytes.Buffer
	var progressMsgs []string
	var mu sync.Mutex
	clientOpts.Output = &tarOut
	clientOpts.Events = transport.EventSinkFunc(func(ev transport.Event) {
		if ev.Kind == transport.EventProgress {
			mu.Lock()
			progressMsgs = append(progressMsgs, string(ev.Message))
			mu.Unlock()
		}
	})
	archRes, err := archive.Fetch(ctx, ts.URL, clientOpts, archive.RemoteArchiveRequest{
		Treeish: "main",
		Format:  "tar",
		Prefix:  opt.Of("app/"),
		Verbose: true,
	})
	if err != nil {
		t.Fatalf("Archive(main) over HTTP v2: %v", err)
	}
	if archRes.BytesWritten == 0 || int64(tarOut.Len()) != archRes.BytesWritten {
		t.Fatalf("unexpected BytesWritten=%d len=%d", archRes.BytesWritten, tarOut.Len())
	}
	if len(progressMsgs) == 0 {
		t.Fatalf("expected sideband band-2 verbose progress events")
	}

	// Verify `main:sub` resolves subpath tree-only archive!
	var subOut bytes.Buffer
	clientOpts.Output = &subOut
	if _, err := archive.Fetch(ctx, ts.URL, clientOpts, archive.RemoteArchiveRequest{
		Treeish: "main:sub",
		Format:  "tar",
	}); err != nil {
		t.Fatalf("Archive(main:sub): %v", err)
	}
	subRd := tar.NewReader(bytes.NewReader(subOut.Bytes()))
	subHdr, err := subRd.Next()
	if err != nil || subHdr.Name != "nested.txt" {
		t.Fatalf("expected nested.txt at root of main:sub archive, got hdr=%+v err=%v", subHdr, err)
	}

	// 3. Under default `ArchiveSyntaxRefOrRefPath` (`allowUnreachable=false`), `main^` and raw OIDs fail!
	clientOpts.Output = &bytes.Buffer{}
	if _, err := archive.Fetch(ctx, ts.URL, clientOpts, archive.RemoteArchiveRequest{
		Treeish: "main^",
	}); !errors.Is(err, archive.ErrRemoteArchiveFailed) {
		t.Fatalf("expected ErrRemoteArchiveFailed for main^ under ref-only syntax, got %v", err)
	}

	// 4. Direct server checks: absent ref vs hidden/outside-view ref produce IDENTICAL client-visible band-3 message (`REQ-remote-archive-unavailable`)!
	runDirectServer := func(opts archive.ServeArchiveOptions, reqArgs ...string) ([]byte, archive.ServiceRecord, error) {
		var reqWire, respWire bytes.Buffer
		_ = archive.WriteArchiveRequest(ctx, &reqWire, reqArgs, archive.DefaultWireBounds())
		rec, sErr := archive.ServeUploadArchive(ctx, transport.ServerExchange{
			Kind:   transport.ConversationStream,
			Reader: &reqWire,
			Writer: &respWire,
		}, opts)
		return respWire.Bytes(), rec, sErr
	}

	wireAbsent, _, errAbsent := runDirectServer(srvOpts, "refs/heads/does-not-exist")
	wireHidden, _, errHidden := runDirectServer(srvOpts, "refs/secret/hidden")
	if !errors.Is(errAbsent, transport.ErrOutsideView) || !errors.Is(errHidden, transport.ErrOutsideView) {
		t.Fatalf("expected ErrOutsideView on server, got absent=%v hidden=%v", errAbsent, errHidden)
	}
	if !bytes.Equal(wireAbsent, wireHidden) {
		t.Fatalf("oracle leak! absent wire %q != hidden wire %q", wireAbsent, wireHidden)
	}

	// 5. With `ArchiveSyntaxRevisionExpression` + `IDPolicyWithinView`, reachable `main^` succeeds while unreachable `secretCm.ID()` is denied with the same unavailable wire reply as an absent OID!
	exprSrvOpts := srvOpts
	exprSrvOpts.SyntaxPolicy = archive.SyntaxRevisionExpression
	exprSrvOpts.IDPolicy = transport.IDPolicyWithinView
	_, parentRec, errParent := runDirectServer(exprSrvOpts, parentCm.ID().String())
	if errParent != nil || parentRec.ResolvedCommitID != parentCm.ID() {
		t.Fatalf("expected reachable parent commit ID to succeed under expression syntax, got err=%v rec=%+v", errParent, parentRec)
	}
	missingID := hashBlobID(object.SHA1, []byte("never-stored"))
	wireUnreachID, _, errUnreachID := runDirectServer(exprSrvOpts, secretCm.ID().String())
	wireMissingID, _, errMissingID := runDirectServer(exprSrvOpts, missingID.String())
	if !errors.Is(errUnreachID, transport.ErrOutsideView) || !errors.Is(errMissingID, object.ErrNotFound) {
		t.Fatalf("expected ErrOutsideView vs ErrNotFound on server, got %v vs %v", errUnreachID, errMissingID)
	}
	if !bytes.Equal(wireUnreachID, wireMissingID) {
		t.Fatalf("oracle leak on raw IDs! unreachable %q != missing %q", wireUnreachID, wireMissingID)
	}

	// 6. With `IDPolicyAnythingInStore` (`uploadarchive.allowUnreachable=true`), `secretCm.ID()` succeeds!
	anyStoreOpts := exprSrvOpts
	anyStoreOpts.IDPolicy = transport.IDPolicyAnythingInStore
	_, secretRec, errSecretOK := runDirectServer(anyStoreOpts, secretCm.ID().String())
	if errSecretOK != nil || secretRec.ResolvedCommitID != secretCm.ID() {
		t.Fatalf("expected secretCm.ID() to succeed under IDPolicyAnythingInStore, got %v", errSecretOK)
	}

	// 7. RequestApprover denial & NACK startup failure (`REQ-remote-archive-approval`, `REQ-remote-archive-nack`).
	denyOpts := srvOpts
	denyOpts.Approver = archive.RequestApproverFunc(func(_ context.Context, _ archive.ApprovalRequest) (transport.UploadApprovalDecision, error) {
		return transport.UploadApprovalDecision{Approved: false, Reason: "quota exceeded"}, nil
	})
	_, _, errDenied := runDirectServer(denyOpts, "main")
	if !errors.Is(errDenied, transport.ErrRequestDenied) {
		t.Fatalf("expected ErrRequestDenied, got %v", errDenied)
	}

	nackOpts := srvOpts
	nackOpts.StartRefusalReason = "unable to spawn subprocess"
	nackWire, _, errNack := runDirectServer(nackOpts, "main")
	if !errors.Is(errNack, archive.ErrRemoteArchiveFailed) {
		t.Fatalf("expected ErrRemoteArchiveFailed on NACK start refusal, got %v", errNack)
	}
	if !strings.Contains(string(nackWire), "NACK unable to spawn subprocess") || strings.Contains(string(nackWire), "ACK\n") {
		t.Fatalf("unexpected NACK wire output: %q", nackWire)
	}

	// 8. Ref-only syntax admits valid refnames containing `@` or `{` (reporting OutsideViewError when absent rather than syntax error),
	//    and expression syntax retains Commit metadata on revision operators containing `:` (`HEAD^{/fix: bug}`).
	wireAtRef, _, errAtRef := runDirectServer(srvOpts, "refs/heads/release@2026")
	wireBraceRef, _, errBraceRef := runDirectServer(srvOpts, "refs/tags/build{1}")
	if !errors.Is(errAtRef, transport.ErrOutsideView) || !errors.Is(errBraceRef, transport.ErrOutsideView) {
		t.Fatalf("expected ErrOutsideView for valid @/{ refnames, got %v / %v", errAtRef, errBraceRef)
	}
	if !bytes.Equal(wireAtRef, wireAbsent) || !bytes.Equal(wireBraceRef, wireAbsent) {
		t.Fatalf("indistinguishability broken for @/{ refnames")
	}

	colonExprOpts := exprSrvOpts
	colonExprOpts.ExpressionResolver = archive.ExpressionResolverFunc(func(_ context.Context, expr string, _ *transport.ServedView, objs object.Reader) (archive.ExpressionResult, error) {
		if expr == "main^{/fix: bug}" {
			obj, oErr := objs.Object(ctx, parentCm.ID())
			return archive.ExpressionResult{Object: obj, RefName: "refs/heads/main"}, oErr
		}
		return archive.ExpressionResult{}, &object.MissingObjectError{}
	})
	_, colonRec, errColon := runDirectServer(colonExprOpts, "main^{/fix: bug}")
	if errColon != nil || colonRec.ResolvedCommitID != parentCm.ID() {
		t.Fatalf("expected Commit metadata preserved on main^{/fix: bug}, got rec=%+v err=%v", colonRec, errColon)
	}

	// 9. MaxOutputBytes refusal over NewServiceHandler HTTP does NOT wrap ErrStorageFailure and delivers band-3 error cleanly; CloseOutput closes owned writer.
	tinyOpts := srvOpts
	tinyOpts.Bounds.MaxOutputBytes = 16
	tinyHTTP := httpSrvOpts
	tinyHTTP.SmartHandler = archive.NewServiceHandler(tinyOpts, baseHandler)
	tinyTS := httptest.NewServer(transport.NewHTTPHandler(tinyHTTP, nil))
	defer tinyTS.Close()

	cw := &trackingWriteCloser{}
	closeOpts := clientOpts
	closeOpts.Output = cw
	closeOpts.CloseOutput = true
	_, tinyErr := archive.Fetch(ctx, tinyTS.URL, closeOpts, archive.RemoteArchiveRequest{Treeish: "main"})
	if !errors.Is(tinyErr, archive.ErrRemoteArchiveFailed) {
		t.Fatalf("expected ErrRemoteArchiveFailed on MaxOutputBytes band-3 error over HTTP, got %v", tinyErr)
	}
	if !cw.closed {
		t.Fatalf("expected CloseOutput=true to close Output io.WriteCloser")
	}
}

type trackingWriteCloser struct {
	bytes.Buffer
	closed bool
}

func (w *trackingWriteCloser) Close() error {
	w.closed = true
	return nil
}

type plainArchiveObjReader struct {
	inner object.Reader
}

func (r plainArchiveObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.inner.Object(ctx, id)
}

type plainArchiveRefReader struct {
	inner transport.ReferenceSource
}

func (r plainArchiveRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return r.inner.Lookup(ctx, name)
}

func (r plainArchiveRefReader) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return r.inner.Each(ctx, prefix, fn)
}

type unwrappedObjReader struct {
	inner object.Reader
}

func (u unwrappedObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return u.inner.Object(ctx, id)
}

func (u unwrappedObjReader) UnwrapDecorator() any { return u.inner }

type unwrappedRefReader struct {
	inner transport.ReferenceSource
}

func (u unwrappedRefReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return u.inner.Lookup(ctx, name)
}

func (u unwrappedRefReader) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return u.inner.Each(ctx, prefix, fn)
}

func (u unwrappedRefReader) UnwrapDecorator() any { return u.inner }

func TestInMemoryCarrierUploadArchiveAndFormatInference(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-memory-dialer",
		"REQ-remote-archive-connect",
		"REQ-remote-archive-adapters",
		"REQ-remote-archive-server-inputs",
	)

	ctx := context.Background()
	for _, fmtSpec := range []object.Format{object.SHA1, object.SHA256} {
		store := newMemObjectStore(fmtSpec)
		tr := mustBuildTree(t, store, []treeFileSpec{
			{path: "hello.txt", mode: object.ModeRegular, data: []byte("inmem archive\n")},
		})
		cm := mustBuildCommit(t, store, tr, nil, 1700000100, "init\n")

		sv, err := transport.NewServedView(fmtSpec, transport.ServedRef{
			Name: reference.MustNewName("refs/heads/main"),
			ID:   cm.ID(),
		})
		if err != nil {
			t.Fatal(err)
		}

		var serverEvents int
		var clientEvents int
		uaOpts := archive.DefaultServeArchiveOptions()
		uaOpts.Format = object.FormatUnset
		uaOpts.Objects = unwrappedObjReader{inner: store}
		uaOpts.References = unwrappedRefReader{inner: sv}
		uaOpts.Events = transport.EventSinkFunc(func(transport.Event) { serverEvents++ })

		for _, mode := range []transport.ConversationKind{transport.ConversationStream, transport.ConversationStateless} {
			serverEvents = 0
			clientEvents = 0
			memOpts := transport.DefaultInMemoryDialerOptions()
			memOpts.Mode = mode
			memOpts.UploadArchive = archive.NewServiceHandler(uaOpts, nil)
			carrier := transport.NewInMemoryCarrier(memOpts)

			var outBuf bytes.Buffer
			cOpts := archive.DefaultClientOptions()
			cOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "file", Carrier: carrier})
			cOpts.SchemePolicy = transport.AllowSchemes("file")
			cOpts.Output = &outBuf
			cOpts.Events = transport.EventSinkFunc(func(transport.Event) { clientEvents++ })

			res, aErr := archive.Fetch(ctx, "/virtual/repo.git", cOpts, archive.RemoteArchiveRequest{
				Treeish: "refs/heads/main",
				Verbose: true,
			})
			if aErr != nil || res.BytesWritten == 0 || outBuf.Len() == 0 {
				t.Fatalf("[%s %s] InMemoryCarrier UploadArchive = (%+v, %v), len=%d", fmtSpec, mode, res, aErr, outBuf.Len())
			}
			if serverEvents == 0 || clientEvents == 0 {
				t.Fatalf("[%s %s] expected both serverEvents (%d) and clientEvents (%d) > 0 without clobbering uaOpts.Events", fmtSpec, mode, serverEvents, clientEvents)
			}

			// Typed-nil EventSinkFunc(nil) on client must not silence server uaOpts.Events!
			serverEvents = 0
			cOptsNilEv := cOpts
			var nilOut bytes.Buffer
			cOptsNilEv.Output = &nilOut
			cOptsNilEv.Events = transport.EventSinkFunc(nil)
			if _, nErr := archive.Fetch(ctx, "/virtual/repo.git", cOptsNilEv, archive.RemoteArchiveRequest{Treeish: "refs/heads/main", Verbose: true}); nErr != nil || serverEvents == 0 {
				t.Fatalf("[%s %s] typed-nil client EventSinkFunc silenced server Events: err=%v serverEvents=%d", fmtSpec, mode, nErr, serverEvents)
			}
		}

		// ServeUploadArchive preflight format-mismatch precedence (`REQ-remote-archive-precedence`).
		otherFmt := object.SHA256
		if fmtSpec == object.SHA256 {
			otherFmt = object.SHA1
		}
		otherSV, _ := transport.NewServedView(otherFmt)
		cancelledCtx, cancel := context.WithCancel(ctx)
		cancel()
		misUA := uaOpts
		misUA.References = unwrappedRefReader{inner: otherSV}
		if _, mErr := archive.ServeUploadArchive(cancelledCtx, transport.ServerExchange{}, misUA); !errors.Is(mErr, object.ErrFormatMismatch) {
			t.Fatalf("[%s] Objects vs References mismatch (FormatUnset) = %v, want ErrFormatMismatch", fmtSpec, mErr)
		}
		misInvalidFmt := misUA
		misInvalidFmt.Format = object.Format(99)
		if _, mErr := archive.ServeUploadArchive(cancelledCtx, transport.ServerExchange{}, misInvalidFmt); !errors.Is(mErr, object.ErrFormatMismatch) {
			t.Fatalf("[%s] Objects vs References mismatch with Format(99) = %v, want ErrFormatMismatch first", fmtSpec, mErr)
		}
		plainUA := uaOpts
		plainUA.Objects = plainArchiveObjReader{inner: store}
		plainUA.References = plainArchiveRefReader{inner: sv}
		if _, pErr := archive.ServeUploadArchive(cancelledCtx, transport.ServerExchange{}, plainUA); !errors.Is(pErr, transport.ErrInvalidServingPolicy) {
			t.Fatalf("[%s] uninferable FormatUnset = %v, want ErrInvalidServingPolicy", fmtSpec, pErr)
		}

		badZipTZ := uaOpts
		badZipTZ.ZipTimezoneOffsetMinutes = object.MaxOffsetMinutes + 1
		if _, zErr := archive.ServeUploadArchive(ctx, transport.ServerExchange{}, badZipTZ); !errors.Is(zErr, transport.ErrInvalidServingPolicy) {
			t.Fatalf("[%s] invalid ZipTimezoneOffsetMinutes = %v, want ErrInvalidServingPolicy", fmtSpec, zErr)
		}
		badPlaceholder := uaOpts
		badPlaceholder.MaxPlaceholderBytes = -1
		if _, phErr := archive.ServeUploadArchive(ctx, transport.ServerExchange{}, badPlaceholder); !errors.Is(phErr, transport.ErrInvalidServingPolicy) {
			t.Fatalf("[%s] negative MaxPlaceholderBytes = %v, want ErrInvalidServingPolicy", fmtSpec, phErr)
		}
		badExpanded := uaOpts
		badExpanded.MaxExpandedBytes = -1
		if _, exErr := archive.ServeUploadArchive(ctx, transport.ServerExchange{}, badExpanded); !errors.Is(exErr, transport.ErrInvalidServingPolicy) {
			t.Fatalf("[%s] negative MaxExpandedBytes = %v, want ErrInvalidServingPolicy", fmtSpec, exErr)
		}

		// Missing or typed-nil UploadArchive fails with ErrCarrierFailure.
		noUA := transport.DefaultInMemoryDialerOptions()
		noUA.UploadArchive = transport.ServiceHandlerFunc(nil)
		var sink bytes.Buffer
		failClient := archive.DefaultClientOptions()
		failClient.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "file", Carrier: transport.NewInMemoryCarrier(noUA)})
		failClient.SchemePolicy = transport.AllowSchemes("file")
		failClient.Output = &sink
		if _, fErr := archive.Fetch(ctx, "/virtual/repo.git", failClient, archive.RemoteArchiveRequest{Treeish: "refs/heads/main"}); !errors.Is(fErr, transport.ErrCarrierFailure) {
			t.Fatalf("[%s] typed-nil UploadArchive = %v, want ErrCarrierFailure", fmtSpec, fErr)
		}
	}
}
