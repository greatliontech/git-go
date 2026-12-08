package remotehelper_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/remotehelper"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestHelperInvocationEnvironmentAndCapabilitiesCodec(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-helper-invoke",
		"REQ-carrier-helper-inputs",
		"REQ-carrier-helper-lines",
		"REQ-carrier-helper-capabilities",
		"REQ-carrier-helper-capability-read",
		"REQ-carrier-helper-refspec",
		"REQ-carrier-helper-bounds",
		"REQ-carrier-helper-codec-endings",
		"REQ-transport-helper-capabilities",
	)

	ctx := context.Background()

	// 1. Explicit `<name>::<address>` vs `<scheme>://` invocation arguments (`REQ-carrier-helper-invoke`).
	explicitAddr := transport.MustParseAddress("testgit::/tmp/repo with spaces")
	prog, args, short, err := remotehelper.HelperInvocationArgs("origin", explicitAddr)
	if err != nil || prog != "git-remote-testgit" || short != "testgit" || len(args) != 2 || args[0] != "origin" || args[1] != "/tmp/repo with spaces" {
		t.Fatalf("explicit helper args mismatch: prog=%q short=%q args=%v err=%v", prog, short, args, err)
	}
	// When no configured remote name exists, arg[0] is the original URL!
	_, anonArgs, _, err := remotehelper.HelperInvocationArgs("", explicitAddr)
	if err != nil || anonArgs[0] != "testgit::/tmp/repo with spaces" || anonArgs[1] != "/tmp/repo with spaces" {
		t.Fatalf("anonymous explicit helper args mismatch: %v (%v)", anonArgs, err)
	}

	schemeAddr := transport.MustParseAddress("myproto://example.com/repo.git")
	prog2, args2, short2, err := remotehelper.HelperInvocationArgs("upstream", schemeAddr)
	if err != nil || prog2 != "git-remote-myproto" || short2 != "myproto" || args2[0] != "upstream" || args2[1] != "myproto://example.com/repo.git" {
		t.Fatalf("scheme helper args mismatch: prog=%q short=%q args=%v err=%v", prog2, short2, args2, err)
	}

	// 2. Environment strips GIT_PROTOCOL and sets GIT_DIR only when supplied (`REQ-carrier-helper-inputs`).
	envNoDir := remotehelper.BuildHelperEnvironment([]string{"PATH=/usr/bin", "GIT_PROTOCOL=version=2", "GIT_DIR=/keep"}, "")
	if slices.Contains(envNoDir, "GIT_PROTOCOL=version=2") || !slices.Contains(envNoDir, "GIT_DIR=/keep") {
		t.Fatalf("unexpected env without gitDir override: %v", envNoDir)
	}
	envWithDir := remotehelper.BuildHelperEnvironment([]string{"PATH=/usr/bin", "GIT_PROTOCOL=version=2", "GIT_DIR=/old"}, "/new/gitdir")
	if slices.Contains(envWithDir, "GIT_PROTOCOL=version=2") || slices.Contains(envWithDir, "GIT_DIR=/old") || !slices.Contains(envWithDir, "GIT_DIR=/new/gitdir") {
		t.Fatalf("unexpected env with gitDir override: %v", envWithDir)
	}

	// 3. Capabilities exchange (`REQ-carrier-helper-capabilities`, `REQ-carrier-helper-capability-read`, `REQ-carrier-helper-refspec`).
	var capOut bytes.Buffer
	if err := remotehelper.WriteCapabilitiesCommand(ctx, &capOut); err != nil || capOut.String() != "capabilities\n" {
		t.Fatalf("WriteCapabilitiesCommand = (%q, %v)", capOut.String(), err)
	}

	rawCaps := strings.Join([]string{
		"connect",
		"stateless-connect",
		"fetch",
		"push",
		"import",
		"export",
		"bidi-import",
		"signed-tags",
		"check-connectivity",
		"no-private-update",
		"get",
		"option",
		"object-format",
		"*import-marks .git/testgit/git.marks",
		"*export-marks .git/testgit/git.marks",
		"refspec refs/heads/*:refs/testgit/origin/heads/*",
		"refspec +refs/tags/*:refs/testgit/origin/tags/*",
		"refspec ^refs/heads/excluded",
		"unknown-future-feature some-val",
		"",
		"",
	}, "\n")
	caps, err := remotehelper.ReadCapabilities(ctx, strings.NewReader(rawCaps), "testgit", remotehelper.DefaultControlBounds())
	if err != nil {
		t.Fatalf("ReadCapabilities: %v", err)
	}
	if !caps.Connect || !caps.StatelessConnect || !caps.Fetch || !caps.Push || !caps.Import || !caps.Export ||
		!caps.BidiImport || !caps.SignedTags || !caps.CheckConnectivity || !caps.NoPrivateUpdate ||
		!caps.Get || !caps.Option || !caps.ObjectFormat {
		t.Fatalf("missing expected boolean capability flags: %+v", caps)
	}
	if !caps.HasImportMarks || !caps.ImportMarksMandatory || caps.ImportMarks != ".git/testgit/git.marks" ||
		!caps.HasExportMarks || !caps.ExportMarksMandatory {
		t.Fatalf("marks capability mismatch: %+v", caps)
	}
	if len(caps.UnknownOptional) != 1 || caps.UnknownOptional[0].Name != "unknown-future-feature" {
		t.Fatalf("expected 1 retained unknown optional capability, got %+v", caps.UnknownOptional)
	}
	if mapped, ok := remotehelper.MapHelperRefspecs(caps.Refspecs, "refs/heads/main", false); !ok || mapped != "refs/testgit/origin/heads/main" {
		t.Fatalf("MapHelperRefspecs(main) = (%q, %v)", mapped, ok)
	}
	if _, ok := remotehelper.MapHelperRefspecs(caps.Refspecs, "refs/heads/excluded", false); ok {
		t.Fatalf("negative helper refspec should exclude refs/heads/excluded")
	}
	if idMapped, ok := remotehelper.MapHelperRefspecs(nil, "refs/heads/main", true); !ok || idMapped != "refs/heads/main" {
		t.Fatalf("absent refspecs with defaultIdentity=true must map *:*")
	}

	// Unknown mandatory `*quantum-teleport` fails as CarrierFailureError!
	_, err = remotehelper.ReadCapabilities(ctx, strings.NewReader("*quantum-teleport\n\n"), "testgit", remotehelper.DefaultControlBounds())
	if !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("unknown mandatory capability expected ErrCarrierFailure, got %v", err)
	}

	// NUL byte in control line and `0000\n` (not treated as blank line!) + missing blank line EOF fail as CarrierFailureError (`REQ-carrier-helper-lines`, `REQ-carrier-helper-bounds`).
	_, err = remotehelper.ReadCapabilities(ctx, strings.NewReader("fetch\x00bad\n\n"), "testgit", remotehelper.DefaultControlBounds())
	if !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("NUL byte in control line expected ErrCarrierFailure, got %v", err)
	}
	capsWith0000, err := remotehelper.ReadCapabilities(ctx, strings.NewReader("0000\n\n"), "testgit", remotehelper.DefaultControlBounds())
	if err != nil || len(capsWith0000.UnknownOptional) != 1 || capsWith0000.UnknownOptional[0].Name != "0000" {
		t.Fatalf("0000\\n must be parsed as an ordinary record, not a blank line: (%+v, %v)", capsWith0000, err)
	}
	_, err = remotehelper.ReadCapabilities(ctx, strings.NewReader("fetch\n"), "testgit", remotehelper.DefaultControlBounds())
	if !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("EOF before terminating blank line expected ErrCarrierFailure, got %v", err)
	}

	// ControlBounds enforcement (`MaxLineBytes`, `MaxRecords`, `MaxTotalBytes`, negative bounds).
	tinyBounds := remotehelper.DefaultControlBounds()
	tinyBounds.MaxLineBytes = 4
	if _, err := remotehelper.ReadCapabilities(ctx, strings.NewReader("connect\n\n"), "testgit", tinyBounds); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("MaxLineBytes overflow expected ErrCarrierFailure, got %v", err)
	}
	negBounds := remotehelper.DefaultControlBounds()
	negBounds.MaxRecords = -1
	if _, err := remotehelper.ReadCapabilities(ctx, strings.NewReader("\n"), "testgit", negBounds); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("negative MaxRecords expected ErrCarrierFailure, got %v", err)
	}

	// Nil *HelperControlReader guard returns ErrCarrierFailure without panicking.
	var nilCtrl *remotehelper.HelperControlReader
	if _, _, err := nilCtrl.ReadLine(ctx, "capabilities"); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("nil HelperControlReader.ReadLine expected ErrCarrierFailure, got %v", err)
	}
}

func TestHelperQuotingOptionsListFetchPushAndGetWireCodecs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-helper-message-quoting",
		"REQ-carrier-helper-options",
		"REQ-carrier-helper-options-extended",
		"REQ-carrier-helper-option-reply",
		"REQ-carrier-helper-list",
		"REQ-carrier-helper-list-records",
		"REQ-carrier-helper-format",
		"REQ-carrier-helper-format-error",
		"REQ-carrier-helper-fetch",
		"REQ-carrier-helper-fetch-reply",
		"REQ-carrier-helper-push",
		"REQ-carrier-helper-push-reply",
		"REQ-carrier-helper-command-seam",
		"REQ-transport-helper-push-messages",
		"REQ-transport-helper-get",
	)

	ctx := context.Background()

	// 1. Property test: QuoteHelperMessage -> UnquoteHelperMessage round-trips arbitrary byte strings without literal LF!
	rapid.Check(t, func(rt *rapid.T) {
		raw := string(rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "raw"))
		quoted := remotehelper.QuoteHelperMessage(raw)
		if strings.Contains(quoted, "\n") {
			rt.Fatalf("QuoteHelperMessage(%q) emitted literal LF: %q", raw, quoted)
		}
		decoded, err := remotehelper.UnquoteHelperMessage(quoted)
		if err != nil {
			rt.Fatalf("UnquoteHelperMessage(%q): %v", quoted, err)
		}
		if decoded != raw {
			rt.Fatalf("round-trip mismatch: got %q, want %q (quoted=%q)", decoded, raw, quoted)
		}
	})

	// 2. Option codecs (`REQ-carrier-helper-options`, `REQ-carrier-helper-options-extended`, `REQ-carrier-helper-option-reply`).
	validOpts := [][2]string{
		{"verbosity", "1"},
		{"verbosity", "-1"},
		{"progress", "true"},
		{"followtags", "false"},
		{"dry-run", "true"},
		{"atomic", "true"},
		{"depth", "2147483647"},
		{"pushcert", "if-asked"},
		{"object-format", "true"},
		{"deepen-relative", "true"},
		{"check-connectivity", "true"},
		{"cloning", "true"},
		{"update-shallow", "true"},
		{"from-promisor", "true"},
		{"no-dependents", "true"},
		{"refetch", "true"},
		{"force", "true"},
		{"deepen-since", "1700000000"},
		{"deepen-not", "refs/tags/v1.0"},
		{"servpath", "/opt/git/git-upload-pack"},
		{"push-option", `ci.skip="yes"`},
		{"cas", "refs/heads/main:" + strings.Repeat("a", 40)},
		{"filter", "blob:limit=1024"},
		{"family", "ipv6"},
	}
	for _, tc := range validOpts {
		b, err := remotehelper.FormatOptionCommand(tc[0], tc[1], true)
		if err != nil || !bytes.HasPrefix(b, []byte("option "+tc[0]+" ")) || b[len(b)-1] != '\n' {
			t.Fatalf("FormatOptionCommand(%q, %q) = (%q, %v)", tc[0], tc[1], b, err)
		}
	}
	// Invalid option refused BEFORE cancellation (`REQ-carrier-helper-codec-endings`)!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	var discard bytes.Buffer
	if err := remotehelper.WriteOptionCommand(canceledCtx, &discard, "depth", "0", false); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("invalid depth=0 must fail with ErrCarrierFailure ahead of cancellation, got %v", err)
	}

	for _, replyLine := range []struct {
		raw    string
		status remotehelper.OptionReplyStatus
		msg    string
	}{
		{"ok\n", remotehelper.OptionAccepted, ""},
		{"unsupported\n", remotehelper.OptionUnsupported, ""},
		{"error \"bad\\nvalue\"\n", remotehelper.OptionError, "bad\nvalue"},
	} {
		rep, err := remotehelper.ReadOptionReply(ctx, strings.NewReader(replyLine.raw), "testgit", remotehelper.DefaultControlBounds())
		if err != nil || rep.Status != replyLine.status || rep.Message != replyLine.msg {
			t.Fatalf("ReadOptionReply(%q) = (%+v, %v)", replyLine.raw, rep, err)
		}
	}

	// 3. List response codec (`:object-format`, `?`, `@target`, `unchanged`, peeled `^{}`, format mismatch).
	sha256Hex := strings.Repeat("b", 64)
	sha256Peeled := strings.Repeat("c", 64)
	listRaw := strings.Join([]string{
		":object-format sha256",
		":unknown-meta ignored-value",
		sha256Hex + " refs/heads/main unchanged custom-attr",
		"? refs/heads/lazy",
		"@refs/heads/main HEAD",
		"@refs/heads/lazy refs/heads/sym-lazy",
		sha256Hex + " refs/tags/v1",
		sha256Peeled + " refs/tags/v1^{}",
		"",
		"",
	}, "\n")
	listResp, err := remotehelper.ReadListResponse(ctx, strings.NewReader(listRaw), object.SHA256, "testgit", remotehelper.DefaultControlBounds())
	if err != nil {
		t.Fatalf("ReadListResponse: %v", err)
	}
	if listResp.Format != object.SHA256 || !listResp.HasExplicitFormat || len(listResp.Entries) != 5 {
		t.Fatalf("unexpected ListResponse: %+v", listResp)
	}
	// HEAD resolved to refs/heads/main's ID; sym-lazy resolved to Unknown=true!
	served := listResp.ToServedRefs()
	if !served[0].Unchanged || !served[1].UnknownID || served[2].ID.String() != sha256Hex || !served[3].UnknownID || !served[4].HasPeeled {
		t.Fatalf("unexpected ToServedRefs: %+v", served)
	}

	// Known format difference -> FormatMismatchError; unknown format name -> CarrierFailureError (`REQ-carrier-helper-format-error`)!
	_, err = remotehelper.ReadListResponse(ctx, strings.NewReader(":object-format sha256\n\n"), object.SHA1, "testgit", remotehelper.DefaultControlBounds())
	if !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch, got %v", err)
	}
	_, err = remotehelper.ReadListResponse(ctx, strings.NewReader(":object-format blake3\n\n"), object.SHA1, "testgit", remotehelper.DefaultControlBounds())
	if !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("unknown format expected ErrCarrierFailure, got %v", err)
	}

	// 4. Wire-only Fetch & Push batches and replies (`REQ-carrier-helper-command-seam`, `REQ-transport-helper-push-messages`).
	id1, _ := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	id2, _ := object.ParseID(object.SHA1, strings.Repeat("2", 40))
	fetchWire, err := remotehelper.FormatFetchBatch(object.SHA1, []remotehelper.HelperFetchItem{
		{ID: id1, Name: reference.MustNewName("refs/heads/main")},
		{Unknown: true, Name: reference.MustNewName("refs/heads/unknown")},
	})
	if err != nil || !strings.Contains(string(fetchWire), "fetch "+strings.Repeat("0", 40)+" refs/heads/unknown\n") {
		t.Fatalf("FormatFetchBatch mismatch: (%q, %v)", fetchWire, err)
	}
	fRep, err := remotehelper.ReadFetchReply(ctx, strings.NewReader("lock /repo/.git/objects/pack/pack-1.keep\nconnectivity-ok\n\n"), true, "h", remotehelper.DefaultControlBounds())
	if err != nil || !fRep.ConnectivityOK || len(fRep.LockPaths) != 1 {
		t.Fatalf("ReadFetchReply mismatch: (%+v, %v)", fRep, err)
	}

	pushWire, err := remotehelper.FormatPushBatch([]remotehelper.HelperPushItem{
		{Force: true, Source: id1.String(), Destination: reference.MustNewName("refs/heads/main")},
		{Delete: true, Destination: reference.MustNewName("refs/heads/old")},
	})
	if err != nil || string(pushWire) != fmt.Sprintf("push +%s:refs/heads/main\npush :refs/heads/old\n\n", id1) {
		t.Fatalf("FormatPushBatch mismatch: (%q, %v)", pushWire, err)
	}

	// Push reply with `expecting report` followed by actual `ok` + `option` lines, `forced update`, `up to date`, and special error reasons!
	refs := []reference.Name{
		reference.MustNewName("refs/heads/a"),
		reference.MustNewName("refs/heads/b"),
		reference.MustNewName("refs/heads/c"),
		reference.MustNewName("refs/heads/d"),
	}
	pushReplyRaw := strings.Join([]string{
		"ok refs/heads/a expecting report",
		"ok refs/heads/a",
		"option refname refs/for/main",
		"option new-oid " + id2.String(),
		"option forced-update",
		"ok refs/heads/b \"forced update\"",
		"ok refs/heads/c \"up to date\"",
		"error refs/heads/d \"non-fast forward\"",
		"",
		"",
	}, "\n")
	pStatuses, err := remotehelper.ReadPushReply(ctx, strings.NewReader(pushReplyRaw), object.SHA1, refs, true, "h", remotehelper.DefaultControlBounds())
	if err != nil {
		t.Fatalf("ReadPushReply: %v", err)
	}
	if !pStatuses[0].OK || len(pStatuses[0].Reports) != 1 || pStatuses[0].Reports[0].Ref.String() != "refs/for/main" || !pStatuses[0].Reports[0].ForcedUpdate {
		t.Fatalf("unexpected report-v2 option binding on refs/heads/a: %+v", pStatuses[0])
	}
	if !pStatuses[1].OK || !pStatuses[1].ForcedUpdate || pStatuses[2].Kind != remotehelper.PushStatusUpToDate || pStatuses[3].Kind != remotehelper.PushStatusNonFastForward {
		t.Fatalf("unexpected mapped push statuses: %+v", pStatuses)
	}

	// Pending `expecting report` at blank line fails as CarrierFailureError!
	_, err = remotehelper.ReadPushReply(ctx, strings.NewReader("ok refs/heads/a expecting report\n\n"), object.SHA1, refs[:1], true, "h", remotehelper.DefaultControlBounds())
	if !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("unresolved expecting report expected ErrCarrierFailure, got %v", err)
	}

	// `get <uri> <path with spaces>\n` codec (`REQ-transport-helper-get`).
	getBytes, err := remotehelper.FormatGetCommand("https://cdn.example.com/pack-1.pack", "/var/tmp/my dir/pack-1.pack")
	if err != nil || string(getBytes) != "get https://cdn.example.com/pack-1.pack /var/tmp/my dir/pack-1.pack\n" {
		t.Fatalf("FormatGetCommand mismatch: (%q, %v)", getBytes, err)
	}
	if _, err := remotehelper.FormatGetCommand("https://bad uri/x", "/tmp/x"); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("URI containing space must be rejected")
	}
	if err := remotehelper.ReadGetReply(ctx, strings.NewReader("\n"), "h", remotehelper.DefaultControlBounds()); err != nil {
		t.Fatalf("ReadGetReply: %v", err)
	}
}

func TestHelperStatelessConnectUploadPackAndUploadArchiveConversation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-helper-selection",
		"REQ-carrier-helper-connect",
		"REQ-carrier-helper-handoff",
		"REQ-carrier-helper-stateless",
		"REQ-carrier-helper-rounds",
		"REQ-carrier-helper-events",
		"REQ-carrier-helper-close",
		"REQ-remote-archive-helper-connect",
	)

	ctx := context.Background()

	// Stateless `git-upload-archive` (`REQ-remote-archive-helper-connect`):
	// No initial advertisement after blank line; `0002` response-end is stripped as outer round boundary!
	var gotEvents []transport.Event
	cOpts := remotehelper.DefaultCarrierOptions()
	cOpts.Authorizer = allowAllPrograms()
	cOpts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "helper-diag https://alice:s3cr3t-helper@example.com/repo.git\n", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			line, _ := br.ReadString('\n')
			if line != "capabilities\n" {
				return 1
			}
			_, _ = io.WriteString(w, "stateless-connect\n\n")
			connLine, _ := br.ReadString('\n')
			if connLine != "stateless-connect git-upload-archive\n" {
				return 2
			}
			// Blank line establishes stateless-connect with NO advertisement!
			_, _ = io.WriteString(w, "\n")
			// Read archive request through `0000`
			var reqBuf [64]byte
			_, _ = br.Read(reqBuf[:])
			// Reply with `0008ACK\n0000` + band-1 `tar\n` (`0009\x01tar\n`) + `0000` + outer `0002`!
			_, _ = io.WriteString(w, "0008ACK\n00000009\x01tar\n00000002")
			return 0
		}), nil
	})

	carrier := remotehelper.NewCarrier(cOpts)
	conv, err := carrier.Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress("myhttp::https://example.com/repo.git"),
		UserInitiated:  true,
		Service:        transport.ServiceUploadArchive,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
		SchemePolicy:   transport.AllowSchemes("myhttp"),
		Events: transport.EventSinkFunc(func(ev transport.Event) {
			gotEvents = append(gotEvents, ev)
		}),
	})
	if err != nil {
		t.Fatalf("NewCarrier.Open(stateless upload-archive): %v", err)
	}
	if conv.Kind() != transport.ConversationStateless {
		t.Fatalf("expected ConversationStateless, got %s", conv.Kind())
	}
	rc, err := conv.Round(ctx, transport.NewBytesRoundRequest("upload-archive", []byte("0013argument --list\n0000"), false))
	if err != nil {
		t.Fatalf("Round: %v", err)
	}
	body, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll(round): %v", err)
	}
	if string(body) != "0008ACK\n00000009\x01tar\n0000" {
		t.Fatalf("expected outer 0002 stripped from archive round, got %q", body)
	}
	if err := conv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	sawProg := false
	for _, ev := range gotEvents {
		if strings.Contains(string(ev.Message), "s3cr3t-helper") {
			t.Fatalf("helper stderr leaked secret in event: %q", ev.Message)
		}
		if ev.Kind == transport.EventProgramMessage {
			sawProg = true
		}
	}
	if !sawProg {
		t.Fatalf("expected EventProgramMessage from helper stderr, got %+v", gotEvents)
	}

	// Stateless `git-upload-archive` round ending with a band-3 error packet (`\x03...`) followed immediately by `0002` response-end!
	errBandOpts := remotehelper.DefaultCarrierOptions()
	errBandOpts.Authorizer = allowAllPrograms()
	errBandOpts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			line, _ := br.ReadString('\n')
			if line != "capabilities\n" {
				return 1
			}
			_, _ = io.WriteString(w, "stateless-connect\n\n")
			connLine, _ := br.ReadString('\n')
			if connLine != "stateless-connect git-upload-archive\n" {
				return 2
			}
			_, _ = io.WriteString(w, "\n")
			var reqBuf [64]byte
			_, _ = br.Read(reqBuf[:])
			_, _ = io.WriteString(w, "0008ACK\n0000000b\x03fatal\n0002")
			return 0
		}), nil
	})
	errConv, err := remotehelper.NewCarrier(errBandOpts).Open(ctx, transport.ServiceRequest{
		Address:        transport.MustParseAddress("myhttp::https://example.com/repo.git"),
		UserInitiated:  true,
		Service:        transport.ServiceUploadArchive,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
		SchemePolicy:   transport.AllowSchemes("myhttp"),
	})
	if err != nil {
		t.Fatalf("NewCarrier.Open(band-3 archive): %v", err)
	}
	errRC, err := errConv.Round(ctx, transport.NewBytesRoundRequest("upload-archive", []byte("0013argument --list\n0000"), false))
	if err != nil {
		_ = errConv.Close()
		t.Fatalf("Round(band-3 followed by 0002): %v", err)
	}
	errBody, rErr := io.ReadAll(errRC)
	_ = errRC.Close()
	_ = errConv.Close()
	if rErr != nil || string(errBody) != "0008ACK\n0000000b\x03fatal\n" {
		t.Fatalf("expected band-3 payload preserved before stripped 0002, got (%q, %v)", errBody, rErr)
	}

	// ReadCapabilities on a blocking non-io.Closer reader aborts deterministically on IdleTimeout and context cancellation without deadlocking!
	unblockNonCloser := make(chan struct{})
	defer close(unblockNonCloser)
	nonCloserR := nonCloserBlockingReader{unblock: unblockNonCloser}

	shortBounds := remotehelper.DefaultControlBounds()
	shortBounds.IdleTimeout = 20 * time.Millisecond
	if _, err := remotehelper.ReadCapabilities(ctx, nonCloserR, "myhelper", shortBounds); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("ReadCapabilities(non-Closer IdleTimeout) = %v, want ErrCarrierFailure", err)
	}

	cCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	longBounds := remotehelper.DefaultControlBounds()
	longBounds.IdleTimeout = 5 * time.Second
	if _, err := remotehelper.ReadCapabilities(cCtx, nonCloserR, "myhelper", longBounds); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReadCapabilities(non-Closer ctx cancel) = %v, want context.DeadlineExceeded", err)
	}
}

type nonCloserBlockingReader struct {
	unblock <-chan struct{}
}

func (r nonCloserBlockingReader) Read([]byte) (int, error) {
	<-r.unblock
	return 0, io.EOF
}
