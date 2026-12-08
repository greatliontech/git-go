package static_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/stipulator/stipulate"
)

type dumbStaticDAVTestServer struct {
	mu    sync.Mutex
	files map[string][]byte
	dirs  map[string]bool
	locks map[string]string
	seq   int
}

func newDumbStaticDAVTestServer() *dumbStaticDAVTestServer {
	return &dumbStaticDAVTestServer{
		files: make(map[string][]byte),
		dirs: map[string]bool{
			"/repo.git":            true,
			"/repo.git/info":       true,
			"/repo.git/objects":    true,
			"/repo.git/refs":       true,
			"/repo.git/refs/heads": true,
		},
		locks: make(map[string]string),
	}
}

func (s *dumbStaticDAVTestServer) put(rel string, b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	full := "/repo.git/" + strings.TrimPrefix(rel, "/")
	for d := path.Dir(full); d != "/" && d != "."; d = path.Dir(d) {
		s.dirs[d] = true
	}
	s.files[full] = bytes.Clone(b)
}

func (s *dumbStaticDAVTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	clean := strings.TrimRight(r.URL.Path, "/")
	switch r.Method {
	case http.MethodGet:
		// Return plain text (NO smart application/x-git-* media type!) to trigger HTTPStaticFallback!
		data, ok := s.files[clean]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	case "PROPFIND":
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "supportedlock") {
			w.Header().Set("Content-Type", "text/xml")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>%s/</D:href><D:propstat><D:prop><D:supportedlock><D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry></D:supportedlock></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`, clean)
			return
		}
		if !s.dirs[clean] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusMultiStatus)
		var buf bytes.Buffer
		buf.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
		fmt.Fprintf(&buf, `<D:response><D:href>%s/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, clean)
		if r.Header.Get("Depth") == "1" {
			pfx := clean + "/"
			for d := range s.dirs {
				if strings.HasPrefix(d, pfx) && !strings.Contains(strings.TrimPrefix(d, pfx), "/") {
					fmt.Fprintf(&buf, `<D:response><D:href>%s/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, d)
				}
			}
			for f := range s.files {
				if strings.HasPrefix(f, pfx) && !strings.Contains(strings.TrimPrefix(f, pfx), "/") {
					fmt.Fprintf(&buf, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, f)
				}
			}
		}
		buf.WriteString(`</D:multistatus>`)
		_, _ = w.Write(buf.Bytes())

	case "LOCK":
		s.seq++
		tok := fmt.Sprintf("opaquelocktoken:disp-%d", s.seq)
		s.locks[clean] = tok
		_, existed := s.files[clean]
		status := http.StatusOK
		if !existed {
			s.files[clean] = nil
			status = http.StatusCreated
		}
		w.Header().Set("Lock-Token", "<"+tok+">")
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock><D:timeout>Second-600</D:timeout><D:locktoken><D:href>%s</D:href></D:locktoken></D:activelock></D:lockdiscovery></D:prop>`, tok)

	case "UNLOCK":
		delete(s.locks, clean)
		w.WriteHeader(http.StatusNoContent)

	case "MKCOL":
		if s.dirs[clean] {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.dirs[clean] = true
		w.WriteHeader(http.StatusCreated)

	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		s.files[clean] = b
		w.WriteHeader(http.StatusCreated)

	case "MOVE":
		dstU, _ := url.Parse(r.Header.Get("Destination"))
		dstClean := strings.TrimRight(dstU.Path, "/")
		s.files[dstClean] = s.files[clean]
		delete(s.files, clean)
		w.WriteHeader(http.StatusCreated)

	case http.MethodDelete:
		delete(s.files, clean)
		delete(s.locks, clean)
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func TestStaticClientDispatchListRefsFetchRawIDWantWebDAVPushAndFTPRefusal(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-static-dispatch",
		"REQ-transport-client-static-result",
		"REQ-static-transport-ftp-push",
	)

	ctx := context.Background()

	src := newFakeObjectStore(object.SHA1)
	putBlob := func(body string) object.Blob {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(body))
		if err != nil {
			t.Fatal(err)
		}
		if err := src.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	putSingleFileCommit := func(name string, blob object.Blob, parents []object.Commit, ts int64, msg string) (object.Tree, object.Commit) {
		e, err := object.NewEntry(name, object.ModeRegular, blob)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := object.NewTree(ctx, object.SHA1, []object.Entry{e})
		if err != nil {
			t.Fatal(err)
		}
		sig := object.Identity{Name: "Test", Email: "t@example.com", When: object.RecordedTime{Seconds: ts}}
		c, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: tr, Parents: parents, Author: sig, Committer: sig, Message: object.NewStringContent(msg),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := src.Persist(ctx, tr, c); err != nil {
			t.Fatal(err)
		}
		return tr, c
	}

	b1 := putBlob("hello static dispatch\n")
	tr1, c1Obj := putSingleFileCommit("a.txt", b1, nil, 1700010000, "c1\n")
	c1 := c1Obj.ID()
	bUnadvObj := putBlob("unadvertised raw blob\n")
	bUnadv := bUnadvObj.ID()

	dav := newDumbStaticDAVTestServer()
	for _, id := range []object.ID{b1.ID(), tr1.ID(), c1, bUnadv} {
		o, _ := src.Object(ctx, id)
		raw, _ := object.ReadAll(ctx, o)
		z, _ := loose.EncodeBytes(o.Kind(), raw)
		rel, _ := loose.RelativePath(id)
		dav.put("objects/"+rel, z)
	}
	dav.put("HEAD", []byte("ref: refs/heads/main\n"))
	dav.put("refs/heads/main", []byte(c1.String()+"\n"))
	dav.put("info/refs", []byte(c1.String()+"\trefs/heads/main\n"))

	srv := httptest.NewServer(dav)
	defer srv.Close()

	httpOpts := transport.DefaultHTTPCarrierOptions()
	httpOpts.StaticFallback = static.NewHTTPFallbackHandler()
	httpCarrier := transport.NewHTTPCarrier(srv.Client(), httpOpts)
	ftpCarrier := static.NewFTPCarrier(static.DefaultFTPCarrierOptions())
	carriers := transport.NewCarrierSet(
		transport.CarrierEntry{Name: "http", Carrier: httpCarrier},
		transport.CarrierEntry{Name: "https", Carrier: httpCarrier},
		transport.CarrierEntry{Name: "ftp", Carrier: ftpCarrier},
		transport.CarrierEntry{Name: "ftps", Carrier: ftpCarrier},
	)

	dialOpts := transport.DefaultDialOptions()
	dialOpts.Carriers = carriers
	dialOpts.UserInitiated = true

	// 1. Static `ListRefs`: Mode == TransferModeStatic, HasVersion == false, Capabilities empty!
	listRes, err := transport.ListRefs(ctx, srv.URL+"/repo.git", dialOpts, transport.ListRefsOptions{Symrefs: true})
	if err != nil {
		t.Fatalf("ListRefs(static): %v", err)
	}
	if listRes.Mode != transport.TransferModeStatic || listRes.HasVersion || listRes.Capabilities.Len() != 0 {
		t.Fatalf("unexpected static ListResult metadata: %+v", listRes)
	}

	// 2. Static `Fetch` including unadvertised raw ID want (`bUnadv`) & zero invented pack receipts for loose objects!
	dst := newFakeObjectStore(object.SHA1)
	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Objects = dst
	fOpts.Persister = dst
	fOpts.WantIDs = []object.ID{c1, bUnadv}

	fRes, err := transport.Fetch(ctx, srv.URL+"/repo.git", dialOpts, fOpts)
	if err != nil {
		t.Fatalf("Fetch(static): %v", err)
	}
	if fRes.Mode != transport.TransferModeStatic || fRes.HasVersion || len(fRes.Receipts) != 0 || !fRes.ObjectsPublished {
		t.Fatalf("unexpected static FetchResult: %+v", fRes)
	}
	if ok, _ := dst.Has(ctx, bUnadv); !ok {
		t.Fatalf("unadvertised raw want %s not fetched via static dispatch", bUnadv)
	}

	// 3. Static WebDAV `Push`: Mode == TransferModeStatic, HasVersion == false, UnpackStatus == ""!
	b2 := putBlob("v2\n")
	_, c2Obj := putSingleFileCommit("a.txt", b2, []object.Commit{c1Obj}, 1700010010, "c2\n")
	c2 := c2Obj.ID()

	pOpts := transport.DefaultPushOptions()
	pOpts.Format = object.SHA1
	pOpts.Objects = src
	pOpts.WebDAV = transport.DefaultStaticWebDAVPushOptions()
	pOpts.WebDAV.LockOwner = "disp@example.com"
	pOpts.WebDAV.LockOwnerIsEmail = true
	pOpts.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/heads/main"),
		ExpectKind: transport.PushExpectID,
		ExpectedID: c1,
		NewID:      c2,
	}}
	pRes, err := transport.Push(ctx, srv.URL+"/repo.git", dialOpts, pOpts)
	if err != nil {
		t.Fatalf("Push(WebDAV static): %v", err)
	}
	if pRes.Mode != transport.TransferModeStatic || pRes.HasVersion || pRes.UnpackStatus != "" || len(pRes.Commands) != 1 || pRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("unexpected static PushResult: %+v", pRes)
	}

	// 4. FTP `Push` and direct `NewFTPCarrier.Open(ServiceReceivePack)` both fail immediately as ErrCarrierFailure without opening sockets!
	if _, err := transport.Push(ctx, "ftp://127.0.0.1:1/repo.git", dialOpts, pOpts); !errors.Is(err, transport.ErrCarrierFailure) || !errors.Is(err, static.ErrCarrierFailure) {
		t.Fatalf("FTP Push = %v, want transport.ErrCarrierFailure + static.ErrCarrierFailure", err)
	}
	ftpAddr, err := transport.ParseAddress("ftp://127.0.0.1:1/repo.git")
	if err != nil {
		t.Fatalf("ParseAddress(ftp): %v", err)
	}
	ftpOpenErrConv, ftpOpenErr := static.NewFTPCarrier(static.DefaultFTPCarrierOptions()).Open(ctx, transport.ServiceRequest{
		Address:        ftpAddr,
		Service:        transport.ServiceReceivePack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
		SchemePolicy:   transport.AllowSchemes("ftp", "ftps"),
		UserInitiated:  true,
	})
	if ftpOpenErrConv != nil || !errors.Is(ftpOpenErr, transport.ErrCarrierFailure) || !errors.Is(ftpOpenErr, static.ErrCarrierFailure) {
		t.Fatalf("NewFTPCarrier.Open(ServiceReceivePack) = (%v, %v), want (nil, ErrCarrierFailure+static.ErrCarrierFailure)", ftpOpenErrConv, ftpOpenErr)
	}

	// 5. Disabled FTP scheme returns ErrCarrierFailure; negative WebDAV LockTimeout fails preflight; UnpromotedDelivery respected!
	denyFTP := dialOpts
	denyFTP.SchemePolicy = transport.AllowSchemes("http", "https")
	if _, err := transport.ListRefs(ctx, "ftp://127.0.0.1:21/repo.git", denyFTP, transport.DefaultListRefsOptions()); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("disabled FTP scheme = %v, want ErrCarrierFailure", err)
	}

	badLockPush := pOpts
	badLockPush.WebDAV.LockTimeout = -1
	if _, err := transport.Push(ctx, srv.URL+"/repo.git", dialOpts, badLockPush); !errors.Is(err, transport.ErrInvalidClientRequest) {
		t.Fatalf("negative WebDAV.LockTimeout = %v, want ErrInvalidClientRequest", err)
	}

	unpromDst := newFakeObjectStore(object.SHA1)
	unpromFetch := transport.DefaultFetchOptions()
	unpromFetch.Format = object.SHA1
	unpromFetch.Objects = unpromDst
	unpromFetch.Persister = unpromDst
	unpromFetch.WantIDs = []object.ID{c2}
	unpromFetch.UnpromotedDelivery = true
	unpromFetch.EnableObjectCheck = true
	unpromStaticRes, err := transport.Fetch(ctx, srv.URL+"/repo.git", dialOpts, unpromFetch)
	if err != nil {
		t.Fatalf("static Fetch(UnpromotedDelivery): %v", err)
	}
	if unpromStaticRes.ObjectsPublished || unpromStaticRes.Quarantine == nil {
		t.Fatalf("expected unpromoted static Quarantine, got %+v", unpromStaticRes)
	}
	if ok, _ := unpromDst.Has(ctx, c2); ok {
		t.Fatal("static UnpromotedDelivery mutated live Persister!")
	}
	_ = unpromStaticRes.Quarantine.Discard()

	// 6. Static FromPromisor unfiltered fetch preserves MarkPromisor & PromisorRemote; per-command Force & ForceWithLease on WebDAV push!
	promBase := newFakeObjectStore(object.SHA1)
	promDst := promisor.WrapStore(promBase)
	promFetch := transport.DefaultFetchOptions()
	promFetch.Format = object.SHA1
	promFetch.Objects = promDst
	promFetch.Persister = promDst
	promFetch.FromPromisor = true
	promFetch.PromisorRemoteName = "static-prom"
	promFetch.WantIDs = []object.ID{c2}
	promStaticRes, err := transport.Fetch(ctx, srv.URL+"/repo.git", dialOpts, promFetch)
	if err != nil {
		t.Fatalf("static Fetch(FromPromisor): %v", err)
	}
	if !promStaticRes.MarkPromisor || promStaticRes.PromisorRemote != "static-prom" {
		t.Fatalf("static FromPromisor result = %+v, want MarkPromisor=true & PromisorRemote=static-prom", promStaticRes)
	}

	leasePush := pOpts
	leasePush.WebDAV.ForceWithLease = true
	if _, err := transport.Push(ctx, srv.URL+"/repo.git", dialOpts, leasePush); !errors.Is(err, transport.ErrCapabilityMissing) {
		t.Fatalf("static WebDAV Push(ForceWithLease) = %v, want ErrCapabilityMissing", err)
	}

	// Pure CAS non-FF branch replacement over Peer.Push / transport.Push succeeds once ExpectKind/ExpectedID matches!
	bDiverge := putBlob("diverged\n")
	_, cDivergeObj := putSingleFileCommit("a.txt", bDiverge, []object.Commit{c1Obj}, 1700010020, "diverged\n")
	cDiverge := cDivergeObj.ID()
	casPush := pOpts
	casPush.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/heads/main"),
		ExpectKind: transport.PushExpectID,
		ExpectedID: c2,
		NewID:      cDiverge,
	}}
	casRes, err := transport.Push(ctx, srv.URL+"/repo.git", dialOpts, casPush)
	if err != nil || len(casRes.Commands) != 1 || casRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("pure-CAS non-FF WebDAV Push = (%+v, %v), want applied", casRes, err)
	}

	// Non-FF branch replacement with DryRun: true leaves remote ref untouched, then DryRun: false applies!
	bDiv2 := putBlob("diverged-2\n")
	_, cDiv2Obj := putSingleFileCommit("a.txt", bDiv2, []object.Commit{c1Obj}, 1700010030, "diverged-2\n")
	cDiv2 := cDiv2Obj.ID()
	dryPush := pOpts
	dryPush.DryRun = true
	dryPush.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/heads/main"),
		ExpectKind: transport.PushExpectID,
		ExpectedID: cDiverge,
		NewID:      cDiv2,
	}}
	dryRes, err := transport.Push(ctx, srv.URL+"/repo.git", dialOpts, dryPush)
	if err != nil || len(dryRes.Commands) != 1 || dryRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("DryRun WebDAV Push = (%+v, %v)", dryRes, err)
	}
	// Remote ref must still be at cDiverge because DryRun was true!
	realPush := dryPush
	realPush.DryRun = false
	realRes, err := transport.Push(ctx, srv.URL+"/repo.git", dialOpts, realPush)
	if err != nil || len(realRes.Commands) != 1 || realRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("WebDAV Push after DryRun = (%+v, %v)", realRes, err)
	}
}
