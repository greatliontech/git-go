//go:build gitgo_oracle

package remote_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

func runRemoteOracleHTTPBackendCGI(ctx context.Context, h *testoracle.Harness, projectRoot string, w http.ResponseWriter, r *http.Request) {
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

func TestOracleRemoteFetchPushPrefetchAndBackfillWithNativeGit(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-native",
		"REQ-transport-client-prefetch",
		"REQ-remote-promised-fetch",
		"REQ-remote-backfill-batches",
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

		workSrc := filepath.Join(t.TempDir(), "work-src-"+tc.name)
		h.Run(ctx, "", "init", "--object-format="+tc.name, "--initial-branch=main", workSrc)
		h.Run(ctx, workSrc, "config", "user.name", "Oracle Author")
		h.Run(ctx, workSrc, "config", "user.email", "oracle@example.com")

		var commitIDs []object.ID
		var blob0ID object.ID
		for i := range 4 {
			p := filepath.Join(workSrc, "file-"+strconv.Itoa(i)+".txt")
			payload := []byte("oracle line " + strconv.Itoa(i) + "\n")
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
				blob0ID = bid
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

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			runRemoteOracleHTTPBackendCGI(ctx, h, projectRoot, w, r)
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

		remDef := remote.Default()
		remDef.Name = "origin"
		remDef.FetchURLs = []string{srvURL}
		remDef.FetchSpecs = []refspec.Spec{
			mustParseSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, tc.fmt),
		}
		remDef.Prune = true
		remDef.TagMode = settings.TagsAuto
		remDef.FollowRemoteHEAD = settings.FollowRemoteHeadCreate

		// 1. `ExecuteFetch` against native `git http-backend`!
		remLocal := newTestRepo(tc.fmt)
		rfOpts := remote.DefaultFetchOptions()
		rfOpts.Format = tc.fmt
		rfOpts.Remote = remDef
		rfOpts.Dial = dialV2
		rfOpts.Objects = remLocal.objs
		rfOpts.Persister = remLocal.objs
		rfOpts.LocalReferences = remLocal.refs
		rfOpts.Updater = remLocal.refs
		rfOpts.Committer = object.Identity{Name: "Oracle", Email: "o@example.com", When: object.RecordedTime{Seconds: 1700500000}}

		if _, err := remote.ExecuteFetch(ctx, rfOpts); err != nil {
			ts.Close()
			t.Fatalf("[%s] ExecuteFetch: %v", tc.name, err)
		}
		if v, err := remLocal.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); err != nil || v.TargetID() != commitIDs[3] {
			ts.Close()
			t.Fatalf("[%s] origin/main = (%v, %v), want %s", tc.name, v, err, commitIDs[3])
		}
		if v, err := remLocal.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/HEAD")); err != nil || !v.IsSymbolic() || v.Target().String() != "refs/remotes/origin/main" {
			ts.Close()
			t.Fatalf("[%s] origin/HEAD = (%v, %v)", tc.name, v, err)
		}

		// 2. `Prefetch` against native `git http-backend`!
		pfOpts := remote.DefaultPrefetchOptions()
		pfOpts.Format = tc.fmt
		pfOpts.Remotes = []remote.Remote{remDef}
		pfOpts.Dial = dialV2
		pfOpts.Objects = remLocal.objs
		pfOpts.Persister = remLocal.objs
		pfOpts.LocalReferences = remLocal.refs
		pfOpts.Updater = remLocal.refs
		if _, err := remote.Prefetch(ctx, pfOpts); err != nil {
			ts.Close()
			t.Fatalf("[%s] Prefetch: %v", tc.name, err)
		}
		if v, err := remLocal.refs.Lookup(ctx, reference.MustNewName("refs/prefetch/remotes/origin/main")); err != nil || v.TargetID() != commitIDs[3] {
			ts.Close()
			t.Fatalf("[%s] prefetch main = (%v, %v)", tc.name, v, err)
		}

		// 3. `blob:none` partial fetch + `NewPromisorFetcher` + `Backfill` against native `git http-backend`!
		promBack := newTestMemObjectStore(tc.fmt)
		promWrap := promisor.WrapStore(promBack)
		promRefs := newTestMemRefStoreForFormat(tc.fmt)
		partialOpts := remote.DefaultFetchOptions()
		partialOpts.Format = tc.fmt
		partialOpts.Remote = remDef
		partialOpts.Dial = dialV2
		partialOpts.Transfer.FilterSpec = "blob:none"
		partialOpts.Objects = promWrap
		partialOpts.Persister = promWrap
		partialOpts.Promisor = promWrap
		partialOpts.LocalReferences = promRefs
		partialOpts.Updater = promRefs
		if _, err := remote.ExecuteFetch(ctx, partialOpts); err != nil {
			ts.Close()
			t.Fatalf("[%s] partial ExecuteFetch: %v", tc.name, err)
		}
		promRefs.putDirect("refs/heads/main", commitIDs[3])
		promRefs.putSymbolic("HEAD", "refs/heads/main")

		promFetchOpts := remote.DefaultPromisorFetcherOptions()
		promFetchOpts.Format = tc.fmt
		promFetchOpts.Objects = promWrap
		promFetchOpts.Persister = promWrap
		promFetchOpts.Promisor = promWrap
		promFetchOpts.ConfiguredRemotes = []remote.Remote{remDef}
		promFetchOpts.Dial = dialV2
		promFetcher := remote.NewPromisorFetcher(promFetchOpts)
		lazyReader := promisor.NewReader(promisor.WrapClassifier(promWrap), promFetcher)
		bfOpts := remote.DefaultBackfillOptions()
		bfOpts.Objects = lazyReader
		bfOpts.References = promRefs
		bfOpts.PromisorFetcher = promFetcher
		bfOpts.MinBatchSize = 2
		bfRes, err := remote.Backfill(ctx, bfOpts)
		if err != nil {
			ts.Close()
			t.Fatalf("[%s] Backfill: %v", tc.name, err)
		}
		if len(bfRes.Batches) != 2 {
			ts.Close()
			t.Fatalf("[%s] expected 2 backfill batches for 4 blobs at MinBatchSize=2, got %+v", tc.name, bfRes.Batches)
		}
		if ok, _ := promBack.Has(ctx, blob0ID); !ok {
			ts.Close()
			t.Fatalf("[%s] blob0ID missing after Backfill!", tc.name)
		}

		// 4. `ExecutePush` with `PushDefaultSimple` + `FollowTags` against native `git http-backend`!
		pushedCommit := remLocal.objs.putCommit(
			ctx,
			remLocal.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "pushed.txt", id: remLocal.objs.putBlob(ctx, "pushed by porcelain/remote\n")}),
			[]object.ID{commitIDs[3]},
			1700501000,
			"pushed commit\n",
		)
		pushedTag := remLocal.objs.putAnnotatedTag(ctx, pushedCommit, object.KindCommit, "v2.0")
		remLocal.refs.putDirect("refs/heads/main", pushedCommit)
		remLocal.refs.putSymbolic("HEAD", "refs/heads/main")
		remLocal.refs.putDirect("refs/tags/v2.0", pushedTag)

		rpOpts := remote.DefaultPushOptions()
		rpOpts.Format = tc.fmt
		rpOpts.Remote = remDef
		rpOpts.Dial = dialV0
		rpOpts.PushDefault = settings.PushDefaultSimple
		rpOpts.FollowTags = true
		rpOpts.Tracking = revision.TrackingSourceFunc(func(branch string) (revision.BranchTracking, bool) {
			if branch == "main" {
				return revision.BranchTracking{Upstream: reference.MustNewName("refs/remotes/origin/main")}, true
			}
			return revision.BranchTracking{}, false
		})
		rpOpts.Objects = remLocal.objs
		rpOpts.LocalReferences = remLocal.refs
		rpOpts.Updater = remLocal.refs
		rpOpts.Committer = object.Identity{Name: "Oracle", Email: "o@example.com", When: object.RecordedTime{Seconds: 1700502000}}

		if _, err := remote.ExecutePush(ctx, rpOpts); err != nil {
			ts.Close()
			t.Fatalf("[%s] ExecutePush: %v", tc.name, err)
		}
		ts.Close()

		if gotMain := h.RunTrimmed(ctx, bareSrv, "rev-parse", "refs/heads/main"); gotMain != pushedCommit.String() {
			t.Fatalf("[%s] native bare refs/heads/main = %s, want %s", tc.name, gotMain, pushedCommit)
		}
		if gotTag := h.RunTrimmed(ctx, bareSrv, "rev-parse", "refs/tags/v2.0"); gotTag != pushedTag.String() {
			t.Fatalf("[%s] native bare refs/tags/v2.0 = %s, want %s", tc.name, gotTag, pushedTag)
		}
		h.Run(ctx, bareSrv, "fsck", "--full")
	}
}
