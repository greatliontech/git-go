package transport_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPeerDialInMemoryLocalListRefsAndRecognition(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-inputs",
		"REQ-transport-client-invalid",
		"REQ-transport-client-server-options",
		"REQ-transport-client-no-repository",
		"REQ-transport-client-list-refs",
		"REQ-transport-client-memory-dialer",
		"REQ-transport-client-list",
		"REQ-transport-client-list-prefix",
		"REQ-transport-client-list-options",
		"REQ-transport-client-recognition",
		"REQ-transport-client-list-readonly",
		"REQ-transport-client-events",
		"REQ-transport-client-outcomes",
		"REQ-transport-client-error-data",
		"REQ-transport-client-precedence",
		"REQ-transport-client-live",
		"REQ-transport-client-release",
	)

	ctx := context.Background()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		repo := newServingTestRepo(format)
		cMain := repo.objs.putCommit(ctx)
		cDev := repo.objs.putCommit(ctx)
		tagID := repo.objs.putAnnotatedTag(ctx, cMain, object.KindCommit, "v1.0.0")
		repo.refs.putDirect("refs/heads/main", cMain)
		repo.refs.putDirect("refs/heads/dev", cDev)
		repo.refs.putDirect("refs/tags/v1.0.0", tagID)
		repo.refs.putSymbolic("HEAD", "refs/heads/main")

		upOpts := transport.DefaultUploadPackOptions()
		upOpts.Format = format
		upOpts.Objects = repo.objs
		upOpts.References = repo.refs
		upOpts.Features.ServerOptions = true
		upOpts.Features.LsRefsUnborn = true
		upOpts.Features.PromisorRemotes = []transport.PromisorRemoteInfo{
			{Name: "blobstore", URL: "https://cdn.example.com/blobs.git", PartialCloneFilter: "blob:none"},
		}
		if format == object.SHA256 {
			upOpts.Features.AdvertiseSHA1ObjectFormat = false
		}

		for _, mode := range []transport.ConversationKind{transport.ConversationStream, transport.ConversationStateless} {
			for _, ver := range []transport.ProtocolVersion{transport.ProtocolV0, transport.ProtocolV1, transport.ProtocolV2} {
				memOpts := transport.DefaultInMemoryDialerOptions()
				memOpts.Mode = mode
				memOpts.OfferedVersion = ver
				memOpts.Format = format
				memOpts.UploadPack = upOpts
				peer, err := transport.InMemoryDialer(ctx, memOpts)
				if err != nil {
					t.Fatalf("InMemoryDialer(%v, %v, %v): %v", format, mode, ver, err)
				}

				lOpts := transport.DefaultListRefsOptions()
				lOpts.OfferedVersion = opt.Of(ver)
				lOpts.RefPrefixes = []string{"refs/heads/m", "refs/tags/"}
				if ver == transport.ProtocolV2 {
					lOpts.ServerOptions = []string{"custom=1"}
				}
				res, err := peer.ListRefs(ctx, lOpts)
				if err != nil {
					_ = peer.Close()
					t.Fatalf("ListRefs(%v, %v, %v): %v", format, mode, ver, err)
				}
				if res.Recognition != transport.RecognitionPresent {
					t.Fatalf("Recognition = %v, want RecognitionPresent", res.Recognition)
				}
				if res.Format != format {
					t.Fatalf("Format = %v, want %v", res.Format, format)
				}
				var gotNames []string
				var sawPeeled bool
				for _, r := range res.Refs {
					gotNames = append(gotNames, r.Name.String())
					if r.Name.String() == "refs/tags/v1.0.0" && r.HasPeeled && r.PeeledID == cMain {
						sawPeeled = true
					}
				}
				wantNames := []string{"refs/heads/main", "refs/tags/v1.0.0"}
				if !slices.Equal(gotNames, wantNames) {
					t.Fatalf("filtered refs (%v,%v,%v) = %v, want %v", format, mode, ver, gotNames, wantNames)
				}
				if !sawPeeled {
					t.Fatalf("expected peeled tag target %s in (%v,%v,%v)", cMain, format, mode, ver)
				}
				if ver == transport.ProtocolV2 && len(res.PromisorRemotes) != 1 {
					t.Fatalf("expected advertised PromisorRemotes on V2, got %+v", res.PromisorRemotes)
				}

				// Verify Peer satisfies reference.Reader and reference.Scanner, including born symbolic refs!
				headVal, err := peer.Lookup(ctx, reference.MustNewName("HEAD"))
				if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/main" {
					t.Fatalf("peer.Lookup(HEAD) = (%v, %v), want symbolic -> refs/heads/main", headVal, err)
				}
				val, err := peer.Lookup(ctx, reference.MustNewName("refs/heads/main"))
				if err != nil || !val.IsDirect() || val.TargetID() != cMain {
					t.Fatalf("peer.Lookup(refs/heads/main) = (%v, %v)", val, err)
				}
				var scanned []string
				var sawSymHeadInEach bool
				if err := peer.Each(ctx, "", func(r reference.Ref) error {
					if r.Name == "HEAD" && r.Value.IsSymbolic() && r.Value.Target().String() == "refs/heads/main" {
						sawSymHeadInEach = true
					}
					if strings.HasPrefix(r.Name, "refs/heads/") {
						scanned = append(scanned, r.Name)
					}
					return nil
				}); err != nil {
					t.Fatalf("peer.Each: %v", err)
				}
				if !sawSymHeadInEach {
					t.Fatalf("peer.Each omitted symbolic value for born HEAD")
				}
				if !slices.Equal(scanned, []string{"refs/heads/dev", "refs/heads/main"}) {
					t.Fatalf("peer.Each(refs/heads/) = %v", scanned)
				}

				// Server-options on v0/v1 must fail with ErrCapabilityMissing without sending invalid wire bytes.
				if ver != transport.ProtocolV2 {
					badOpts := transport.DefaultListRefsOptions()
					badOpts.OfferedVersion = opt.Of(ver)
					badOpts.ServerOptions = []string{"x=1"}
					if _, sErr := peer.ListRefs(ctx, badOpts); !errors.Is(sErr, transport.ErrCapabilityMissing) {
						t.Fatalf("expected ErrCapabilityMissing for server-options on %v, got %v", ver, sErr)
					}
				}

				if err := peer.Close(); err != nil {
					t.Fatalf("peer.Close: %v", err)
				}
			}
		}

		// Verify Local peer listing & AllReferences symref resolution without pktline serialization!
		visibleRefs := newServingMemRefStore(format)
		visibleRefs.putSymbolic("HEAD", "refs/hidden/main")
		allRefs := newServingMemRefStore(format)
		allRefs.putSymbolic("HEAD", "refs/hidden/main")
		allRefs.putDirect("refs/hidden/main", cMain)

		localPeer, err := transport.Local(transport.LocalPeerOptions{
			Format:        format,
			Objects:       repo.objs,
			References:    visibleRefs,
			AllReferences: allRefs,
		})
		if err != nil {
			t.Fatalf("Local(%v): %v", format, err)
		}
		lRes, err := localPeer.ListRefs(ctx, transport.DefaultListRefsOptions())
		if err != nil {
			t.Fatalf("localPeer.ListRefs: %v", err)
		}
		if lRes.Mode != transport.TransferModeLocal || lRes.Recognition != transport.RecognitionPresent {
			t.Fatalf("localPeer ListResult = %+v", lRes)
		}
		var sawResolvedHiddenHead bool
		for _, r := range lRes.Refs {
			if r.Name.String() == "HEAD" && r.HasSymref && r.SymrefTarget.String() == "refs/hidden/main" && r.ID == cMain && !r.Unborn {
				sawResolvedHiddenHead = true
			}
		}
		if !sawResolvedHiddenHead {
			t.Fatalf("expected HEAD symref resolved via AllReferences on localPeer, got %+v", lRes.Refs)
		}
		_ = localPeer.Close()
	}

	// Unborn HEAD repository recognition (`RecognitionPresent` on empty unborn repo)!
	unbornRepo := newServingTestRepo(object.SHA1)
	unbornRepo.refs.putSymbolic("HEAD", "refs/heads/main")
	unbornUP := transport.DefaultUploadPackOptions()
	unbornUP.Format = object.SHA1
	unbornUP.Objects = unbornRepo.objs
	unbornUP.References = unbornRepo.refs
	unbornUP.Features.LsRefsUnborn = true
	unbornPeer, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:         transport.DefaultCarrierBounds(),
		Wire:           transport.DefaultWireLimits(),
		Mode:           transport.ConversationStateless,
		OfferedVersion: transport.ProtocolV2,
		UploadPack:     unbornUP,
	})
	if err != nil {
		t.Fatalf("InMemoryDialer(unborn): %v", err)
	}
	unbornRes, err := unbornPeer.ListRefs(ctx, transport.DefaultListRefsOptions())
	_ = unbornPeer.Close()
	if err != nil {
		t.Fatalf("ListRefs(unborn): %v", err)
	}
	if unbornRes.Recognition != transport.RecognitionPresent || len(unbornRes.Refs) != 1 || !unbornRes.Refs[0].Unborn {
		t.Fatalf("unexpected unborn ListRefs result: %+v", unbornRes)
	}

	// HTTP 404 must report RecognitionUnknown (NOT RecognitionAbsent)!
	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv404.Close()

	dialHTTP := transport.DefaultDialOptions()
	httpCarrier := transport.NewHTTPCarrier(srv404.Client(), transport.DefaultHTTPCarrierOptions())
	dialHTTP.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "http", Carrier: httpCarrier})
	dialHTTP.SchemePolicy = transport.AllowSchemes("http")
	res404, err404 := transport.ListRefs(ctx, srv404.URL+"/private.git", dialHTTP, transport.DefaultListRefsOptions())
	if !errors.Is(err404, transport.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure on HTTP 404, got %v", err404)
	}
	if res404.Recognition != transport.RecognitionUnknown {
		t.Fatalf("HTTP 404 Recognition = %v, want RecognitionUnknown", res404.Recognition)
	}

	// Explicit RepositoryAbsent carrier failure reports RecognitionAbsent!
	absentCarrier := transport.CarrierFunc(func(_ context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		cfe := transport.NewCarrierFailureError("local", transport.ConversationStream, "open", req.Address.Raw(), "directory is not a git repository", nil)
		cfe.RepositoryAbsent = true
		return nil, cfe
	})
	dialAbsent := transport.DefaultDialOptions()
	dialAbsent.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "file", Carrier: absentCarrier})
	dialAbsent.SchemePolicy = transport.AllowSchemes("file")
	resAbs, errAbs := transport.ListRefs(ctx, "file:///nonexistent/repo.git", dialAbsent, transport.DefaultListRefsOptions())
	if errAbs != nil || resAbs.Recognition != transport.RecognitionAbsent {
		t.Fatalf("RepositoryAbsent ListRefs = (%+v, %v), want RecognitionAbsent", resAbs, errAbs)
	}

	// Nil adapter, PathSyntax, Mode, & preflight precedence checks:
	var nilFetcher transport.FetcherFunc
	if _, err := nilFetcher.Fetch(ctx, transport.DefaultFetchOptions()); !errors.Is(err, transport.ErrInvalidClientRequest) {
		t.Fatalf("nil FetcherFunc = %v, want ErrInvalidClientRequest", err)
	}
	var nilPusher transport.PusherFunc
	if _, err := nilPusher.Push(ctx, transport.DefaultPushOptions()); !errors.Is(err, transport.ErrInvalidClientRequest) {
		t.Fatalf("nil PusherFunc = %v, want ErrInvalidClientRequest", err)
	}
	// NewInMemoryCarrier rejects ConversationUnknown (`0`) identically to InMemoryDialer!
	zeroModeCarrier := transport.NewInMemoryCarrier(transport.InMemoryDialerOptions{})
	addr, _ := transport.ParseAddressWithSyntax("memory://in-process/repo.git", transport.PathSyntaxPOSIX)
	if _, err := zeroModeCarrier.Open(ctx, transport.ServiceRequest{Address: addr, Service: transport.ServiceUploadPack}); !errors.Is(err, transport.ErrInvalidClientRequest) {
		t.Fatalf("NewInMemoryCarrier(Mode=0) = %v, want ErrInvalidClientRequest", err)
	}
	// PathSyntax validation & explicit PathSyntaxPOSIX (`0`) honored without ambient override!
	badSyntaxDial := transport.DefaultDialOptions()
	badSyntaxDial.PathSyntax = transport.PathSyntax(99)
	if _, err := transport.Dial(ctx, "https://example.com/r.git", badSyntaxDial); !errors.Is(err, transport.ErrInvalidClientRequest) {
		t.Fatalf("invalid PathSyntax = %v, want ErrInvalidClientRequest", err)
	}
	var seenAddr transport.Address
	posixDial := transport.DefaultDialOptions()
	posixDial.PathSyntax = transport.PathSyntaxPOSIX
	posixDial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name: "ssh",
		Carrier: transport.CarrierFunc(func(_ context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
			seenAddr = req.Address
			return nil, transport.NewCarrierFailureError("ssh", transport.ConversationStream, "open", req.Address.Raw(), "stop", nil)
		}),
	})
	_, _ = transport.ListRefs(ctx, "C:repo.git", posixDial, transport.DefaultListRefsOptions())
	if seenAddr.Scheme() != "ssh" || seenAddr.Host() != "C" {
		t.Fatalf("PathSyntaxPOSIX parsed C:repo.git as scheme=%q host=%q, want ssh/C", seenAddr.Scheme(), seenAddr.Host())
	}

	// Preflight precedence: invalid WireLimits in ListRefs precedes cancelled context!
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	badDial := transport.DefaultDialOptions()
	badDial.OfferedVersion = transport.ProtocolVersion(99)
	if _, err := transport.Dial(cancelledCtx, "memory://x", badDial); !errors.Is(err, transport.ErrInvalidClientRequest) {
		t.Fatalf("preflight precedence on invalid OfferedVersion + cancelled ctx = %v, want ErrInvalidClientRequest", err)
	}
	badList := transport.DefaultListRefsOptions()
	badList.Wire.MaxTotalBytes = -1
	if _, err := transport.ListRefs(cancelledCtx, "https://example.com/r.git", transport.DefaultDialOptions(), badList); !errors.Is(err, transport.ErrInvalidClientRequest) {
		t.Fatalf("ListRefs preflight precedence on negative WireLimits + cancelled ctx = %v, want ErrInvalidClientRequest", err)
	}

	// Plain zero `ListRefsOptions{}` (`Wire: WireLimits{}`) enforces literal 0 packet budget!
	zeroWirePeer, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:         transport.DefaultCarrierBounds(),
		Wire:           transport.DefaultWireLimits(),
		Mode:           transport.ConversationStateless,
		OfferedVersion: transport.ProtocolV2,
		UploadPack:     unbornUP,
	})
	if err != nil {
		t.Fatalf("InMemoryDialer(zeroWirePeer): %v", err)
	}
	_, zeroWireErr := zeroWirePeer.ListRefs(ctx, transport.ListRefsOptions{Service: transport.ServiceUploadPack})
	_ = zeroWirePeer.Close()
	if !errors.Is(zeroWireErr, transport.ErrProtocol) {
		t.Fatalf("zero WireLimits{} ListRefs = %v, want ErrProtocol (literal 0 packet bound)", zeroWireErr)
	}
}

func TestPeerObjectInfoAndSizeFetcher(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-object-info",
		"REQ-transport-client-object-info-batch",
		"REQ-transport-client-server-options",
		"REQ-transport-client-outcomes",
	)

	ctx := context.Background()
	repo := newServingTestRepo(object.SHA1)
	b1 := repo.objs.putBlob(ctx, "alpha-payload")
	b2 := repo.objs.putBlob(ctx, "bravo-longer-payload")
	c1 := repo.objs.putCommit(ctx)
	repo.refs.putDirect("refs/heads/main", c1)
	missingID := testSHA1ID(0x77)

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = repo.objs
	upOpts.References = repo.refs
	upOpts.IDPolicy = transport.IDPolicyAnythingInStore
	upOpts.Features.ObjectInfo = true
	upOpts.Features.ObjectInfoSize = true
	upOpts.Features.ObjectInfoType = true
	upOpts.Features.ServerOptions = true

	peer, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:         transport.DefaultCarrierBounds(),
		Wire:           transport.DefaultWireLimits(),
		Mode:           transport.ConversationStream,
		OfferedVersion: transport.ProtocolV2,
		UploadPack:     upOpts,
	})
	if err != nil {
		t.Fatalf("InMemoryDialer: %v", err)
	}
	defer func() { _ = peer.Close() }()

	// Empty IDs returns empty result without sending an object-info command (`REQ-transport-client-object-info-batch`).
	emptyOpts := transport.DefaultObjectInfoOptions()
	emptyOpts.Format = object.SHA1
	emptyOpts.WantType = true
	emptyRes, err := peer.ObjectInfo(ctx, emptyOpts)
	if err != nil || len(emptyRes.Items) != 0 {
		t.Fatalf("empty ObjectInfo = (%+v, %v)", emptyRes, err)
	}

	// Multi-ID batch preserves exact caller order and marks unavailable IDs cleanly!
	batchOpts := transport.DefaultObjectInfoOptions()
	batchOpts.Format = object.SHA1
	batchOpts.IDs = []object.ID{b2, missingID, b1, c1}
	batchOpts.WantType = true
	batchOpts.ServerOptions = []string{"trace=1"}
	infoRes, err := peer.ObjectInfo(ctx, batchOpts)
	if err != nil {
		t.Fatalf("ObjectInfo(batch): %v", err)
	}
	if len(infoRes.Items) != 4 {
		t.Fatalf("len(Items) = %d, want 4", len(infoRes.Items))
	}
	if !infoRes.Items[0].Available || infoRes.Items[0].Size != uint64(len("bravo-longer-payload")) || infoRes.Items[0].Kind != object.KindBlob {
		t.Fatalf("Items[0] = %+v", infoRes.Items[0])
	}
	if infoRes.Items[1].Available || infoRes.Items[1].ID != missingID {
		t.Fatalf("Items[1] (missing) = %+v", infoRes.Items[1])
	}
	if !infoRes.Items[2].Available || infoRes.Items[2].Size != uint64(len("alpha-payload")) || infoRes.Items[2].Kind != object.KindBlob {
		t.Fatalf("Items[2] = %+v", infoRes.Items[2])
	}
	if !infoRes.Items[3].Available || infoRes.Items[3].Kind != object.KindCommit {
		t.Fatalf("Items[3] = %+v", infoRes.Items[3])
	}

	// NewPeerSizeFetcher adapts Peer.ObjectInfo directly to promisor.SizeFetcher!
	var sf promisor.SizeFetcher = transport.NewPeerSizeFetcher(peer)
	sizes, err := sf.FetchSizes(ctx, b1, b2)
	if err != nil {
		t.Fatalf("FetchSizes: %v", err)
	}
	if sizes[b1] != uint64(len("alpha-payload")) || sizes[b2] != uint64(len("bravo-longer-payload")) {
		t.Fatalf("FetchSizes = %v", sizes)
	}
	sizesWithMissing, err := sf.FetchSizes(ctx, b1, missingID)
	if err != nil {
		t.Fatalf("FetchSizes(with missing) = %v", err)
	}
	if _, hasMissing := sizesWithMissing[missingID]; hasMissing || sizesWithMissing[b1] != uint64(len("alpha-payload")) {
		t.Fatalf("FetchSizes(with missing) = %v, want b1 present and missingID omitted", sizesWithMissing)
	}

	// Protocol v0 peer must reject ObjectInfo with ErrCapabilityMissing!
	v0Peer, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds:         transport.DefaultCarrierBounds(),
		Wire:           transport.DefaultWireLimits(),
		Mode:           transport.ConversationStateless,
		OfferedVersion: transport.ProtocolV0,
		UploadPack:     upOpts,
	})
	if err != nil {
		t.Fatalf("InMemoryDialer(v0): %v", err)
	}
	defer func() { _ = v0Peer.Close() }()
	v0OI := transport.DefaultObjectInfoOptions()
	v0OI.Format = object.SHA1
	v0OI.IDs = []object.ID{b1}
	if _, err := v0Peer.ObjectInfo(ctx, v0OI); !errors.Is(err, transport.ErrCapabilityMissing) {
		t.Fatalf("ObjectInfo on v0 = %v, want ErrCapabilityMissing", err)
	}
}

func TestPromisorAcceptanceAndAutoFilterRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-promisor-inputs",
		"REQ-transport-client-promisor-unknown",
		"REQ-transport-client-promisor-known",
		"REQ-transport-client-promisor-fields",
		"REQ-transport-client-promisor-store",
		"REQ-transport-client-promisor-effects",
		"REQ-transport-client-fetch-filter-auto",
	)

	var notices []string
	sink := transport.EventSinkFunc(func(ev transport.Event) {
		notices = append(notices, string(ev.Message))
	})

	// 1. Unknown remote accepted via AllowURLs auto-name generation (`promisor-...` + `-1..-31` collision cap at 32),
	// while empty-URL configured entries do NOT occupy candidate names and adversarial URL spoofing/traversal is rejected!
	baseAuto := "promisor-cdn-example-com-8443-org-blobs"
	preExisting := []transport.ConfiguredPromisorRemote{
		{Name: "empty-url-entry", URL: ""},
		{Name: baseAuto, URL: "https://other.example.com/taken.git"},
	}
	accOpts := transport.DefaultPromisorAcceptOptions()
	accOpts.GlobCompiler = wildmatch.Compiler()
	accOpts.AllowURLs = []transport.PromisorAllowURLRule{
		{URLPattern: "https://*.example.com:8443/org/*"},
		{LocalName: "empty-url-entry", URLPattern: "https://trusted.example.com/allowed/*"},
	}
	accOpts.Events = sink

	res := transport.EvaluatePromisorAcceptance(
		[]transport.PromisorRemoteInfo{
			// Adversarial SSRF / authority spoofing via query `@`: MUST be rejected!
			{Name: "ssrf-query", URL: "https://evil.example?x=@trusted.example.com/allowed/repo.git"},
			// Adversarial dot-segment path traversal: MUST be rejected!
			{Name: "dot-dot", URL: "https://trusted.example.com/allowed/../../private/repo.git"},
			// Adversarial `%2f` encoded slash traversal & malformed `%ZZ` escape: MUST be rejected!
			{Name: "pct-slash", URL: "https://trusted.example.com/allowed/..%2f..%2fprivate/repo.git"},
			{Name: "bad-pct", URL: "https://trusted.example.com/allowed/%ZZ/repo.git"},
			// Invalid ports & invalid leading scheme char: MUST be rejected!
			{Name: "port-zero", URL: "https://trusted.example.com:0/allowed/repo.git"},
			{Name: "port-huge", URL: "https://trusted.example.com:99999/allowed/repo.git"},
			{Name: "bad-scheme", URL: "+https://trusted.example.com/allowed/repo.git"},
			// Valid match on `empty-url-entry` (must NOT treat empty-URL entry as occupied!):
			{Name: "srv-allowed", URL: "https://trusted.example.com:0443/allowed/repo.git"},
			// Valid match with occupied `baseAuto` -> selects `baseAuto-1`:
			{Name: "srv-cdn", URL: "https://cdn.example.com:8443/org/blobs.git/", PartialCloneFilter: "blob:none", Token: "tok-1"},
		},
		preExisting,
		accOpts,
	)
	if len(res.Accepted) != 2 {
		t.Fatalf("Accepted = %+v, want [srv-allowed, srv-cdn] with all adversarial URLs rejected", res.Accepted)
	}
	if res.Accepted[0].LocalName != "empty-url-entry" || !res.Accepted[0].AutoCreated {
		t.Fatalf("empty-URL entry must be reusable as unoccupied name, got %+v", res.Accepted[0])
	}
	if res.Accepted[1].LocalName != baseAuto+"-1" || !res.Accepted[1].AutoCreated {
		t.Fatalf("unexpected auto-created promisor remote: %+v", res.Accepted[1])
	}
	if !slices.Equal(res.ReplyNames, []string{"srv-allowed", "srv-cdn"}) {
		t.Fatalf("ReplyNames = %v", res.ReplyNames)
	}
	wantEdits := []transport.ProposedPromisorEdit{
		{RemoteName: "empty-url-entry", Field: transport.PromisorConfigURL, Value: "https://trusted.example.com:0443/allowed/repo.git"},
		{RemoteName: "empty-url-entry", Field: transport.PromisorConfigPromisor, Value: "true"},
		{RemoteName: "empty-url-entry", Field: transport.PromisorConfigAdvertisedAs, Value: "srv-allowed"},
		{RemoteName: baseAuto + "-1", Field: transport.PromisorConfigURL, Value: "https://cdn.example.com:8443/org/blobs.git/"},
		{RemoteName: baseAuto + "-1", Field: transport.PromisorConfigPromisor, Value: "true"},
		{RemoteName: baseAuto + "-1", Field: transport.PromisorConfigAdvertisedAs, Value: "srv-cdn"},
	}
	if !slices.Equal(res.ProposedEdits, wantEdits) {
		t.Fatalf("ProposedEdits = %+v, want %+v", res.ProposedEdits, wantEdits)
	}

	// 2. Cap at 32 names (`base` + `-1`..`-31` all occupied by different URLs -> dropped with notice!).
	var full32 []transport.ConfiguredPromisorRemote
	full32 = append(full32, transport.ConfiguredPromisorRemote{Name: baseAuto, URL: "https://other.example.com/0"})
	for i := 1; i < 32; i++ {
		full32 = append(full32, transport.ConfiguredPromisorRemote{
			Name: baseAuto + "-" + fmt.Sprintf("%d", i),
			URL:  "https://other.example.com/x",
		})
	}
	notices = nil
	resCapped := transport.EvaluatePromisorAcceptance(
		[]transport.PromisorRemoteInfo{{Name: "srv-cdn", URL: "https://cdn.example.com:8443/org/blobs.git/"}},
		full32,
		accOpts,
	)
	if len(resCapped.Accepted) != 0 || len(notices) == 0 {
		t.Fatalf("expected cap-at-32 rejection with notice, got accepted=%+v notices=%v", resCapped.Accepted, notices)
	}

	// 2b. Custom PromisorNameGenerator seam: valid custom name accepted, invalid name or typed-nil func rejected with notice.
	customOpts := accOpts
	customOpts.NameGenerator = transport.PromisorNameGeneratorFunc(func(rawURL string) (string, bool) {
		return "custom-cdn", true
	})
	customRes := transport.EvaluatePromisorAcceptance(
		[]transport.PromisorRemoteInfo{{Name: "srv-cdn", URL: "https://cdn.example.com:8443/org/blobs.git/"}},
		nil,
		customOpts,
	)
	if len(customRes.Accepted) != 1 || customRes.Accepted[0].LocalName != "custom-cdn" {
		t.Fatalf("custom NameGenerator = %+v, want LocalName=custom-cdn", customRes.Accepted)
	}
	badNameOpts := accOpts
	badNameOpts.NameGenerator = transport.PromisorNameGeneratorFunc(func(string) (string, bool) {
		return "-invalid..name", true
	})
	notices = nil
	badNameRes := transport.EvaluatePromisorAcceptance(
		[]transport.PromisorRemoteInfo{{Name: "srv-cdn", URL: "https://cdn.example.com:8443/org/blobs.git/"}},
		nil,
		badNameOpts,
	)
	if len(badNameRes.Accepted) != 0 || len(notices) == 0 {
		t.Fatalf("invalid custom NameGenerator output must be rejected with notice, got accepted=%+v notices=%v", badNameRes.Accepted, notices)
	}
	nilGenOpts := accOpts
	nilGenOpts.NameGenerator = transport.PromisorNameGeneratorFunc(nil)
	notices = nil
	nilGenRes := transport.EvaluatePromisorAcceptance(
		[]transport.PromisorRemoteInfo{{Name: "srv-cdn", URL: "https://cdn.example.com:8443/org/blobs.git/"}},
		nil,
		nilGenOpts,
	)
	if len(nilGenRes.Accepted) != 0 || len(notices) == 0 {
		t.Fatalf("typed-nil PromisorNameGeneratorFunc must fail name derivation with notice, got accepted=%+v notices=%v", nilGenRes.Accepted, notices)
	}
	if defName, ok := transport.DefaultPromisorNameGenerator().GeneratePromisorName("https://cdn.example.com:8443/org/blobs.git/"); !ok || defName != baseAuto {
		t.Fatalf("DefaultPromisorNameGenerator = (%q, %v), want (%q, true)", defName, ok, baseAuto)
	}

	// 3. Policy All for unknown remote checks EACH field independently against ANY configured remote (`REQ-transport-client-promisor-fields`)!
	allFieldOpts := transport.DefaultPromisorAcceptOptions()
	allFieldOpts.Policy = transport.PromisorAcceptAll
	allFieldOpts.CheckFields = []transport.PromisorField{
		transport.PromisorFieldPartialCloneFilter,
		transport.PromisorFieldToken,
	}
	splitCfg := []transport.ConfiguredPromisorRemote{
		{Name: "p-filter", URL: "https://a.example.com/r.git", Promisor: true, PartialCloneFilter: "blob:none"},
		{Name: "p-token", URL: "https://b.example.com/r.git", Promisor: true, Token: "shared-tok"},
	}
	splitRes := transport.EvaluatePromisorAcceptance(
		[]transport.PromisorRemoteInfo{
			{Name: "unknown-both-match", URL: "https://c.example.com/r.git", PartialCloneFilter: "blob:none", Token: "shared-tok"},
			{Name: "unknown-bad-token", URL: "https://d.example.com/r.git", PartialCloneFilter: "blob:none", Token: "wrong-tok"},
		},
		splitCfg,
		allFieldOpts,
	)
	if len(splitRes.Accepted) != 1 || splitRes.Accepted[0].AdvertisedName != "unknown-both-match" {
		t.Fatalf("independent CheckFields under PromisorAcceptAll = %+v", splitRes.Accepted)
	}

	// 4. Known remote under KnownURL + SHA-256 StoreFields (`REQ-transport-client-promisor-known`, `fields`, `store`).
	sha256SparseOID := "sparse:oid=" + testSHA256ID(0x42).String()
	sha1SparseOID := "sparse:oid=" + testSHA1ID(0x42).String()
	knownCfg := []transport.ConfiguredPromisorRemote{
		{Name: "origin.lfs", URL: "https://store.example.com/r.git", PartialCloneFilter: "blob:none", Token: "old-tok"},
		{Name: "bad-sha1-on-sha256", URL: "https://store.example.com/r2.git", Promisor: true, Token: "t"},
		{Name: "ordinary-non-promisor", URL: "https://store.example.com/ordinary.git", Promisor: false},
	}
	knownOpts := transport.DefaultPromisorAcceptOptions()
	knownOpts.Format = object.SHA256
	knownOpts.Policy = transport.PromisorAcceptKnownURL
	knownOpts.StoreFields = []transport.PromisorField{transport.PromisorFieldToken, transport.PromisorFieldPartialCloneFilter}
	knownOpts.Events = sink

	knownRes := transport.EvaluatePromisorAcceptance(
		[]transport.PromisorRemoteInfo{
			{Name: "origin.lfs", URL: "https://store.example.com/r.git", PartialCloneFilter: sha256SparseOID, Token: "new-tok"},
			{Name: "bad-sha1-on-sha256", URL: "https://store.example.com/r2.git", PartialCloneFilter: sha1SparseOID, Token: "t"},
			// Ordinary non-promisor remote MUST NOT be accepted as a known promisor under KnownURL!
			{Name: "ordinary-non-promisor", URL: "https://store.example.com/ordinary.git", Token: "leak"},
		},
		knownCfg,
		knownOpts,
	)
	if len(knownRes.Accepted) != 2 {
		t.Fatalf("knownRes.Accepted = %+v", knownRes.Accepted)
	}
	wantKnownEdits := []transport.ProposedPromisorEdit{
		{RemoteName: "origin.lfs", Field: transport.PromisorConfigToken, Value: "new-tok"},
		{RemoteName: "origin.lfs", Field: transport.PromisorConfigPartialCloneFilter, Value: sha256SparseOID},
	}
	if !slices.Equal(knownRes.ProposedEdits, wantKnownEdits) {
		t.Fatalf("knownRes.ProposedEdits = %+v, want %+v (SHA-256 sparse:oid accepted, SHA-1 sparse:oid rejected)", knownRes.ProposedEdits, wantKnownEdits)
	}

	// Reusing an existing ordinary non-promisor remote via AllowURLs promotes it (`promisor=true`, `advertisedAs`) without re-proposing URL or StoreFields!
	reuseOpts := transport.DefaultPromisorAcceptOptions()
	reuseOpts.AllowURLs = []transport.PromisorAllowURLRule{{LocalName: "ordinary-non-promisor", URLPattern: "https://store.example.com/ordinary.git"}}
	reuseOpts.StoreFields = []transport.PromisorField{transport.PromisorFieldToken}
	reuseRes := transport.EvaluatePromisorAcceptance(
		[]transport.PromisorRemoteInfo{{Name: "ordinary-non-promisor", URL: "https://store.example.com/ordinary.git", Token: "tok"}},
		knownCfg,
		reuseOpts,
	)
	wantReuseEdits := []transport.ProposedPromisorEdit{
		{RemoteName: "ordinary-non-promisor", Field: transport.PromisorConfigPromisor, Value: "true"},
		{RemoteName: "ordinary-non-promisor", Field: transport.PromisorConfigAdvertisedAs, Value: "ordinary-non-promisor"},
	}
	if len(reuseRes.Accepted) != 1 || reuseRes.Accepted[0].AutoCreated || !slices.Equal(reuseRes.ProposedEdits, wantReuseEdits) {
		t.Fatalf("reuse ordinary remote = (%+v, %+v), want %+v", reuseRes.Accepted, reuseRes.ProposedEdits, wantReuseEdits)
	}

	// 5. ResolveAutoFilterSpec (`REQ-transport-client-fetch-filter-auto`):
	notices = nil
	combSpec, ok := transport.ResolveAutoFilterSpec(object.SHA1, []transport.AcceptedPromisorRemote{
		{AdvertisedName: "p1", Filter: "auto"},
		{AdvertisedName: "p2", Filter: "not-a-valid-filter"},
		{AdvertisedName: "p3", Filter: "blob:limit=1024"},
		{AdvertisedName: "p4", Filter: "tree:1"},
	}, sink)
	if !ok || !strings.HasPrefix(combSpec, "combine:") {
		t.Fatalf("ResolveAutoFilterSpec = (%q, %v), want combine:...", combSpec, ok)
	}
	if len(notices) < 2 {
		t.Fatalf("expected notices for recursive 'auto' and invalid filter, got %v", notices)
	}

	// 6. Rapid property: Policy None without AllowURLs never accepts any advertised remote or proposes edits!
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 5).Draw(rt, "n")
		var adv []transport.PromisorRemoteInfo
		for range n {
			adv = append(adv, transport.PromisorRemoteInfo{
				Name:               rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "name"),
				URL:                "https://example.com/" + rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "path"),
				PartialCloneFilter: "blob:none",
			})
		}
		out := transport.EvaluatePromisorAcceptance(adv, knownCfg, transport.DefaultPromisorAcceptOptions())
		if len(out.Accepted) != 0 || len(out.ReplyNames) != 0 || len(out.ProposedEdits) != 0 {
			rt.Fatalf("DefaultPromisorAcceptOptions (Policy=None) accepted %+v", out)
		}
	})
}

func TestInMemoryCarrierRedactionAndEvents(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-events",
		"REQ-transport-client-error-data",
	)

	ctx := context.Background()
	rawErrPkt := mustPktData("ERR failure\t  for url=https://alice:s3cr3t@example.com/repo.git?token=qsec#fsec and //bob:pw2@cdn.example.com/p\r\n")
	conv, srv := transport.NewInMemoryStream(transport.ServiceUploadPack)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = srv.Writer().Write(rawErrPkt)
		_ = srv.Close()
	}()
	_ = bytes.Buffer{}
	_ = pktline.KindFlush
	var gotEvents []transport.Event
	lOpts := transport.DefaultListRefsOptions()
	lOpts.Events = transport.EventSinkFunc(func(ev transport.Event) {
		gotEvents = append(gotEvents, ev)
	})
	_, err := transport.ListRefsConversation(ctx, conv, object.SHA1, lOpts)
	_ = conv.Close()
	<-done
	if !errors.Is(err, transport.ErrRemote) {
		t.Fatalf("expected ErrRemote, got %v", err)
	}
	var remErr *transport.RemoteError
	if !errors.As(err, &remErr) || remErr == nil {
		t.Fatalf("expected *RemoteError, got %T (%v)", err, err)
	}
	for _, secret := range []string{"s3cr3t", "qsec", "fsec", "pw2"} {
		for _, surface := range []string{
			err.Error(),
			remErr.Message,
			string(remErr.Raw),
			fmt.Sprintf("%#v", remErr),
		} {
			if strings.Contains(surface, secret) {
				t.Fatalf("secret %q leaked in %q", secret, surface)
			}
		}
	}
	// Verify EventRemoteError was emitted with exact whitespace (`\t`, `  `, `\r`) preserved!
	if len(gotEvents) != 1 || gotEvents[0].Kind != transport.EventRemoteError {
		t.Fatalf("gotEvents = %+v, want 1 EventRemoteError", gotEvents)
	}
	msgStr := string(gotEvents[0].Message)
	if !strings.Contains(msgStr, "failure\t  for url=https://example.com/repo.git?token=REDACTED and //cdn.example.com/p\r") {
		t.Fatalf("EventRemoteError message mutated whitespace or failed inline redaction: %q", msgStr)
	}

	// Local() infers Format from AllReferences alone and rejects Objects vs AllReferences format mismatch!
	allOnlyRefs := newServingMemRefStore(object.SHA256)
	pAllOnly, err := transport.Local(transport.LocalPeerOptions{AllReferences: allOnlyRefs})
	if err != nil || pAllOnly.Format() != object.SHA256 {
		t.Fatalf("Local(AllReferences only) = (%v, %v), want SHA256", pAllOnly, err)
	}
	_ = pAllOnly.Close()
	if _, mErr := transport.Local(transport.LocalPeerOptions{
		Objects:       newServingMemObjectStore(object.SHA1),
		AllReferences: allOnlyRefs,
	}); !errors.Is(mErr, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch on SHA1 Objects + SHA256 AllReferences, got %v", mErr)
	}
}
