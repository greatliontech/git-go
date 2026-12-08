//go:build gitgo_oracle

package transport_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func initTransportOracleRepo(t *testing.T, ctx context.Context, h *testoracle.Harness, hashFormat string) (repoDir, headOID, tagOID string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "repo-"+hashFormat)
	h.Run(ctx, "", "init", "--object-format="+hashFormat, "--initial-branch=main", repoDir)

	filePath := filepath.Join(repoDir, "README.md")
	if err := os.WriteFile(filePath, []byte("hello from transport oracle\n"), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	h.Run(ctx, repoDir, "add", "README.md")
	h.Run(ctx, repoDir, "commit", "-m", "initial commit")
	h.Run(ctx, repoDir, "tag", "-a", "-m", "release v1.0.0", "v1.0.0")
	h.Run(ctx, repoDir, "config", "uploadpack.allowRefInWant", "true")

	headOID = h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	tagOID = h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/tags/v1.0.0")
	return repoDir, headOID, tagOID
}

func runNativeHTTPBackendCGI(ctx context.Context, h *testoracle.Harness, projectRoot string, w http.ResponseWriter, r *http.Request) {
	bodyBytes, _ := io.ReadAll(r.Body)
	env := map[string]string{
		"GIT_PROJECT_ROOT":    projectRoot,
		"GIT_HTTP_EXPORT_ALL": "1",
		"REQUEST_METHOD":      r.Method,
		"PATH_INFO":           r.URL.Path,
		"QUERY_STRING":        r.URL.RawQuery,
		"CONTENT_TYPE":        r.Header.Get("Content-Type"),
		"CONTENT_LENGTH":      strconv.Itoa(len(bodyBytes)),
		"SERVER_PROTOCOL":     r.Proto,
	}
	if gp := r.Header.Get("Git-Protocol"); gp != "" {
		env["HTTP_GIT_PROTOCOL"] = gp
	}
	rawCGI := h.RunWith(ctx, testoracle.RunRequest{
		Args:     []string{"http-backend"},
		ExtraEnv: env,
		Stdin:    bodyBytes,
	})
	sep := []byte("\r\n\r\n")
	idx := bytes.Index(rawCGI, sep)
	if idx < 0 {
		sep = []byte("\n\n")
		idx = bytes.Index(rawCGI, sep)
	}
	status := http.StatusOK
	hdrPart := rawCGI
	var bodyPart []byte
	if idx >= 0 {
		hdrPart = rawCGI[:idx]
		bodyPart = rawCGI[idx+len(sep):]
	}
	for line := range strings.SplitSeq(string(hdrPart), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if strings.EqualFold(k, "Status") {
			codeStr, _, _ := strings.Cut(v, " ")
			if code, err := strconv.Atoi(codeStr); err == nil {
				status = code
			}
			continue
		}
		w.Header().Add(k, v)
	}
	w.WriteHeader(status)
	_, _ = w.Write(bodyPart)
}

func TestOracleProtocolV0AndV2InteroperationWithNativeUploadPackAndReceivePack(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-codec-seam",
		"REQ-protocol-versions",
		"REQ-protocol-advertisement",
		"REQ-protocol-wants",
		"REQ-protocol-v1-pack",
		"REQ-protocol-v2-advertisement",
		"REQ-protocol-v2-request",
		"REQ-protocol-v2-ls-args",
		"REQ-protocol-v2-ls-reply",
		"REQ-protocol-v2-fetch-args",
		"REQ-protocol-v2-fetch-section-read",
		"REQ-protocol-v2-pack",
		"REQ-protocol-push-commands",
		"REQ-protocol-report",
		"REQ-protocol-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	lim := transport.DefaultWireLimits()

	for _, tc := range []struct {
		name string
		fmt  object.Format
	}{
		{name: "sha1", fmt: object.SHA1},
		{name: "sha256", fmt: object.SHA256},
	} {
		repoDir, headHex, tagHex := initTransportOracleRepo(t, ctx, h, tc.name)
		headID, _ := object.ParseID(tc.fmt, headHex)
		tagID, _ := object.ParseID(tc.fmt, tagHex)

		// 1. V0 upload-pack --advertise-refs + --stateless-rpc fetch verified with git index-pack!
		v0AdvBytes := h.RunWith(ctx, testoracle.RunRequest{
			Args: []string{"upload-pack", "--advertise-refs", repoDir},
		})
		v0Rd, err := transport.NewProtocolReader(bytes.NewReader(v0AdvBytes), transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", lim)
		if err != nil {
			t.Fatalf("[%s] NewProtocolReader: %v", tc.name, err)
		}
		v0Adv, err := transport.ReadV0Advertisement(ctx, v0Rd, transport.ServiceUploadPack, transport.ProtocolV0, tc.fmt, lim)
		if err != nil {
			t.Fatalf("[%s] ReadV0Advertisement: %v", tc.name, err)
		}
		if len(v0Adv.Refs) < 3 || v0Adv.Refs[0].ID != headID {
			t.Fatalf("[%s] v0 advertisement refs mismatch: %+v", tc.name, v0Adv.Refs)
		}

		var v0Req bytes.Buffer
		v0Wr, _ := transport.NewProtocolWriter(&v0Req, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "fetch", lim)
		if err := transport.WriteV0FetchRequest(ctx, v0Wr, transport.V0FetchRequest{
			Format: tc.fmt,
			Wants:  []object.ID{headID, tagID},
			Features: transport.V0FetchFeatures{
				SideBand64k: true,
				OFSDelta:    true,
			},
		}, v0Adv.Capabilities, transport.ConversationStateless, transport.ProtocolV0, lim); err != nil {
			t.Fatalf("[%s] WriteV0FetchRequest: %v", tc.name, err)
		}
		if err := transport.WriteHaveBatch(ctx, v0Wr, tc.fmt, transport.HaveBatch{Done: true}, transport.ProtocolV0, lim); err != nil {
			t.Fatalf("[%s] WriteHaveBatch: %v", tc.name, err)
		}

		v0ReplyBytes := h.RunWith(ctx, testoracle.RunRequest{
			Args:  []string{"upload-pack", "--stateless-rpc", repoDir},
			Stdin: v0Req.Bytes(),
		})
		v0ReplyRd, _ := transport.NewProtocolReader(bytes.NewReader(v0ReplyBytes), transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "ack", lim)
		ack, err := transport.ReadAckPacket(ctx, v0ReplyRd, tc.fmt, transport.AckModeSingle, transport.ProtocolV0, lim)
		if err != nil || ack.Kind != transport.AckNAK {
			t.Fatalf("[%s] expected NAK before pack, got (%+v, %v)", tc.name, ack, err)
		}
		ps, err := transport.ReadV0PackStream(ctx, v0ReplyRd, nil, pktline.Sideband64k, nil, transport.ProtocolV0, lim, nil)
		if err != nil {
			t.Fatalf("[%s] ReadV0PackStream: %v", tc.name, err)
		}
		packBytes, err := io.ReadAll(ps)
		if err != nil {
			t.Fatalf("[%s] read v0 pack bytes: %v", tc.name, err)
		}
		if err := ps.VerifyComplete(); err != nil {
			t.Fatalf("[%s] ps.VerifyComplete: %v", tc.name, err)
		}
		verifyDir := filepath.Join(t.TempDir(), "verify-v0-"+tc.name)
		h.Run(ctx, "", "init", "--bare", "--object-format="+tc.name, verifyDir)
		h.RunStdin(ctx, verifyDir, packBytes, "index-pack", "--stdin", "--strict")

		// 2. V2 upload-pack --advertise-refs + stateless ls-refs + fetch with swapped wanted-refs + deepen!
		v2Env := map[string]string{"GIT_PROTOCOL": "version=2"}
		v2AdvBytes := h.RunWith(ctx, testoracle.RunRequest{
			Args:     []string{"upload-pack", "--advertise-refs", repoDir},
			ExtraEnv: v2Env,
		})
		v2Rd, _ := transport.NewProtocolReader(bytes.NewReader(v2AdvBytes), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
		v2Adv, err := transport.ReadV2Advertisement(ctx, v2Rd, transport.ServiceUploadPack, tc.fmt, lim)
		if err != nil {
			t.Fatalf("[%s] ReadV2Advertisement: %v", tc.name, err)
		}

		lsRawArgs, err := transport.EncodeV2LsRefsArgs(transport.V2LsRefsArgs{
			Symrefs:     true,
			Peel:        true,
			RefPrefixes: []string{"HEAD", "refs/"},
		}, v2Adv.Capabilities)
		if err != nil {
			t.Fatalf("[%s] EncodeV2LsRefsArgs: %v", tc.name, err)
		}
		var lsCmd bytes.Buffer
		lsWr, _ := transport.NewProtocolWriter(&lsCmd, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls-refs", lim)
		if err := transport.WriteV2CommandRequest(ctx, lsWr, transport.V2CommandRequest{
			Command: "ls-refs",
			Format:  tc.fmt,
			Args:    lsRawArgs,
		}, v2Adv.Capabilities, lim); err != nil {
			t.Fatalf("[%s] WriteV2CommandRequest(ls-refs): %v", tc.name, err)
		}
		lsReplyBytes := h.RunWith(ctx, testoracle.RunRequest{
			Args:     []string{"upload-pack", "--stateless-rpc", repoDir},
			ExtraEnv: v2Env,
			Stdin:    lsCmd.Bytes(),
		})
		lsReplyRd, _ := transport.NewProtocolReader(bytes.NewReader(lsReplyBytes), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls-refs", lim)
		lsRecs, err := transport.ReadV2LsRefsReply(ctx, lsReplyRd, tc.fmt, false, lim)
		if err != nil || len(lsRecs) < 3 {
			t.Fatalf("[%s] ReadV2LsRefsReply = (%+v, %v)", tc.name, lsRecs, err)
		}

		fetchArgs := transport.V2FetchArgs{
			WantRefs: []reference.Name{reference.MustNewName("refs/heads/main")},
			Done:     true,
			Depth:    transport.DepthSpec{Deepen: 1},
		}
		fetchRawArgs, err := transport.EncodeV2FetchArgs(tc.fmt, fetchArgs, v2Adv.Capabilities)
		if err != nil {
			t.Fatalf("[%s] EncodeV2FetchArgs: %v", tc.name, err)
		}
		var fetchCmd bytes.Buffer
		fWr, _ := transport.NewProtocolWriter(&fetchCmd, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
		if err := transport.WriteV2CommandRequest(ctx, fWr, transport.V2CommandRequest{
			Command: "fetch",
			Format:  tc.fmt,
			Args:    fetchRawArgs,
		}, v2Adv.Capabilities, lim); err != nil {
			t.Fatalf("[%s] WriteV2CommandRequest(fetch): %v", tc.name, err)
		}
		fetchReplyBytes := h.RunWith(ctx, testoracle.RunRequest{
			Args:     []string{"upload-pack", "--stateless-rpc", repoDir},
			ExtraEnv: v2Env,
			Stdin:    fetchCmd.Bytes(),
		})
		fReplyRd, _ := transport.NewProtocolReader(bytes.NewReader(fetchReplyBytes), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
		fResp, err := transport.ReadV2FetchResponse(ctx, fReplyRd, tc.fmt, fetchArgs, nil, lim, nil)
		if err != nil || !fResp.HasWantedRefs || !fResp.HasShallowInfo || !fResp.HasPackfile() {
			t.Fatalf("[%s] ReadV2FetchResponse(native want-ref+deepen) = (%+v, %v)", tc.name, fResp, err)
		}
		v2PackBytes, err := io.ReadAll(fResp.Pack)
		if err != nil || len(v2PackBytes) == 0 {
			t.Fatalf("[%s] read v2 pack bytes: err=%v len=%d", tc.name, err, len(v2PackBytes))
		}
		if err := fResp.Pack.VerifyComplete(); err != nil {
			t.Fatalf("[%s] v2 Pack.VerifyComplete: %v", tc.name, err)
		}

		// 3. Receive-pack stateless push into a bare native repo + ReadPushReport!
		bareTarget := filepath.Join(t.TempDir(), "target-"+tc.name+".git")
		h.Run(ctx, "", "init", "--bare", "--object-format="+tc.name, bareTarget)

		rpAdvBytes := h.RunWith(ctx, testoracle.RunRequest{
			Args: []string{"receive-pack", "--advertise-refs", bareTarget},
		})
		rpAdvRd, _ := transport.NewProtocolReader(bytes.NewReader(rpAdvBytes), transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "adv", lim)
		rpAdv, err := transport.ReadV0Advertisement(ctx, rpAdvRd, transport.ServiceReceivePack, transport.ProtocolV0, tc.fmt, lim)
		if err != nil {
			t.Fatalf("[%s] receive-pack ReadV0Advertisement: %v", tc.name, err)
		}

		nullID, _ := tc.fmt.NullID()
		var pushIn bytes.Buffer
		rpWr, _ := transport.NewProtocolWriter(&pushIn, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "push", lim)
		if err := transport.WritePushRequest(ctx, rpWr, transport.PushRequest{
			Format: tc.fmt,
			Commands: []transport.PushCommand{
				{Old: nullID, New: headID, Ref: reference.MustNewName("refs/heads/main")},
			},
			Features: transport.PushFeatures{
				ReportStatus: true,
				SideBand64k:  true,
			},
		}, rpAdv.Capabilities, nil, transport.ProtocolV0, lim); err != nil {
			t.Fatalf("[%s] WritePushRequest: %v", tc.name, err)
		}
		pushIn.Write(packBytes)

		rpOutBytes := h.RunWith(ctx, testoracle.RunRequest{
			Args:  []string{"receive-pack", "--stateless-rpc", bareTarget},
			Stdin: pushIn.Bytes(),
		})
		rpOutRd, _ := transport.NewProtocolReader(bytes.NewReader(rpOutBytes), transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "report", lim)
		pushRep, err := transport.ReadPushReport(ctx, rpOutRd, tc.fmt, false, true, nil, transport.ProtocolV0, lim)
		if err != nil || pushRep.UnpackStatus != "ok" || len(pushRep.Commands) != 1 || !pushRep.Commands[0].OK {
			t.Fatalf("[%s] ReadPushReport = (%+v, %v)", tc.name, pushRep, err)
		}
		gotBareTip := h.RunTrimmed(ctx, bareTarget, "rev-parse", "refs/heads/main")
		if gotBareTip != headHex {
			t.Fatalf("[%s] pushed tip = %q, want %q", tc.name, gotBareTip, headHex)
		}
	}
}

func TestOracleHTTPBackendAndServeGitTCPInteroperation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-http-discovery",
		"REQ-carrier-http-prelude",
		"REQ-carrier-http-v2-open",
		"REQ-carrier-http-post",
		"REQ-carrier-http-adapter",
		"REQ-carrier-http-static-routes",
		"REQ-carrier-git-tcp",
		"REQ-carrier-git-request",
		"REQ-carrier-git-adapter",
		"REQ-carrier-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	repoDir, headHex, _ := initTransportOracleRepo(t, ctx, h, "sha1")
	gitDir := filepath.Join(repoDir, ".git")

	// 1. HTTPCarrier (Smart v2 + Forced Static) <-> native `git http-backend` CGI!
	cgiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runNativeHTTPBackendCGI(r.Context(), h, repoDir, w, r)
	}))
	defer cgiSrv.Close()

	httpCarrier := transport.NewHTTPCarrier(cgiSrv.Client(), transport.DefaultHTTPCarrierOptions())
	conv, err := httpCarrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress(cgiSrv.URL + "/.git"),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
		URLPolicy:      urlpolicy.AllowAll(),
		SchemePolicy:   transport.AllowAllSchemes(),
	})
	if err != nil {
		t.Fatalf("HTTPCarrier.Open against native git http-backend: %v", err)
	}
	defer func() { _ = conv.Close() }()

	lim := transport.DefaultWireLimits()
	advRd, _ := transport.NewProtocolReader(conv.Advertisement(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
	v2Adv, err := transport.ReadV2Advertisement(ctx, advRd, transport.ServiceUploadPack, object.SHA1, lim)
	if err != nil {
		t.Fatalf("ReadV2Advertisement from native http-backend: %v", err)
	}
	lsRaw, _ := transport.EncodeV2LsRefsArgs(transport.V2LsRefsArgs{RefPrefixes: []string{"refs/heads/main"}}, v2Adv.Capabilities)
	var lsReq bytes.Buffer
	lsWr, _ := transport.NewProtocolWriter(&lsReq, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls-refs", lim)
	_ = transport.WriteV2CommandRequest(ctx, lsWr, transport.V2CommandRequest{Command: "ls-refs", Format: object.SHA1, Args: lsRaw}, v2Adv.Capabilities, lim)

	rc, err := conv.Round(ctx, transport.NewBytesRoundRequest("ls-refs", lsReq.Bytes(), false))
	if err != nil {
		t.Fatalf("conv.Round(ls-refs) against native http-backend: %v", err)
	}
	lsRd, _ := transport.NewProtocolReader(rc, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls-refs", lim)
	recs, err := transport.ReadV2LsRefsReply(ctx, lsRd, object.SHA1, false, lim)
	_ = rc.Close()
	if err != nil || len(recs) != 1 || recs[0].ID.String() != headHex {
		t.Fatalf("native http-backend ls-refs mismatch: recs=%+v err=%v", recs, err)
	}

	// Verify static /info/refs parity between native `git http-backend` and our `NewHTTPHandler`!
	staticCarrier := transport.NewHTTPCarrier(cgiSrv.Client(), transport.HTTPCarrierOptions{
		StaticMode:      transport.HTTPStaticForced,
		FollowRedirects: transport.RedirectInitial,
	})
	var nativeStaticErr *transport.StaticFallbackError
	if _, sErr := staticCarrier.Open(ctx, transport.ServiceRequest{
		Address:      transport.MustParseAddress(cgiSrv.URL + "/.git"),
		Service:      transport.ServiceUploadPack,
		Bounds:       transport.DefaultCarrierBounds(),
		SchemePolicy: transport.AllowAllSchemes(),
	}); !errors.As(sErr, &nativeStaticErr) {
		t.Fatalf("expected StaticFallbackError from forced static against native http-backend, got %v", sErr)
	}
	if !strings.Contains(string(nativeStaticErr.Selection.DiscoveryInfoRefs), headHex+"\trefs/heads/main\n") {
		t.Fatalf("native http-backend static info/refs missing main ref: %q", nativeStaticErr.Selection.DiscoveryInfoRefs)
	}

	// 2. Native `git ls-remote git://127.0.0.1:<port>/repo.git` <-> our `ServeGitTCP`!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	daemonErrCh := make(chan error, 1)
	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			daemonErrCh <- aErr
			return
		}
		defer func() { _ = conn.Close() }()
		dOpts := transport.DefaultDaemonOptions()
		dOpts.ExportAll = true
		dOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, cand string) (*transport.DaemonRepository, bool, error) {
			if cand == "/repo.git" {
				return &transport.DaemonRepository{ResolvedPath: gitDir, ExportOK: true}, true, nil
			}
			return nil, false, nil
		})
		dOpts.DefaultHandler = transport.ServiceHandlerFunc(func(sCtx context.Context, sreq transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
			extraEnv := map[string]string{}
			if sreq.Version > 0 {
				extraEnv["GIT_PROTOCOL"] = "version=" + sreq.Version.String()
			}
			adv := h.RunWith(sCtx, testoracle.RunRequest{
				Args:     []string{"upload-pack", "--advertise-refs", sreq.RepositoryPath},
				ExtraEnv: extraEnv,
			})
			if _, wErr := streams.Writer.Write(adv); wErr != nil {
				return wErr
			}
			rd, _ := transport.NewProtocolReader(streams.Reader, transport.ServiceUploadPack, opt.Of(sreq.Version), "cmd", lim)
			if sreq.Version == transport.ProtocolV2 {
				parsedAdvRd, _ := transport.NewProtocolReader(bytes.NewReader(adv), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
				parsedAdv, aErr := transport.ReadV2Advertisement(sCtx, parsedAdvRd, transport.ServiceUploadPack, object.SHA1, lim)
				if aErr != nil {
					return aErr
				}
				cmdReq, rErr := transport.ReadV2CommandRequest(sCtx, rd, parsedAdv.Capabilities, object.SHA1, nil, nil, lim)
				if rErr != nil {
					return rErr
				}
				if !cmdReq.EOF && cmdReq.Command == "ls-refs" {
					var reqBuf bytes.Buffer
					wr, _ := transport.NewProtocolWriter(&reqBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls-refs", lim)
					_ = transport.WriteV2CommandRequest(sCtx, wr, cmdReq, parsedAdv.Capabilities, lim)
					reply := h.RunWith(sCtx, testoracle.RunRequest{
						Args:     []string{"upload-pack", "--stateless-rpc", sreq.RepositoryPath},
						ExtraEnv: extraEnv,
						Stdin:    reqBuf.Bytes(),
					})
					_, _ = streams.Writer.Write(reply)
				}
			} else {
				// Protocol v0: client sends lone flush to abandon after listing refs.
				_, _ = transport.ReadV0FetchRequest(sCtx, rd, transport.NewCapabilityList(), transport.ConversationStream, sreq.Version, object.SHA1, lim)
			}
			return nil
		})
		_, sErr := transport.ServeGitTCP(ctx, conn, conn, dOpts, nil)
		daemonErrCh <- sErr
	}()

	tcpOut := string(bytes.TrimSpace(h.RunWith(ctx, testoracle.RunRequest{
		Args:     []string{"ls-remote", "git://" + ln.Addr().String() + "/repo.git", "refs/heads/main"},
		ExtraEnv: map[string]string{"GIT_ALLOW_PROTOCOL": "file:git"},
	})))
	if !strings.HasPrefix(tcpOut, headHex+"\t") {
		t.Fatalf("native git ls-remote against ServeGitTCP = %q, want %s", tcpOut, headHex)
	}
	if dErr := <-daemonErrCh; dErr != nil {
		t.Fatalf("ServeGitTCP error: %v", dErr)
	}
}

func TestOracleServeUploadPackAndServeReceivePackWithNativeGitCLI(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-native",
		"REQ-upload-pack-native-authority-evidence",
		"REQ-receive-pack-native",
		"REQ-receive-pack-nonce-issue",
		"REQ-receive-pack-proc-report",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	for _, tc := range []struct {
		name string
		fmt  object.Format
	}{
		{name: "sha1", fmt: object.SHA1},
		{name: "sha256", fmt: object.SHA256},
	} {
		// 1. Spin up an in-memory git-go smart HTTP server backed by ServeUploadPack + ServeReceivePack!
		srvRepo := newServingTestRepo(tc.fmt)
		srvRepo.objs.enablePublisher = true

		upOpts := transport.DefaultUploadPackOptions()
		upOpts.Format = tc.fmt
		upOpts.Objects = srvRepo.objs
		upOpts.References = srvRepo.refs

		rpOpts := transport.DefaultReceivePackOptions()
		rpOpts.Format = tc.fmt
		rpOpts.Objects = srvRepo.objs
		rpOpts.Persister = srvRepo.objs
		rpOpts.References = srvRepo.refs
		rpOpts.Updater = srvRepo.refs
		rpOpts.Verdict = transport.ComposePushVerdicts(
			transport.DenyDeletesVerdict(),
			transport.DenyNonFastForwardsVerdict(nil),
		)
		rpOpts.TakeoverSelectors = transport.ParseTakeoverSelectors("refs/for/")
		rpOpts.Takeover = transport.PushTakeoverFunc(func(_ context.Context, req transport.PushTakeoverRequest) ([]transport.TakeoverCommandResult, error) {
			var out []transport.TakeoverCommandResult
			for _, g := range req.Groups {
				out = append(out, transport.TakeoverCommandResult{
					Ref:     g.ResolvedName,
					Outcome: transport.TakeoverOutcomeAccepted,
					Destinations: []transport.TakeoverDestinationReport{
						{
							Ref:       reference.MustNewName("refs/changes/42/1"),
							HasRef:    true,
							NewOID:    g.New,
							HasNewOID: true,
						},
					},
				})
			}
			return out, nil
		})

		upHandler := transport.NewUploadPackHandler(upOpts)
		rpHandler := transport.NewReceivePackHandler(rpOpts)

		dOpts := transport.DefaultDaemonOptions()
		dOpts.ExportAll = true
		dOpts.Services.ReceivePack.Enabled = true
		dOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, cand string) (*transport.DaemonRepository, bool, error) {
			if cand == "/repo.git" {
				return &transport.DaemonRepository{ResolvedPath: "/srv/repo.git", ExportOK: true}, true, nil
			}
			return nil, false, nil
		})
		dOpts.DefaultHandler = transport.ServiceHandlerFunc(func(sCtx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
			switch req.Service {
			case transport.ServiceUploadPack:
				return upHandler.ServeGitService(sCtx, req, streams)
			case transport.ServiceReceivePack:
				return rpHandler.ServeGitService(sCtx, req, streams)
			default:
				return errors.New("unsupported service")
			}
		})

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		acceptDone := make(chan struct{}, 1)
		go func() {
			defer func() { acceptDone <- struct{}{} }()
			for {
				conn, aErr := ln.Accept()
				if aErr != nil {
					return
				}
				_, _ = transport.ServeGitTCP(ctx, conn, conn, dOpts, nil)
				_ = conn.Close()
			}
		}()
		srvURL := "git://" + ln.Addr().String() + "/repo.git"

		// 2. Native Git pushes two commits + annotated tag + push-options + atomic + proc-receive pseudo-ref to ServeReceivePack!
		srcDir, headHex, _ := initTransportOracleRepo(t, ctx, h, tc.name)
		// Add a second commit so `--depth=1` exercises real shallow truncation!
		if err := os.WriteFile(filepath.Join(srcDir, "SECOND.txt"), []byte("second file\n"), 0o600); err != nil {
			_ = ln.Close()
			<-acceptDone
			t.Fatalf("write SECOND.txt: %v", err)
		}
		h.Run(ctx, srcDir, "add", "SECOND.txt")
		h.Run(ctx, srcDir, "commit", "-m", "second commit")
		head2Hex := h.RunTrimmed(ctx, srcDir, "rev-parse", "HEAD")

		allowGit := map[string]string{"GIT_ALLOW_PROTOCOL": "file:git"}
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      srcDir,
			ExtraEnv: allowGit,
			Args:     []string{"push", "--atomic", "--push-option=review=1", srvURL, "refs/heads/main:refs/heads/main", "refs/tags/v1.0.0:refs/tags/v1.0.0"},
		})
		srvRepo.refs.putSymbolic("HEAD", "refs/heads/main")

		// Push to proc-receive takeover ref `refs/for/main`:
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      srcDir,
			ExtraEnv: allowGit,
			Args:     []string{"push", srvURL, "HEAD:refs/for/main"},
		})

		// Verify non-fast-forward push (`headHex` is parent of `head2Hex`) is refused by DenyNonFastForwardsVerdict!
		_, _, nonFFErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:      srcDir,
			ExtraEnv: allowGit,
			Args:     []string{"push", srvURL, headHex + ":refs/heads/main"},
		})
		if nonFFErr == nil {
			_ = ln.Close()
			<-acceptDone
			t.Fatalf("[%s] expected native git push non-fast-forward to fail!", tc.name)
		}

		// 3. Native Git clones via protocol v2, protocol v0, `--depth=1`, and `--filter=blob:none` from ServeUploadPack!
		cloneV2 := filepath.Join(t.TempDir(), "clone-v2-"+tc.name)
		h.RunWith(ctx, testoracle.RunRequest{
			ExtraEnv: allowGit,
			Args:     []string{"-c", "protocol.version=2", "clone", srvURL, cloneV2},
		})
		if got := h.RunTrimmed(ctx, cloneV2, "rev-parse", "HEAD"); got != head2Hex {
			_ = ln.Close()
			<-acceptDone
			t.Fatalf("[%s] v2 clone HEAD = %q, want %q", tc.name, got, head2Hex)
		}

		cloneV0 := filepath.Join(t.TempDir(), "clone-v0-"+tc.name)
		h.RunWith(ctx, testoracle.RunRequest{
			ExtraEnv: allowGit,
			Args:     []string{"-c", "protocol.version=0", "clone", "--depth=1", srvURL, cloneV0},
		})
		if got := h.RunTrimmed(ctx, cloneV0, "rev-list", "--count", "HEAD"); got != "1" {
			_ = ln.Close()
			<-acceptDone
			t.Fatalf("[%s] v0 shallow depth=1 commit count = %q, want 1", tc.name, got)
		}

		cloneBlobless := filepath.Join(t.TempDir(), "clone-blobless-"+tc.name)
		h.RunWith(ctx, testoracle.RunRequest{
			ExtraEnv: allowGit,
			Args:     []string{"-c", "protocol.version=2", "clone", "--filter=blob:none", "--no-checkout", srvURL, cloneBlobless},
		})
		if got := h.RunTrimmed(ctx, cloneBlobless, "rev-parse", "HEAD"); got != head2Hex {
			_ = ln.Close()
			<-acceptDone
			t.Fatalf("[%s] v2 blob:none clone HEAD = %q, want %q", tc.name, got, head2Hex)
		}
		_ = ln.Close()
		<-acceptDone

		// 4. Verify HMAC push-cert nonce bit-for-bit parity with native `git receive-pack --advertise-refs`!
		nonceRepo := filepath.Join(t.TempDir(), "nonce-"+tc.name+".git")
		h.Run(ctx, "", "init", "--bare", "--object-format="+tc.name, nonceRepo)
		h.Run(ctx, nonceRepo, "config", "receive.certNonceSeed", "shared-oracle-seed")
		advRaw := h.RunWith(ctx, testoracle.RunRequest{
			Args: []string{"receive-pack", "--advertise-refs", nonceRepo},
		})
		advRd, _ := transport.NewProtocolReader(bytes.NewReader(advRaw), transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "adv", transport.DefaultWireLimits())
		nativeAdv, err := transport.ReadV0Advertisement(ctx, advRd, transport.ServiceReceivePack, transport.ProtocolV0, tc.fmt, transport.DefaultWireLimits())
		if err != nil {
			t.Fatalf("[%s] ReadV0Advertisement(native nonce): %v", tc.name, err)
		}
		nativeNonce, hasCertCap := nativeAdv.Capabilities.Value("push-cert")
		if !hasCertCap || nativeNonce == "" {
			t.Fatalf("[%s] native receive-pack did not advertise push-cert capability: %+v", tc.name, nativeAdv.Capabilities)
		}
		tsStr, _, ok := strings.Cut(nativeNonce, "-")
		if !ok {
			t.Fatalf("[%s] malformed native nonce %q", tc.name, nativeNonce)
		}
		tsVal, err := strconv.ParseInt(tsStr, 10, 64)
		if err != nil {
			t.Fatalf("[%s] ParseInt(%q): %v", tc.name, tsStr, err)
		}
		compatNonce, err := transport.GitCompatNonceCodec().IssueNonce(tc.fmt, nonceRepo, []byte("shared-oracle-seed"), tsVal)
		if err != nil {
			t.Fatalf("[%s] GitCompatNonceCodec.IssueNonce: %v", tc.name, err)
		}
		if compatNonce != nativeNonce {
			t.Fatalf("[%s] GitCompatNonceCodec HMAC nonce mismatch vs native git!\n  ours:   %s\n  native: %s", tc.name, compatNonce, nativeNonce)
		}
		stdNonce, err := transport.IssuePushCertNonce(tc.fmt, nonceRepo, []byte("shared-oracle-seed"), tsVal)
		if err != nil {
			t.Fatalf("[%s] IssuePushCertNonce: %v", tc.name, err)
		}
		if stdNonce == compatNonce {
			t.Fatalf("[%s] standard RFC 2104 nonce unexpectedly equaled swapped-argument GitCompatNonceCodec nonce %q", tc.name, stdNonce)
		}
	}
}

func TestOracleNativeUploadAuthorityAndShallowPushDifferentialMatrix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-native-authority",
		"REQ-upload-pack-native-authority-capabilities",
		"REQ-upload-pack-native-authority-scope",
		"REQ-upload-pack-native-authority-record",
		"REQ-upload-pack-native-authority-evidence",
		"REQ-receive-pack-shallow-publish",
		"REQ-receive-pack-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	lim := transport.DefaultWireLimits()

	// 1. Construct identical object graph and hidden-ref layout in ServeUploadPack and bare native Git!
	srvRepo := newServingTestRepo(object.SHA1)
	bVis1 := srvRepo.objs.putBlob(ctx, "visible-1\n")
	tVis1 := srvRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "v.txt", id: bVis1})
	cVisAnc := srvRepo.objs.putCommitFull(ctx, tVis1, nil, 1700300100, "vis-anc\n")

	bVis2 := srvRepo.objs.putBlob(ctx, "visible-2\n")
	tVis2 := srvRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "v.txt", id: bVis2})
	cVisTip := srvRepo.objs.putCommitFull(ctx, tVis2, []object.ID{cVisAnc}, 1700300200, "vis-tip\n")

	bHid1 := srvRepo.objs.putBlob(ctx, "hidden-1\n")
	tHid1 := srvRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "h.txt", id: bHid1})
	cHidAnc := srvRepo.objs.putCommitFull(ctx, tHid1, nil, 1700300300, "hid-anc\n")

	bHid2 := srvRepo.objs.putBlob(ctx, "hidden-2\n")
	tHid2 := srvRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "h.txt", id: bHid2})
	cHidTip := srvRepo.objs.putCommitFull(ctx, tHid2, []object.ID{cHidAnc}, 1700300400, "hid-tip\n")

	bUnref := srvRepo.objs.putBlob(ctx, "unreferenced\n")
	tUnref := srvRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "u.txt", id: bUnref})
	cUnref := srvRepo.objs.putCommitFull(ctx, tUnref, nil, 1700300500, "unref\n")

	srvRepo.refs.putSymbolic("HEAD", "refs/heads/main")
	srvRepo.refs.putDirect("refs/heads/main", cVisTip)
	srvRepo.refs.putDirect("refs/hidden/branch", cHidTip)

	seedPack := buildTestPackBytes(ctx, srvRepo.objs, []object.ID{
		cVisTip, cVisAnc, tVis2, tVis1, bVis2, bVis1,
		cHidTip, cHidAnc, tHid2, tHid1, bHid2, bHid1,
		cUnref, tUnref, bUnref,
	}, nil)

	nativeBare := filepath.Join(t.TempDir(), "native-authority.git")
	h.Run(ctx, "", "init", "--bare", "--initial-branch=main", "--object-format=sha1", nativeBare)
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:   nativeBare,
		Args:  []string{"unpack-objects"},
		Stdin: seedPack,
	})
	h.Run(ctx, nativeBare, "update-ref", "refs/heads/main", cVisTip.String())
	h.Run(ctx, nativeBare, "update-ref", "refs/hidden/branch", cHidTip.String())
	h.Run(ctx, nativeBare, "config", "transfer.hideRefs", "refs/hidden/")
	h.Run(ctx, nativeBare, "config", "uploadpack.allowRefInWant", "true")

	isHidden := transport.RefPredicateFunc(func(n reference.Name) bool {
		return strings.HasPrefix(n.String(), "refs/hidden/")
	})

	targets := []struct {
		name string
		id   object.ID
	}{
		{"vis-tip", cVisTip},
		{"vis-anc", cVisAnc},
		{"hid-tip", cHidTip},
		{"hid-anc", cHidAnc},
		{"unref", cUnref},
	}

	var v2Caps transport.CapabilityList
	v2Caps.AddValue("fetch", "ref-in-want shallow")

	for mask := range 8 {
		allowTip := (mask & 1) != 0
		allowReach := (mask & 2) != 0
		allowAny := (mask & 4) != 0

		var cfgArgs []string
		if allowTip {
			cfgArgs = append(cfgArgs, "-c", "uploadpack.allowTipSHA1InWant=true")
		}
		if allowReach {
			cfgArgs = append(cfgArgs, "-c", "uploadpack.allowReachableSHA1InWant=true")
		}
		if allowAny {
			cfgArgs = append(cfgArgs, "-c", "uploadpack.allowAnySHA1InWant=true")
		}

		naOpts := transport.DefaultUploadPackOptions()
		naOpts.Format = object.SHA1
		naOpts.Objects = srvRepo.objs
		naOpts.NativeAuthority = &transport.NativeUploadAuthority{
			AllReferences:            srvRepo.refs,
			IsHidden:                 isHidden,
			AllowTipSHA1InWant:       allowTip,
			AllowReachableSHA1InWant: allowReach,
			AllowAnySHA1InWant:       allowAny,
		}

		// A. V0 advertisement capability & hidden-ref parity:
		nativeAdvBytes := h.RunWith(ctx, testoracle.RunRequest{
			Args: slices.Concat(cfgArgs, []string{"upload-pack", "--advertise-refs", nativeBare}),
		})
		nAdvRd, _ := transport.NewProtocolReader(bytes.NewReader(nativeAdvBytes), transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", lim)
		nativeAdv, err := transport.ReadV0Advertisement(ctx, nAdvRd, transport.ServiceUploadPack, transport.ProtocolV0, object.SHA1, lim)
		if err != nil {
			t.Fatalf("mask=%d ReadV0Advertisement(native): %v", mask, err)
		}

		var ourAdvBuf bytes.Buffer
		_, err = transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, AdvertiseOnly: true, Version: opt.Of(transport.ProtocolV0), Writer: &ourAdvBuf,
		}, naOpts)
		if err != nil {
			t.Fatalf("mask=%d ServeUploadPack(advertise): %v", mask, err)
		}
		oAdvRd, _ := transport.NewProtocolReader(&ourAdvBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", lim)
		ourAdv, err := transport.ReadV0Advertisement(ctx, oAdvRd, transport.ServiceUploadPack, transport.ProtocolV0, object.SHA1, lim)
		if err != nil {
			t.Fatalf("mask=%d ReadV0Advertisement(ours): %v", mask, err)
		}

		if len(nativeAdv.Refs) != 2 || len(ourAdv.Refs) != 2 || ourAdv.Refs[0].Name.String() != "HEAD" || ourAdv.Refs[1].Name.String() != "refs/heads/main" {
			t.Fatalf("mask=%d advertised refs mismatch: native=%+v ours=%+v", mask, nativeAdv.Refs, ourAdv.Refs)
		}
		for _, capName := range []string{"allow-tip-sha1-in-want", "allow-reachable-sha1-in-want"} {
			if nativeAdv.Capabilities.Has(capName) != ourAdv.Capabilities.Has(capName) {
				t.Fatalf("mask=%d capability %q mismatch: native=%v ours=%v", mask, capName, nativeAdv.Capabilities.Has(capName), ourAdv.Capabilities.Has(capName))
			}
		}

		// B. Stream v0, Stateless v0, and Protocol v2 explicit want parity across all 5 targets!
		for _, tgt := range targets {
			var v0ReqBuf bytes.Buffer
			v0Wr, _ := transport.NewProtocolWriter(&v0ReqBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "req", lim)
			_ = transport.WriteV0FetchRequest(ctx, v0Wr, transport.V0FetchRequest{
				Format:   object.SHA1,
				Wants:    []object.ID{tgt.id},
				Features: transport.V0FetchFeatures{SideBand64k: true},
			}, ourAdv.Capabilities, transport.ConversationStream, transport.ProtocolV0, lim)
			_ = transport.WriteHaveBatch(ctx, v0Wr, object.SHA1, transport.HaveBatch{Done: true}, transport.ProtocolV0, lim)
			v0ReqBytes := v0ReqBuf.Bytes()

			// 1. Stream v0 (`upload-pack <dir>` without --stateless-rpc):
			nStreamOut, _, nStreamErr := h.Execute(ctx, testoracle.RunRequest{
				Args:  slices.Concat(cfgArgs, []string{"upload-pack", nativeBare}),
				Stdin: v0ReqBytes,
			})
			nativeStreamOK := nStreamErr == nil && bytes.Contains(nStreamOut, []byte("PACK"))

			var ourStreamOut bytes.Buffer
			ourStreamRec, ourStreamErr := transport.ServeUploadPack(ctx, transport.ServerExchange{
				Kind:    transport.ConversationStream,
				Version: opt.Of(transport.ProtocolV0),
				Reader:  bytes.NewReader(v0ReqBytes),
				Writer:  &ourStreamOut,
			}, naOpts)
			ourStreamOK := ourStreamErr == nil && ourStreamRec.TransferCompleted
			if ourStreamOK != nativeStreamOK || ourStreamRec.AuthorityProfile != "native-upload-pack" {
				t.Fatalf("mask=%d target=%s stream-v0 parity mismatch: nativeOK=%v (err=%v) ourOK=%v (err=%v, profile=%q)", mask, tgt.name, nativeStreamOK, nStreamErr, ourStreamOK, ourStreamErr, ourStreamRec.AuthorityProfile)
			}

			// 2. Stateless v0 (`upload-pack --stateless-rpc <dir>`):
			nStatelessOut, _, nStatelessErr := h.Execute(ctx, testoracle.RunRequest{
				Args:  slices.Concat(cfgArgs, []string{"upload-pack", "--stateless-rpc", nativeBare}),
				Stdin: v0ReqBytes,
			})
			nativeStatelessOK := nStatelessErr == nil && bytes.Contains(nStatelessOut, []byte("PACK"))

			var ourStatelessOut bytes.Buffer
			ourStatelessRec, ourStatelessErr := transport.ServeUploadPack(ctx, transport.ServerExchange{
				Kind:    transport.ConversationStateless,
				Version: opt.Of(transport.ProtocolV0),
				Reader:  bytes.NewReader(v0ReqBytes),
				Writer:  &ourStatelessOut,
			}, naOpts)
			ourStatelessOK := ourStatelessErr == nil && ourStatelessRec.TransferCompleted
			if ourStatelessOK != nativeStatelessOK {
				t.Fatalf("mask=%d target=%s stateless-v0 parity mismatch: nativeOK=%v (err=%v) ourOK=%v (err=%v)", mask, tgt.name, nativeStatelessOK, nStatelessErr, ourStatelessOK, ourStatelessErr)
			}

			// 3. Protocol v2 explicit want (`GIT_PROTOCOL=version=2 upload-pack --stateless-rpc <dir>`):
			var v2ReqBuf bytes.Buffer
			v2Wr, _ := transport.NewProtocolWriter(&v2ReqBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
			v2ArgsRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
				Wants: []object.ID{tgt.id},
				Done:  true,
			}, v2Caps)
			_ = transport.WriteV2CommandRequest(ctx, v2Wr, transport.V2CommandRequest{
				Command: "fetch", Format: object.SHA1, Args: v2ArgsRaw,
			}, v2Caps, lim)
			v2ReqBytes := v2ReqBuf.Bytes()

			nV2Out, _, nV2Err := h.Execute(ctx, testoracle.RunRequest{
				Args:     slices.Concat(cfgArgs, []string{"upload-pack", "--stateless-rpc", nativeBare}),
				ExtraEnv: map[string]string{"GIT_PROTOCOL": "version=2"},
				Stdin:    v2ReqBytes,
			})
			nativeV2OK := nV2Err == nil && bytes.Contains(nV2Out, []byte("packfile\n"))

			var ourV2Out bytes.Buffer
			ourV2Rec, ourV2Err := transport.ServeUploadPack(ctx, transport.ServerExchange{
				Kind:    transport.ConversationStateless,
				Version: opt.Of(transport.ProtocolV2),
				Reader:  bytes.NewReader(v2ReqBytes),
				Writer:  &ourV2Out,
			}, naOpts)
			ourV2OK := ourV2Err == nil && ourV2Rec.TransferCompleted
			if ourV2OK != nativeV2OK {
				t.Fatalf("mask=%d target=%s v2-want parity mismatch: nativeOK=%v (err=%v) ourOK=%v (err=%v)", mask, tgt.name, nativeV2OK, nV2Err, ourV2OK, ourV2Err)
			}
		}

		// C. Protocol v2 hidden `want-ref refs/hidden/branch` rejected by BOTH native Git and ServeUploadPack!
		var wrBuf bytes.Buffer
		wrW, _ := transport.NewProtocolWriter(&wrBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
		wrRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
			WantRefs: []reference.Name{reference.MustNewName("refs/hidden/branch")},
			Done:     true,
		}, v2Caps)
		_ = transport.WriteV2CommandRequest(ctx, wrW, transport.V2CommandRequest{
			Command: "fetch", Format: object.SHA1, Args: wrRaw,
		}, v2Caps, lim)
		_, _, nWantRefErr := h.Execute(ctx, testoracle.RunRequest{
			Args:     slices.Concat(cfgArgs, []string{"upload-pack", "--stateless-rpc", nativeBare}),
			ExtraEnv: map[string]string{"GIT_PROTOCOL": "version=2"},
			Stdin:    wrBuf.Bytes(),
		})
		var ourWantRefOut bytes.Buffer
		_, ourWantRefErr := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind:    transport.ConversationStateless,
			Version: opt.Of(transport.ProtocolV2),
			Reader:  bytes.NewReader(wrBuf.Bytes()),
			Writer:  &ourWantRefOut,
		}, naOpts)
		if nWantRefErr == nil || !errors.Is(ourWantRefErr, transport.ErrOutsideView) {
			t.Fatalf("mask=%d hidden want-ref must fail on both native (err=%v) and ours (err=%v)", mask, nWantRefErr, ourWantRefErr)
		}
	}

	// 2. Native Git clones `--depth=1` via Protocol v2 (with RefInWant enabled!) from ServeUploadPack
	// and pushes a new commit (`shallow <oid>`) to ServeReceivePack (`AllowShallowUpdate: true`)!
	shDst := newServingTestRepo(object.SHA1)
	upShallowOpts := transport.DefaultUploadPackOptions()
	upShallowOpts.Format = object.SHA1
	upShallowOpts.Objects = srvRepo.objs
	upShallowOpts.References = srvRepo.refs
	upHandler := transport.NewUploadPackHandler(upShallowOpts)

	rpOpts := transport.DefaultReceivePackOptions()
	rpOpts.Format = object.SHA1
	rpOpts.Objects = shDst.objs
	rpOpts.Persister = shDst.objs
	rpOpts.References = shDst.refs
	rpOpts.Updater = shDst.refs
	rpOpts.Shallow = shDst.objs
	rpOpts.Features.AllowShallowUpdate = true
	rpHandler := transport.NewReceivePackHandler(rpOpts)

	dOpts := transport.DefaultDaemonOptions()
	dOpts.ExportAll = true
	dOpts.Services.ReceivePack.Enabled = true
	dOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, cand string) (*transport.DaemonRepository, bool, error) {
		switch cand {
		case "/src.git", "/shallow-dst.git":
			return &transport.DaemonRepository{ResolvedPath: "/srv" + cand, ExportOK: true}, true, nil
		default:
			return nil, false, nil
		}
	})
	dOpts.DefaultHandler = transport.ServiceHandlerFunc(func(sCtx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		if req.RepositoryPath == "/srv/src.git" {
			return upHandler.ServeGitService(sCtx, req, streams)
		}
		return rpHandler.ServeGitService(sCtx, req, streams)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	shAcceptDone := make(chan struct{}, 1)
	go func() {
		defer func() { shAcceptDone <- struct{}{} }()
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			_, _ = transport.ServeGitTCP(ctx, conn, conn, dOpts, nil)
			_ = conn.Close()
		}
	}()

	allowGit := map[string]string{"GIT_ALLOW_PROTOCOL": "file:git"}
	shallowClone := filepath.Join(t.TempDir(), "shallow-pusher")
	h.RunWith(ctx, testoracle.RunRequest{
		ExtraEnv: allowGit,
		Args:     []string{"-c", "protocol.version=2", "clone", "--depth=1", "git://" + ln.Addr().String() + "/src.git", shallowClone},
	})
	if err := os.WriteFile(filepath.Join(shallowClone, "SHALLOW_NEW.txt"), []byte("pushed from shallow clone\n"), 0o600); err != nil {
		_ = ln.Close()
		<-shAcceptDone
		t.Fatalf("write SHALLOW_NEW.txt: %v", err)
	}
	h.Run(ctx, shallowClone, "config", "user.name", "Shallow Pusher")
	h.Run(ctx, shallowClone, "config", "user.email", "shallow@example.com")
	h.Run(ctx, shallowClone, "add", "SHALLOW_NEW.txt")
	h.Run(ctx, shallowClone, "commit", "-m", "commit on shallow clone")
	pushedTipHex := h.RunTrimmed(ctx, shallowClone, "rev-parse", "HEAD")

	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      shallowClone,
		ExtraEnv: allowGit,
		Args:     []string{"push", "git://" + ln.Addr().String() + "/shallow-dst.git", "HEAD:refs/heads/main"},
	})
	_ = ln.Close()
	<-shAcceptDone

	gotRef, err := shDst.refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || gotRef.TargetID().String() != pushedTipHex {
		t.Fatalf("shallow push target = (%+v, %v), want %s", gotRef, err, pushedTipHex)
	}
	shBounds, err := shDst.objs.ShallowBoundary(ctx)
	if err != nil || !slices.Contains(shBounds, cVisTip) {
		t.Fatalf("expected ServeReceivePack shallow boundary to record %s, got (%v, %v)", cVisTip, shBounds, err)
	}
}

func TestOracleClientListRefsObjectInfoFetchAndPushWithNativeGit(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	for _, tc := range []struct {
		name string
		fmt  object.Format
	}{
		{name: "sha1", fmt: object.SHA1},
		{name: "sha256", fmt: object.SHA256},
	} {
		projectRoot := filepath.Join(t.TempDir(), "http-root-"+tc.name)
		if err := os.MkdirAll(projectRoot, 0o700); err != nil {
			t.Fatalf("mkdir projectRoot: %v", err)
		}

		// Create bare native Git repo with linear + branched commits and annotated tag!
		workSrc := filepath.Join(t.TempDir(), "work-src-"+tc.name)
		h.Run(ctx, "", "init", "--object-format="+tc.name, "--initial-branch=main", workSrc)
		h.Run(ctx, workSrc, "config", "user.name", "Oracle Author")
		h.Run(ctx, workSrc, "config", "user.email", "oracle@example.com")

		var commitIDs []object.ID
		var blobID object.ID
		var blobSize uint64
		for i := range 6 {
			p := filepath.Join(workSrc, "file-"+strconv.Itoa(i)+".txt")
			payload := []byte("content line " + strconv.Itoa(i) + "\n")
			if err := os.WriteFile(p, payload, 0o600); err != nil {
				t.Fatalf("write %s: %v", p, err)
			}
			h.Run(ctx, workSrc, "add", filepath.Base(p))
			h.Run(ctx, workSrc, "commit", "-m", "commit "+strconv.Itoa(i))
			cid, err := object.ParseID(tc.fmt, h.RunTrimmed(ctx, workSrc, "rev-parse", "HEAD"))
			if err != nil {
				t.Fatalf("ParseID: %v", err)
			}
			commitIDs = append(commitIDs, cid)
			if i == 0 {
				bid, _ := object.ParseID(tc.fmt, h.RunTrimmed(ctx, workSrc, "rev-parse", "HEAD:file-0.txt"))
				blobID = bid
				blobSize = uint64(len(payload))
			}
		}
		h.Run(ctx, workSrc, "tag", "-a", "-m", "tag v1.0", "v1.0", commitIDs[2].String())

		bareSrv := filepath.Join(projectRoot, "repo.git")
		h.RunWith(ctx, testoracle.RunRequest{
			ExtraEnv: map[string]string{"GIT_ALLOW_PROTOCOL": "file"},
			Args:     []string{"clone", "--bare", workSrc, bareSrv},
		})
		h.Run(ctx, bareSrv, "config", "http.receivepack", "true")
		h.Run(ctx, bareSrv, "config", "uploadpack.allowFilter", "true")
		h.Run(ctx, bareSrv, "config", "uploadpack.allowRefInWant", "true")
		h.Run(ctx, bareSrv, "config", "uploadpack.allowAnySHA1InWant", "true")
		h.Run(ctx, bareSrv, "config", "transfer.advertiseObjectInfo", "true")

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			runNativeHTTPBackendCGI(ctx, h, projectRoot, w, r)
		}))
		srvURL := ts.URL + "/repo.git"

		dialV2 := transport.DefaultDialOptions()
		dialV2.Format = tc.fmt
		dialV2.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
			Name:    "http",
			Carrier: transport.NewHTTPCarrier(ts.Client(), transport.DefaultHTTPCarrierOptions()),
		})
		dialV2.OfferedVersion = transport.ProtocolV2

		dialV0 := dialV2
		dialV0.OfferedVersion = transport.ProtocolV0

		// 1. ListRefs (ProtocolV2 & ProtocolV0) + ObjectInfo against native `git http-backend`!
		lsOpts := transport.DefaultListRefsOptions()
		lsOpts.RefPrefixes = []string{"refs/heads/", "refs/tags/"}
		lsOpts.Symrefs = true
		lsOpts.Peel = true
		lsV2, err := transport.ListRefs(ctx, srvURL, dialV2, lsOpts)
		if err != nil {
			ts.Close()
			t.Fatalf("[%s] ListRefs(V2): %v", tc.name, err)
		}
		if lsV2.Recognition != transport.RecognitionPresent {
			ts.Close()
			t.Fatalf("[%s] expected RecognitionPresent, got %v", tc.name, lsV2.Recognition)
		}

		oiOpts := transport.DefaultObjectInfoOptions()
		oiOpts.Format = tc.fmt
		oiOpts.IDs = []object.ID{blobID}
		oiOpts.WantSize = true
		oiRes, err := transport.ObjectInfo(ctx, srvURL, dialV2, oiOpts)
		if err != nil {
			ts.Close()
			t.Fatalf("[%s] ObjectInfo: %v", tc.name, err)
		}
		if len(oiRes.Items) != 1 || !oiRes.Items[0].HasSize || oiRes.Items[0].Size != blobSize {
			ts.Close()
			t.Fatalf("[%s] ObjectInfo(%s) = %+v, want size %d", tc.name, blobID, oiRes.Items, blobSize)
		}

		// 2. Client Fetch across ProtocolV0 & ProtocolV2 with Consecutive & Skipping negotiators!
		for _, negAlgo := range []transport.NegotiationAlgorithm{
			transport.NegotiationConsecutive,
			transport.NegotiationSkipping,
		} {
			for _, dOpt := range []transport.DialOptions{dialV0, dialV2} {
				clientRepo := newServingTestRepo(tc.fmt)
				f1 := transport.DefaultFetchOptions()
				f1.Format = tc.fmt
				f1.Objects = clientRepo.objs
				f1.Persister = clientRepo.objs
				f1.Negotiator = negAlgo
				f1.WantIDs = []object.ID{commitIDs[2]}
				if _, err := transport.Fetch(ctx, srvURL, dOpt, f1); err != nil {
					ts.Close()
					t.Fatalf("[%s] initial Fetch(algo=%v, ver=%v): %v", tc.name, negAlgo, dOpt.OfferedVersion, err)
				}
				f2 := f1
				f2.LocalTips = []transport.NamedTip{{Name: reference.MustNewName("refs/remotes/origin/main"), ID: commitIDs[2]}}
				f2.WantIDs = []object.ID{commitIDs[5]}
				res2, err := transport.Fetch(ctx, srvURL, dOpt, f2)
				if err != nil {
					ts.Close()
					t.Fatalf("[%s] incremental Fetch(algo=%v, ver=%v): %v", tc.name, negAlgo, dOpt.OfferedVersion, err)
				}
				if len(res2.CommonIDs) == 0 {
					ts.Close()
					t.Fatalf("[%s] expected negotiated CommonIDs on incremental Fetch(algo=%v, ver=%v)", tc.name, negAlgo, dOpt.OfferedVersion)
				}
				if ok, _ := clientRepo.objs.Has(ctx, commitIDs[5]); !ok {
					ts.Close()
					t.Fatalf("[%s] missing commitIDs[5] after incremental Fetch!", tc.name)
				}
			}
		}

		// 3. Partial clone `blob:none` Fetch + on-demand ID Fetch against native `git http-backend`!
		promBacking := newServingMemObjectStore(tc.fmt)
		promWrap := promisor.WrapStore(promBacking)
		pfOpts := transport.DefaultFetchOptions()
		pfOpts.Format = tc.fmt
		pfOpts.Objects = promWrap
		pfOpts.Persister = promWrap
		pfOpts.Promisor = promWrap
		pfOpts.FilterSpec = "blob:none"
		pfOpts.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
		if _, err := transport.Fetch(ctx, srvURL, dialV2, pfOpts); err != nil {
			ts.Close()
			t.Fatalf("[%s] blob:none Fetch: %v", tc.name, err)
		}
		if hasBlob, _ := promBacking.Has(ctx, blobID); hasBlob {
			ts.Close()
			t.Fatalf("[%s] blob:none Fetch unexpectedly fetched blob %s!", tc.name, blobID)
		}
		byIDOpts := transport.DefaultFetchOptions()
		byIDOpts.Format = tc.fmt
		byIDOpts.Objects = promWrap
		byIDOpts.Persister = promWrap
		byIDOpts.Promisor = promWrap
		byIDOpts.FromPromisor = true
		byIDOpts.Refetch = true
		byIDOpts.WantIDs = []object.ID{blobID}
		if _, err := transport.Fetch(ctx, srvURL, dialV2, byIDOpts); err != nil {
			ts.Close()
			t.Fatalf("[%s] on-demand by-ID Fetch: %v", tc.name, err)
		}
		hydratedObj, err := promWrap.Object(ctx, blobID)
		if err != nil {
			ts.Close()
			t.Fatalf("[%s] hydrated blob lookup failed: %v", tc.name, err)
		}
		if raw, _ := object.ReadAll(ctx, hydratedObj); string(raw) != "content line 0\n" {
			ts.Close()
			t.Fatalf("[%s] hydrated blob payload = %q", tc.name, string(raw))
		}

		// 4. Direct CAS client Push against native `git http-backend`!
		pusher := newServingTestRepo(tc.fmt)
		fAll := transport.DefaultFetchOptions()
		fAll.Format = tc.fmt
		fAll.Objects = pusher.objs
		fAll.Persister = pusher.objs
		fAll.WantIDs = []object.ID{commitIDs[5]}
		if _, err := transport.Fetch(ctx, srvURL, dialV2, fAll); err != nil {
			ts.Close()
			t.Fatalf("[%s] fetch into pusher: %v", tc.name, err)
		}
		pushedCommit := pusher.objs.putCommitFull(
			ctx,
			pusher.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "pushed.txt", id: pusher.objs.putBlob(ctx, "pushed by transport.Push\n")}),
			[]object.ID{commitIDs[5]},
			1700501000,
			"pushed commit\n",
		)
		pOpts := transport.DefaultPushOptions()
		pOpts.Format = tc.fmt
		pOpts.Objects = pusher.objs
		pOpts.Commands = []transport.ClientPushCommand{{
			Ref:        reference.MustNewName("refs/heads/main"),
			ExpectKind: transport.PushExpectID,
			ExpectedID: commitIDs[5],
			NewID:      pushedCommit,
		}}
		if _, err := transport.Push(ctx, srvURL, dialV0, pOpts); err != nil {
			ts.Close()
			t.Fatalf("[%s] transport.Push: %v", tc.name, err)
		}
		ts.Close()

		if gotMain := h.RunTrimmed(ctx, bareSrv, "rev-parse", "refs/heads/main"); gotMain != pushedCommit.String() {
			t.Fatalf("[%s] native bare refs/heads/main = %s, want %s", tc.name, gotMain, pushedCommit)
		}
		h.Run(ctx, bareSrv, "fsck", "--full")
	}
}
