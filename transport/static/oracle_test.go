//go:build gitgo_oracle

package static_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

type fsWebDAVHandler struct {
	mu     sync.Mutex
	root   string
	prefix string
	locks  map[string]string
	seq    int
}

func newFSWebDAVHandler(root, prefix string) *fsWebDAVHandler {
	return &fsWebDAVHandler{
		root:   root,
		prefix: strings.TrimRight(prefix, "/"),
		locks:  make(map[string]string),
	}
}

func (h *fsWebDAVHandler) toFSPath(urlPath string) (string, bool) {
	clean := strings.TrimRight(urlPath, "/")
	if clean == h.prefix {
		return h.root, true
	}
	if !strings.HasPrefix(clean, h.prefix+"/") {
		return "", false
	}
	rel := strings.TrimPrefix(clean, h.prefix+"/")
	joined := filepath.Join(h.root, filepath.FromSlash(rel))
	relBack, err := filepath.Rel(h.root, joined)
	if err != nil || strings.HasPrefix(relBack, "..") {
		return "", false
	}
	return joined, true
}

func (h *fsWebDAVHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()

	fsPath, ok := h.toFSPath(r.URL.Path)
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	cleanURLPath := strings.TrimRight(r.URL.Path, "/")

	switch r.Method {
	case http.MethodGet:
		data, err := os.ReadFile(fsPath)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	case "PROPFIND":
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "supportedlock") {
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>%s/</D:href><D:propstat><D:prop><D:supportedlock><D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry></D:supportedlock></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`, cleanURLPath)
			return
		}
		st, err := os.Stat(fsPath)
		if err != nil || !st.IsDir() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		var buf bytes.Buffer
		buf.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
		fmt.Fprintf(&buf, `<D:response><D:href>%s/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, cleanURLPath)
		if r.Header.Get("Depth") == "1" {
			ents, _ := os.ReadDir(fsPath)
			for _, e := range ents {
				if e.IsDir() {
					fmt.Fprintf(&buf, `<D:response><D:href>%s/%s/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, cleanURLPath, e.Name())
				} else {
					fmt.Fprintf(&buf, `<D:response><D:href>%s/%s</D:href><D:propstat><D:prop><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, cleanURLPath, e.Name())
				}
			}
		}
		buf.WriteString(`</D:multistatus>`)
		_, _ = w.Write(buf.Bytes())

	case "LOCK":
		h.seq++
		tok := fmt.Sprintf("opaquelocktoken:fs-%d", h.seq)
		h.locks[cleanURLPath] = tok
		_, statErr := os.Stat(fsPath)
		status := http.StatusOK
		if os.IsNotExist(statErr) {
			_ = os.MkdirAll(filepath.Dir(fsPath), 0o755)
			_ = os.WriteFile(fsPath, nil, 0o644)
			status = http.StatusCreated
		}
		w.Header().Set("Lock-Token", "<"+tok+">")
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock><D:timeout>Second-600</D:timeout><D:locktoken><D:href>%s</D:href></D:locktoken></D:activelock></D:lockdiscovery></D:prop>`, tok)

	case "UNLOCK":
		delete(h.locks, cleanURLPath)
		w.WriteHeader(http.StatusNoContent)

	case "MKCOL":
		if _, err := os.Stat(fsPath); err == nil {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := os.MkdirAll(fsPath, 0o755); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)

	case http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		if err := os.MkdirAll(filepath.Dir(fsPath), 0o755); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if err := os.WriteFile(fsPath, data, 0o644); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)

	case "MOVE":
		dstU, err := url.Parse(r.Header.Get("Destination"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		dstFS, ok := h.toFSPath(dstU.Path)
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = os.MkdirAll(filepath.Dir(dstFS), 0o755)
		if err := os.Rename(fsPath, dstFS); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)

	case http.MethodDelete:
		_ = os.Remove(fsPath)
		delete(h.locks, cleanURLPath)
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func TestOracleStaticDumbHTTPFetchAlternatesAndWebDAVPushInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-static-transport-open",
		"REQ-static-transport-refs",
		"REQ-static-transport-head",
		"REQ-static-transport-format",
		"REQ-static-transport-recognition",
		"REQ-static-transport-packs",
		"REQ-static-transport-observation",
		"REQ-static-transport-transfer-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t, testoracle.WithEnv("GIT_ALLOW_PROTOCOL", "file"))

	// 1. Native `git http-backend` with `GIT_SMART_HTTP=0` + `git update-server-info` + alternates (SHA-1 & SHA-256)!
	for _, fmtKind := range []object.Format{object.SHA1, object.SHA256} {
		rootDir := filepath.Join(t.TempDir(), "http-root-"+fmtKind.String())
		altBare := filepath.Join(rootDir, "alt.git")
		childBare := filepath.Join(rootDir, "child.git")
		work := filepath.Join(t.TempDir(), "work-"+fmtKind.String())

		h.Run(ctx, "", "init", "--bare", "--object-format="+fmtKind.String(), "--initial-branch=main", altBare)
		h.Run(ctx, "", "init", "--object-format="+fmtKind.String(), "--initial-branch=main", work)

		_ = os.WriteFile(filepath.Join(work, "base.txt"), []byte("shared base in alternate\n"), 0o600)
		h.Run(ctx, work, "add", "base.txt")
		h.Run(ctx, work, "commit", "-m", "base")
		h.Run(ctx, work, "push", altBare, "refs/heads/main:refs/heads/main")
		h.Run(ctx, altBare, "repack", "-a", "-d")
		h.Run(ctx, altBare, "update-server-info")

		// Clone `--shared` so childBare has `objects/info/alternates` borrowing from alt.git!
		h.Run(ctx, "", "clone", "--bare", "--shared", altBare, childBare)

		_ = os.WriteFile(filepath.Join(work, "child.txt"), []byte("child commit loose\n"), 0o600)
		h.Run(ctx, work, "add", "child.txt")
		h.Run(ctx, work, "commit", "-m", "child")
		h.Run(ctx, work, "tag", "-a", "-m", "tag v1", "v1.0")
		childTipHex := h.RunTrimmed(ctx, work, "rev-parse", "HEAD")
		childTipID, _ := object.ParseID(fmtKind, childTipHex)
		tagHex := h.RunTrimmed(ctx, work, "rev-parse", "refs/tags/v1.0")
		tagID, _ := object.ParseID(fmtKind, tagHex)

		// Push child commit + annotated tag into childBare WITHOUT repacking so child objects are loose while base is packed in alt.git!
		h.Run(ctx, work, "push", childBare, "refs/heads/main:refs/heads/main", "refs/tags/v1.0:refs/tags/v1.0")
		h.Run(ctx, childBare, "update-server-info")
		// Now set relative `../../alt.git/objects\n` in `objects/info/alternates` for dumb HTTP!
		if err := os.WriteFile(filepath.Join(childBare, "objects", "info", "alternates"), []byte("../../alt.git/objects\n"), 0o644); err != nil {
			t.Fatalf("WriteFile(alternates): %v", err)
		}

		// Serve via real native `git http-backend` CGI with `GIT_SMART_HTTP=0`!
		cgiSrv := httptest.NewServer(&cgi.Handler{
			Path: h.Binary(),
			Args: []string{"http-backend"},
			Env: []string{
				"GIT_PROJECT_ROOT=" + rootDir,
				"GIT_HTTP_EXPORT_ALL=1",
				"GIT_SMART_HTTP=0",
			},
		})
		defer cgiSrv.Close()

		budget, err := static.NewBudgetTracker(static.DefaultBounds().MaxConcurrent)
		if err != nil {
			t.Fatalf("NewBudgetTracker: %v", err)
		}
		tOpts := static.DefaultHTTPPathTreeOptions()
		tOpts.BaseURL = cgiSrv.URL + "/child.git"
		tOpts.RedirectMode = transport.RedirectAlways
		tOpts.URLPolicy = urlpolicy.AllowAll()
		tOpts.Budget = budget
		httpTree, err := static.NewHTTPPathTree(tOpts)
		if err != nil {
			t.Fatalf("NewHTTPPathTree: %v", err)
		}

		openOpts := static.DefaultOpenOptions()
		openOpts.Format = fmtKind
		openOpts.BaseURL = httpTree.BaseURL()
		openOpts.RedirectMode = transport.RedirectAlways
		openOpts.URLPolicy = urlpolicy.AllowAll()
		openOpts.AlternateOpener = static.AlternateOpenerFunc(func(_ context.Context, altBase string, origin urlpolicy.Origin) (static.PathReader, error) {
			ao := static.DefaultHTTPPathTreeOptions()
			ao.BaseURL = altBase
			ao.Origin = origin
			ao.RedirectMode = transport.RedirectAlways
			ao.URLPolicy = urlpolicy.AllowAll()
			ao.Budget = budget
			return static.NewHTTPPathTree(ao)
		})

		view, err := static.Open(ctx, httpTree, openOpts)
		if err != nil {
			t.Fatalf("[%s] OpenStatic against native git http-backend(GIT_SMART_HTTP=0): %v", fmtKind, err)
		}
		if !view.Recognized() || view.Format() != fmtKind {
			t.Fatalf("[%s] unexpected StaticView metadata: fmt=%v recognized=%v", fmtKind, view.Format(), view.Recognized())
		}
		peeled, hasPeeled := view.PeeledID(reference.MustNewName("refs/tags/v1.0"))
		if !hasPeeled || peeled != childTipID {
			t.Fatalf("[%s] PeeledID(v1.0) = (%s, %v), want (%s, true)", fmtKind, peeled, hasPeeled, childTipID)
		}

		dstMain := newFakeObjectStore(fmtKind)
		dstStage := newFakeObjectStore(fmtKind)
		dstOverlay, err := multi.NewStagingOverlay(dstMain, dstStage)
		if err != nil {
			t.Fatalf("NewStagingOverlay: %v", err)
		}
		fOpts := static.DefaultFetchOptions()
		fOpts.View = view
		fOpts.Format = fmtKind
		fOpts.Quarantine = dstOverlay
		fOpts.Wants = []object.ID{childTipID, tagID}

		fRes, err := static.Fetch(ctx, fOpts)
		if err != nil {
			t.Fatalf("[%s] static.Fetch from native dumb HTTP + alternate: %v", fmtKind, err)
		}
		if !fRes.Published || len(fRes.PackReceipts) != 1 || len(view.Observations()) == 0 {
			t.Fatalf("[%s] unexpected FetchResult: %+v", fmtKind, fRes)
		}
		if ok, _ := dstMain.Has(ctx, childTipID); !ok {
			t.Fatalf("[%s] missing fetched tip %s", fmtKind, childTipID)
		}
	}

	// 2. `static.PushWebDAV` into a real native `git init --bare` repository verified by `git fsck --full` & `git show-ref`!
	barePushDir := filepath.Join(t.TempDir(), "webdav-bare.git")
	h.Run(ctx, "", "init", "--bare", "--initial-branch=main", barePushDir)
	h.Run(ctx, barePushDir, "update-server-info")

	davSrv := httptest.NewServer(newFSWebDAVHandler(barePushDir, "/webdav-bare.git"))
	defer davSrv.Close()

	b1 := mustTestBlob(t, object.SHA1, "hello native webdav\n")
	t1 := mustTestTree(t, object.SHA1, "hello.txt", b1)
	c1 := mustTestCommit(t, object.SHA1, t1, "initial webdav commit\n")
	tag1 := mustTestTag(t, object.SHA1, c1, "v1.0", "annotated v1.0\n")
	localStore := newFakeObjectStore(object.SHA1, b1, t1, c1, tag1)

	wOpts := static.DefaultWebDAVTreeOptions()
	wOpts.HTTP.BaseURL = davSrv.URL + "/webdav-bare.git"
	davTree, err := static.NewWebDAVTree(wOpts)
	if err != nil {
		t.Fatalf("NewWebDAVTree: %v", err)
	}

	pOpts := static.DefaultPushOptions()
	pOpts.Tree = davTree
	pOpts.Format = object.SHA1
	pOpts.LocalObjects = localStore
	pOpts.LockOwner = "oracle@example.com"
	pOpts.LockOwnerIsEmail = true
	pOpts.Specs = []static.PushSpec{
		{SourceID: c1.ID(), RemoteRef: "refs/heads/main"},
		{SourceID: tag1.ID(), RemoteRef: "refs/tags/v1.0"},
	}
	if _, err := static.PushWebDAV(ctx, pOpts); err != nil {
		t.Fatalf("PushWebDAV to native bare repo: %v", err)
	}

	// Verify with native `git fsck --full` and `git show-ref`!
	h.Run(ctx, barePushDir, "fsck", "--full")
	showRef := h.RunTrimmed(ctx, barePushDir, "show-ref")
	if !strings.Contains(showRef, c1.ID().String()+" refs/heads/main") || !strings.Contains(showRef, tag1.ID().String()+" refs/tags/v1.0") {
		t.Fatalf("unexpected native git show-ref after PushWebDAV:\n%s", showRef)
	}
}
