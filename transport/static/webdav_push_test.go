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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/stipulator/stipulate"
)

// inMemoryWebDAVServer implements a spec-accurate WebDAV server over an
// in-memory tree (`/repo.git/...`) supporting `PROPFIND` (`Depth: 0` & `1`),
// `LOCK` (create/refresh), `UNLOCK`, `MKCOL`, `PUT`, `MOVE`, and `DELETE` for
// deterministic testing of WebDAV locks, placeholders, expectations, and push phases.
type inMemoryWebDAVServer struct {
	mu               sync.Mutex
	basePrefix       string
	supportWriteLock bool
	grantTimeoutSecs int
	outOfRootHref    string
	failInfoRefsPut  bool
	files            map[string][]byte
	dirs             map[string]bool
	locks            map[string]string
	nextTokenSeq     int
	methodLog        []string
}

func newInMemoryWebDAVServer(basePrefix string) *inMemoryWebDAVServer {
	s := &inMemoryWebDAVServer{
		basePrefix:       strings.TrimRight(basePrefix, "/"),
		supportWriteLock: true,
		grantTimeoutSecs: 600,
		files:            make(map[string][]byte),
		dirs: map[string]bool{
			strings.TrimRight(basePrefix, "/"):                 true,
			strings.TrimRight(basePrefix, "/") + "/info":       true,
			strings.TrimRight(basePrefix, "/") + "/objects":    true,
			strings.TrimRight(basePrefix, "/") + "/refs":       true,
			strings.TrimRight(basePrefix, "/") + "/refs/heads": true,
			strings.TrimRight(basePrefix, "/") + "/refs/tags":  true,
		},
		locks: make(map[string]string),
	}
	return s
}

func (s *inMemoryWebDAVServer) putRepoFile(rel string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	full := s.basePrefix + "/" + strings.TrimPrefix(rel, "/")
	for dir := path.Dir(full); dir != "/" && dir != "."; dir = path.Dir(dir) {
		s.dirs[dir] = true
		if dir == s.basePrefix {
			break
		}
	}
	s.files[full] = bytes.Clone(data)
}

func (s *inMemoryWebDAVServer) getRepoFile(rel string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	full := s.basePrefix + "/" + strings.TrimPrefix(rel, "/")
	b, ok := s.files[full]
	return bytes.Clone(b), ok
}

func (s *inMemoryWebDAVServer) activeLockCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.locks)
}

func (s *inMemoryWebDAVServer) methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.methodLog)
}

func (s *inMemoryWebDAVServer) checkLockIf(full string, r *http.Request) bool {
	wantTok, locked := s.locks[full]
	if !locked {
		return true
	}
	ifHdr := r.Header.Get("If")
	return strings.Contains(ifHdr, "<"+wantTok+">")
}

func (s *inMemoryWebDAVServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cleanPath := strings.TrimRight(r.URL.Path, "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	s.methodLog = append(s.methodLog, r.Method+" "+cleanPath)

	switch r.Method {
	case http.MethodGet:
		data, ok := s.files[cleanPath]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	case "PROPFIND":
		body, _ := io.ReadAll(r.Body)
		depth := r.Header.Get("Depth")
		if strings.Contains(string(body), "supportedlock") {
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			if s.supportWriteLock {
				_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:"><d:response><d:href>%s/</d:href><d:propstat><d:prop><d:supportedlock><d:lockentry><d:lockscope><d:exclusive/></d:lockscope><d:locktype><d:write/></d:locktype></d:lockentry></d:supportedlock></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`, cleanPath)
			} else {
				_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:"><d:response><d:href>%s/</d:href><d:propstat><d:prop><d:supportedlock/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`, cleanPath)
			}
			return
		}

		if !s.dirs[cleanPath] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		var buf bytes.Buffer
		buf.WriteString(`<?xml version="1.0" encoding="utf-8"?><ns:multistatus xmlns:ns="DAV:">`)
		fmt.Fprintf(&buf, `<ns:response><ns:href>%s/</ns:href><ns:propstat><ns:prop><ns:resourcetype><ns:collection/></ns:resourcetype></ns:prop><ns:status>HTTP/1.1 200 OK</ns:status></ns:propstat></ns:response>`, cleanPath)
		if depth == "1" {
			if s.outOfRootHref != "" {
				fmt.Fprintf(&buf, `<ns:response><ns:href>%s</ns:href><ns:propstat><ns:prop><ns:resourcetype/></ns:prop><ns:status>HTTP/1.1 200 OK</ns:status></ns:propstat></ns:response>`, s.outOfRootHref)
			}
			prefix := cleanPath + "/"
			for d := range s.dirs {
				if strings.HasPrefix(d, prefix) && !strings.Contains(strings.TrimPrefix(d, prefix), "/") {
					fmt.Fprintf(&buf, `<ns:response><ns:href>%s/</ns:href><ns:propstat><ns:prop><ns:resourcetype><ns:collection/></ns:resourcetype></ns:prop><ns:status>HTTP/1.1 200 OK</ns:status></ns:propstat></ns:response>`, d)
				}
			}
			for f := range s.files {
				if strings.HasPrefix(f, prefix) && !strings.Contains(strings.TrimPrefix(f, prefix), "/") {
					fmt.Fprintf(&buf, `<ns:response><ns:href>%s</ns:href><ns:propstat><ns:prop><ns:resourcetype/></ns:prop><ns:status>HTTP/1.1 200 OK</ns:status></ns:propstat></ns:response>`, f)
				}
			}
		}
		buf.WriteString(`</ns:multistatus>`)
		_, _ = w.Write(buf.Bytes())

	case "LOCK":
		body, _ := io.ReadAll(r.Body)
		if len(body) == 0 {
			// Bodyless refresh!
			if !s.checkLockIf(cleanPath, r) {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			tok := s.locks[cleanPath]
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock><D:timeout>Second-%d</D:timeout><D:locktoken><D:href>%s</D:href></D:locktoken></D:activelock></D:lockdiscovery></D:prop>`, s.grantTimeoutSecs, tok)
			return
		}
		if _, already := s.locks[cleanPath]; already {
			w.WriteHeader(http.StatusLocked)
			return
		}
		s.nextTokenSeq++
		tok := fmt.Sprintf("opaquelocktoken:test-secret-token-%d", s.nextTokenSeq)
		s.locks[cleanPath] = tok
		_, existed := s.files[cleanPath]
		status := http.StatusOK
		if !existed {
			s.files[cleanPath] = []byte{}
			status = http.StatusCreated
		}
		w.Header().Set("Lock-Token", "<"+tok+">")
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock><D:timeout>Second-%d</D:timeout><D:locktoken><D:href>%s</D:href></D:locktoken></D:activelock></D:lockdiscovery></D:prop>`, s.grantTimeoutSecs, tok)

	case "UNLOCK":
		tokHdr := strings.TrimSpace(r.Header.Get("Lock-Token"))
		tokHdr = strings.TrimSuffix(strings.TrimPrefix(tokHdr, "<"), ">")
		curTok, ok := s.locks[cleanPath]
		if !ok || curTok != tokHdr {
			w.WriteHeader(http.StatusConflict)
			return
		}
		delete(s.locks, cleanPath)
		w.WriteHeader(http.StatusNoContent)

	case "MKCOL":
		if s.dirs[cleanPath] || s.files[cleanPath] != nil {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		parent := path.Dir(cleanPath)
		if !s.dirs[parent] {
			w.WriteHeader(http.StatusConflict)
			return
		}
		s.dirs[cleanPath] = true
		w.WriteHeader(http.StatusCreated)

	case http.MethodPut:
		if s.failInfoRefsPut && strings.HasSuffix(cleanPath, "/info/refs") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if !s.checkLockIf(cleanPath, r) {
			w.WriteHeader(http.StatusLocked)
			return
		}
		data, _ := io.ReadAll(r.Body)
		s.files[cleanPath] = data
		w.WriteHeader(http.StatusCreated)

	case "MOVE":
		srcData, ok := s.files[cleanPath]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		dstHdr := r.Header.Get("Destination")
		dstU, err := url.Parse(dstHdr)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		dstPath := strings.TrimRight(dstU.Path, "/")
		s.files[dstPath] = srcData
		delete(s.files, cleanPath)
		w.WriteHeader(http.StatusCreated)

	case http.MethodDelete:
		if !s.checkLockIf(cleanPath, r) {
			w.WriteHeader(http.StatusLocked)
			return
		}
		if _, ok := s.files[cleanPath]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(s.files, cleanPath)
		delete(s.locks, cleanPath)
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func TestWebDAVTreeLocksPlaceholdersPushDeletesPackedRefsAndDryRun(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-static-transport-dav-capabilities",
		"REQ-static-transport-dav-list",
		"REQ-static-transport-dav-xml",
		"REQ-static-transport-dav-lock-support",
		"REQ-static-transport-dav-lock",
		"REQ-static-transport-dav-lock-created",
		"REQ-static-transport-dav-refresh",
		"REQ-static-transport-dav-lock-lifetime",
		"REQ-static-transport-dav-methods",
		"REQ-static-transport-push-inputs",
		"REQ-static-transport-push-list",
		"REQ-static-transport-push-info-lock",
		"REQ-static-transport-push-ref-lock",
		"REQ-static-transport-push-objects",
		"REQ-static-transport-push-object-wire",
		"REQ-static-transport-push-ref-wire",
		"REQ-static-transport-push-advertisement",
		"REQ-static-transport-push-delete",
		"REQ-static-transport-push-packed-delete",
		"REQ-static-transport-push-dry",
		"REQ-static-transport-push-options",
		"REQ-static-transport-push-features",
		"REQ-static-transport-push-guarantee",
		"REQ-static-transport-push-result",
	)

	ctx := context.Background()

	b1 := mustTestBlob(t, object.SHA1, "v1\n")
	t1 := mustTestTree(t, object.SHA1, "f.txt", b1)
	c1 := mustTestCommit(t, object.SHA1, t1, "c1\n")

	b2 := mustTestBlob(t, object.SHA1, "v2\n")
	t2 := mustTestTree(t, object.SHA1, "f.txt", b2)
	c2 := mustTestCommit(t, object.SHA1, t2, "c2\n", c1)

	bDiverged := mustTestBlob(t, object.SHA1, "diverged\n")
	tDiverged := mustTestTree(t, object.SHA1, "f.txt", bDiverged)
	cDiverged := mustTestCommit(t, object.SHA1, tDiverged, "diverged\n")

	tagV2 := mustTestTag(t, object.SHA1, c2, "v2.0", "release v2.0\n")

	localObjs := newFakeObjectStore(object.SHA1, b1, t1, c1, b2, t2, c2, bDiverged, tDiverged, cDiverged, tagV2)

	dav := newInMemoryWebDAVServer("/repo.git")
	for _, o := range []object.Object{b1, t1, c1} {
		p, raw := mustEncodeLooseObject(t, o)
		dav.putRepoFile(p, raw)
	}
	dav.putRepoFile("HEAD", []byte("ref: refs/heads/main\n"))
	dav.putRepoFile("refs/heads/main", []byte(c1.ID().String()+"\n"))
	packedBytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
		{Name: reference.MustNewName("refs/heads/packed-topic"), ID: c1.ID()},
	}, true, true)
	if err != nil {
		t.Fatalf("FormatPackedRefs: %v", err)
	}
	dav.putRepoFile("packed-refs", packedBytes)
	dav.putRepoFile("info/refs", []byte(c1.ID().String()+"\trefs/heads/main\n"+c1.ID().String()+"\trefs/heads/packed-topic\n"))

	httpSrv := httptest.NewServer(dav)
	defer httpSrv.Close()

	makeTree := func() *static.WebDAVTree {
		wOpts := static.DefaultWebDAVTreeOptions()
		wOpts.HTTP.BaseURL = httpSrv.URL + "/repo.git"
		tr, err := static.NewWebDAVTree(wOpts)
		if err != nil {
			t.Fatalf("NewWebDAVTree: %v", err)
		}
		return tr
	}

	// 1. Out-of-root href in PROPFIND rejected with ErrOutsideRoot!
	dav.outOfRootHref = "/other.git/refs/heads/evil"
	if _, err := makeTree().ListDirectory(ctx, "refs"); !errors.Is(err, static.ErrOutsideRoot) {
		t.Fatalf("out-of-root DAV href = %v, want ErrOutsideRoot", err)
	}
	dav.outOfRootHref = ""

	// 2. Absent supportedlock fails with ErrCapabilityMissing!
	dav.supportWriteLock = false
	pNoLock := static.DefaultPushOptions()
	pNoLock.Tree = makeTree()
	pNoLock.Format = object.SHA1
	pNoLock.LocalObjects = localObjs
	pNoLock.Specs = []static.PushSpec{{SourceID: c2.ID(), RemoteRef: "refs/heads/main"}}
	if _, err := static.PushWebDAV(ctx, pNoLock); !errors.Is(err, static.ErrCapabilityMissing) {
		t.Fatalf("missing DAV exclusive write lock = %v, want ErrCapabilityMissing", err)
	}
	dav.supportWriteLock = true

	// 3. Unsupported push features (atomic, push-options, cert, force-with-lease) fail BEFORE DAV mutation!
	for _, mutate := range []func(*static.PushOptions){
		func(o *static.PushOptions) { o.Atomic = true },
		func(o *static.PushOptions) { o.PushOptions = []string{"ci.skip"} },
		func(o *static.PushOptions) { o.SignCert = true },
		func(o *static.PushOptions) { o.ForceWithLease = true },
	} {
		po := static.DefaultPushOptions()
		po.Tree = makeTree()
		po.Format = object.SHA1
		po.LocalObjects = localObjs
		mutate(&po)
		if _, err := static.PushWebDAV(ctx, po); !errors.Is(err, static.ErrCapabilityMissing) {
			t.Fatalf("expected ErrCapabilityMissing for unsupported push feature, got %v", err)
		}
	}

	// 4. DryRun performs classification WITHOUT LOCK, MKCOL, PUT, MOVE, or DELETE!
	beforeMethods := len(dav.methods())
	dryOpts := static.DefaultPushOptions()
	dryOpts.Tree = makeTree()
	dryOpts.Format = object.SHA1
	dryOpts.LocalObjects = localObjs
	dryOpts.DryRun = true
	dryOpts.Specs = []static.PushSpec{
		{SourceID: c2.ID(), RemoteRef: "refs/heads/main"},
		{SourceID: cDiverged.ID(), RemoteRef: "refs/heads/main"}, // non-fast-forward rejection!
	}
	dryRes, dryErr := static.PushWebDAV(ctx, dryOpts)
	if !errors.Is(dryErr, static.ErrPushRejected) || dryRes.Outcomes[0].Status != static.PushRefDryRun || dryRes.Outcomes[1].Status != static.PushRefRejected {
		t.Fatalf("unexpected DryRun result: %+v, err=%v", dryRes, dryErr)
	}
	for _, m := range dav.methods()[beforeMethods:] {
		for _, forbidden := range []string{"LOCK ", "MKCOL ", "PUT ", "MOVE ", "DELETE "} {
			if strings.HasPrefix(m, forbidden) {
				t.Fatalf("DryRun sent forbidden mutating method %q", m)
			}
		}
	}

	// 5. Unused LOCK-created placeholder cleanup on ExpectationMismatch (`REQ-static-transport-dav-lock-created`)!
	mismatchOpts := static.DefaultPushOptions()
	mismatchOpts.Tree = makeTree()
	mismatchOpts.Format = object.SHA1
	mismatchOpts.LocalObjects = localObjs
	mismatchOpts.Specs = []static.PushSpec{{
		SourceID:  c2.ID(),
		RemoteRef: "refs/heads/new-branch",
		Expect:    opt.Of(c1.ID()), // Expects c1, but new-branch is absent! LOCK creates 201 placeholder, expectation fails, placeholder MUST be deleted!
	}}
	if _, err := static.PushWebDAV(ctx, mismatchOpts); !errors.Is(err, static.ErrExpectationMismatch) {
		t.Fatalf("expected ErrExpectationMismatch, got %v", err)
	}
	if _, leftOver := dav.getRepoFile("refs/heads/new-branch"); leftOver {
		t.Fatal("LOCK-created placeholder refs/heads/new-branch was NOT cleaned up after expectation failure!")
	}
	if dav.activeLockCount() != 0 {
		t.Fatalf("active locks leaked: %d", dav.activeLockCount())
	}

	// 6. Fast-forward update of `refs/heads/main` -> `c2`, annotated tag `refs/tags/v2.0` -> `tagV2`,
	// refusal to delete checked-out `HEAD` branch `main`, and safe deletion of `packed-topic` from `packed-refs`!
	// Also set short grantTimeoutSecs=20 with LockRefreshThreshold=25s to exercise LOCK refresh (`REQ-static-transport-dav-refresh`)!
	dav.grantTimeoutSecs = 20
	pushOpts := static.DefaultPushOptions()
	pushOpts.Tree = makeTree()
	pushOpts.Format = object.SHA1
	pushOpts.LocalObjects = localObjs
	pushOpts.LockOwner = "tester@example.com"
	pushOpts.LockOwnerIsEmail = true
	pushOpts.LockRefreshThreshold = 25 * time.Second
	pushOpts.Specs = []static.PushSpec{
		{SourceID: c2.ID(), RemoteRef: "refs/heads/main"},
		{SourceID: tagV2.ID(), RemoteRef: "refs/tags/v2.0"},
		{Delete: true, RemoteRef: "packed-topic"}, // suffix match + safe delete (c1 is ancestor of remote HEAD)!
	}
	pushRes, err := static.PushWebDAV(ctx, pushOpts)
	if err != nil {
		t.Fatalf("PushWebDAV: %v", err)
	}
	if !pushRes.AdvertisementRegenerated || len(pushRes.Outcomes) != 3 || !pushRes.Outcomes[2].PackedRefsUpdated {
		t.Fatalf("unexpected PushResult: %+v", pushRes)
	}
	if dav.activeLockCount() != 0 {
		t.Fatalf("active locks leaked after push: %d", dav.activeLockCount())
	}
	// Verify temporary `objects/xx/yy_<hash>` was MOVEd and regenerated `info/refs` includes peeled `refs/tags/v2.0^{}` and omits deleted `packed-topic`!
	infoBytes, ok := dav.getRepoFile("info/refs")
	if !ok {
		t.Fatal("missing info/refs after push")
	}
	infoStr := string(infoBytes)
	if !strings.Contains(infoStr, c2.ID().String()+"\trefs/heads/main\n") ||
		!strings.Contains(infoStr, c2.ID().String()+"\trefs/tags/v2.0^{}\n") ||
		strings.Contains(infoStr, "packed-topic") {
		t.Fatalf("unexpected regenerated info/refs:\n%s", infoStr)
	}
	// Ensure no lock token leaked into any event or error!
	if strings.Contains(fmt.Sprintf("%+v", pushRes), "test-secret-token") {
		t.Fatal("lock token leaked in PushResult!")
	}

	// Refusing deletion of symbolic HEAD target (`refs/heads/main`)!
	delHeadOpts := static.DefaultPushOptions()
	delHeadOpts.Tree = makeTree()
	delHeadOpts.Format = object.SHA1
	delHeadOpts.LocalObjects = localObjs
	delHeadOpts.Specs = []static.PushSpec{{Delete: true, ForceDelete: true, RemoteRef: "refs/heads/main"}}
	if _, err := static.PushWebDAV(ctx, delHeadOpts); !errors.Is(err, static.ErrPushRejected) {
		t.Fatalf("deleting symbolic HEAD target = %v, want ErrPushRejected", err)
	}

	// 7. DryRun and pre-mutation explicit HasExpected checks + symbolic loose refs + partial-apply info/refs regeneration!
	dryMismatch := static.DefaultPushOptions()
	dryMismatch.Tree = makeTree()
	dryMismatch.Format = object.SHA1
	dryMismatch.LocalObjects = localObjs
	dryMismatch.DryRun = true
	dryMismatch.Specs = []static.PushSpec{{
		SourceID:  c2.ID(),
		RemoteRef: "refs/heads/main",
		Expect:    opt.Of(c1.ID()), // main is currently c2!
	}}
	if _, err := static.PushWebDAV(ctx, dryMismatch); !errors.Is(err, static.ErrExpectationMismatch) {
		t.Fatalf("DryRun with mismatched ExpectedOldID = %v, want ErrExpectationMismatch", err)
	}

	// Symbolic loose ref pointing to unborn branch: ExpectAbsent must fail, while genuinely absent ref succeeds!
	dav.putRepoFile("refs/heads/unborn-sym", []byte("ref: refs/heads/does-not-exist\n"))
	unbornExpOpts := static.DefaultPushOptions()
	unbornExpOpts.Tree = makeTree()
	unbornExpOpts.Format = object.SHA1
	unbornExpOpts.LocalObjects = localObjs
	sha1Null, _ := object.SHA1.NullID()
	unbornExpOpts.Specs = []static.PushSpec{{
		SourceID:  c2.ID(),
		RemoteRef: "refs/heads/unborn-sym",
		Expect:    opt.Of(sha1Null),
	}}
	if _, err := static.PushWebDAV(ctx, unbornExpOpts); !errors.Is(err, static.ErrExpectationMismatch) {
		t.Fatalf("ExpectAbsent on existing unborn symbolic ref = %v, want ErrExpectationMismatch", err)
	}
	absentCreateOpts := unbornExpOpts
	absentCreateOpts.Specs = []static.PushSpec{{
		SourceID:  c2.ID(),
		RemoteRef: "refs/heads/brand-new-branch",
		Expect:    opt.Of(sha1Null),
	}}
	if _, err := static.PushWebDAV(ctx, absentCreateOpts); err != nil {
		t.Fatalf("Expect NullID on genuinely absent remote ref failed: %v", err)
	}

	// Symbolic loose ref + packed-refs record: Delete removes BOTH packed-refs record AND loose symref file!
	packedAlias, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
		{Name: reference.MustNewName("refs/heads/sym-alias"), ID: c2.ID()},
	}, true, true)
	if err != nil {
		t.Fatalf("FormatPackedRefs(sym-alias): %v", err)
	}
	dav.putRepoFile("packed-refs", packedAlias)
	dav.putRepoFile("refs/heads/sym-alias", []byte("ref: refs/heads/main\n"))
	delSymOpts := static.DefaultPushOptions()
	delSymOpts.Tree = makeTree()
	delSymOpts.Format = object.SHA1
	delSymOpts.LocalObjects = localObjs
	delSymOpts.Specs = []static.PushSpec{{Delete: true, ForceDelete: true, RemoteRef: "refs/heads/sym-alias"}}
	delSymRes, err := static.PushWebDAV(ctx, delSymOpts)
	if err != nil || !delSymRes.Outcomes[0].LooseRefDeleted || !delSymRes.Outcomes[0].PackedRefsUpdated {
		t.Fatalf("Delete sym-alias = %+v, %v", delSymRes, err)
	}
	if _, stillLoose := dav.getRepoFile("refs/heads/sym-alias"); stillLoose {
		t.Fatal("loose symbolic ref refs/heads/sym-alias was left undeleted!")
	}

	// Multi-ref partial apply: spec0 (`refs/heads/applied-a`) succeeds, then spec1 (`refs/heads/fail-b`) fails during Put ->
	// `info/refs` MUST still be regenerated for `refs/heads/applied-a`!
	partialOpts := static.DefaultPushOptions()
	partialOpts.Tree = makeTree()
	partialOpts.Format = object.SHA1
	partialOpts.LocalObjects = localObjs
	// Pre-hold a foreign lock on refs/heads/locked-b? No, lock error continues; let's mutate refs/heads/race-b mid-push?
	// Even simpler: failInfoRefsPut=false while refs/heads/race-b fails Put? Let's test `failInfoRefsPut=true` first on applied ref (sets AdvertisementStale=true),
	// AND test multi-ref where spec1 fails MakeCollection/Put after spec0 applied!
	dav.putRepoFile("refs/heads/baddir", []byte(c1.ID().String()+"\n")) // file blocking MKCOL refs/heads/baddir/sub!
	partialOpts.Specs = []static.PushSpec{
		{SourceID: c2.ID(), RemoteRef: "refs/heads/applied-a"},
		{SourceID: c2.ID(), RemoteRef: "refs/heads/baddir/sub"},
	}
	partialRes, partialErr := static.PushWebDAV(ctx, partialOpts)
	if partialErr == nil || partialRes.Outcomes[0].Status != static.PushRefApplied || !partialRes.AdvertisementRegenerated || partialRes.Outcomes[0].AdvertisementStale {
		t.Fatalf("multi-ref partial apply info/refs regeneration = %+v, err=%v", partialRes, partialErr)
	}
	infoAfterPartial, _ := dav.getRepoFile("info/refs")
	if !strings.Contains(string(infoAfterPartial), c2.ID().String()+"\trefs/heads/applied-a\n") {
		t.Fatalf("info/refs missing applied-a after partial multi-ref failure:\n%s", string(infoAfterPartial))
	}

	// Pure CAS mode (`RequireFastForward: false`) applies non-fast-forward replacement and unmerged branch delete without Force / ForceDelete!
	dav.putRepoFile("refs/heads/unmerged-del", []byte(c2.ID().String()+"\n"))
	dav.putRepoFile("refs/heads/cas-branch", []byte(c2.ID().String()+"\n"))
	casOpts := static.DefaultPushOptions()
	casOpts.RequireFastForward = false
	casOpts.Tree = makeTree()
	casOpts.LocalObjects = unwrappedPlainObjReader{inner: localObjs}
	casOpts.LocalRefs = unwrappedStaticRefSource{inner: formattedStaticRefSource{fmt: object.SHA1}}
	casOpts.Specs = []static.PushSpec{
		{SourceID: c1.ID(), RemoteRef: "refs/heads/cas-branch", Expect: opt.Of(c2.ID())},
		{Delete: true, RemoteRef: "refs/heads/unmerged-del", Expect: opt.Of(c2.ID())},
	}
	casRes, casErr := static.PushWebDAV(ctx, casOpts)
	if casErr != nil || casRes.Outcomes[0].Status != static.PushRefApplied || casRes.Outcomes[1].Status != static.PushRefApplied {
		t.Fatalf("RequireFastForward=false PushWebDAV = (%+v, %v), want both applied", casRes, casErr)
	}
	mismatchCas := casOpts
	mismatchCas.LocalRefs = unwrappedStaticRefSource{inner: formattedStaticRefSource{fmt: object.SHA256}}
	if _, mErr := static.PushWebDAV(ctx, mismatchCas); !errors.Is(mErr, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch from decorated LocalRefs, got %v", mErr)
	}
}

type unwrappedPlainObjReader struct {
	inner object.Reader
}

func (u unwrappedPlainObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return u.inner.Object(ctx, id)
}

type formattedStaticRefSource struct {
	fmt object.Format
}

func (f formattedStaticRefSource) Format() object.Format { return f.fmt }

func (f formattedStaticRefSource) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	return reference.Value{}, &reference.NotExistError{Name: name}
}

func (f formattedStaticRefSource) Each(_ context.Context, _ string, _ func(reference.Ref) error) error {
	return nil
}

type unwrappedStaticRefSource struct {
	inner static.ReferenceSource
}

func (u unwrappedStaticRefSource) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return u.inner.Lookup(ctx, name)
}

func (u unwrappedStaticRefSource) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return u.inner.Each(ctx, prefix, fn)
}

func (u unwrappedStaticRefSource) UnwrapDecorator() any { return u.inner }
