package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision/bitmap"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// buildBootstrapBundle generates a standalone v3 Git bundle containing base
// history so new clones can offload bulk object transfer to a static CDN.
func buildBootstrapBundle(
	ctx context.Context,
	objects object.Reader,
	headCommitID object.ID,
	headRefName string,
) ([]byte, error) {
	var buf bytes.Buffer
	wOpts := bundle.DefaultWriteOptions()
	wOpts.Objects = objects
	wOpts.Header = bundle.Header{
		Version: bundle.Version3,
		Format:  object.SHA1,
		Heads: []bundle.Head{{
			ID:   headCommitID,
			Name: headRefName,
		}},
	}
	stream, err := bundle.OpenWriteStream(ctx, wOpts)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(&buf, stream); err != nil {
		_ = stream.Close()
		return nil, err
	}
	if err := stream.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type cdnAndForgeServers struct {
	cdnLn        net.Listener
	cdnSrv       *http.Server
	cdnWg        sync.WaitGroup
	cdnDownloads atomic.Int32

	forgeLn  net.Listener
	forgeSrv *http.Server
	forgeWg  sync.WaitGroup
}

func (s *cdnAndForgeServers) ForgeURL() string {
	return fmt.Sprintf("http://%s/acme/kernel.git", s.forgeLn.Addr().String())
}

func (s *cdnAndForgeServers) CDNDownloads() int32 {
	return s.cdnDownloads.Load()
}

func (s *cdnAndForgeServers) Close() {
	_ = s.forgeSrv.Close()
	_ = s.forgeLn.Close()
	s.forgeWg.Wait()
	_ = s.cdnSrv.Close()
	_ = s.cdnLn.Close()
	s.cdnWg.Wait()
}

// startCDNAndForgeServers launches a static CDN endpoint serving the base bundle
// and a Protocol v2 Smart HTTP upload-pack server advertising bundle-uri and
// using the bitmap-accelerated reader over only public upstream refs.
func startCDNAndForgeServers(
	ctx context.Context,
	accelReader *bitmap.Reader,
	mainRef reference.Name,
	mainTipID object.ID,
	cdnBundleBytes []byte,
	creationToken uint64,
) (*cdnAndForgeServers, error) {
	cdnLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &cdnAndForgeServers{cdnLn: cdnLn}

	cdnMux := http.NewServeMux()
	cdnMux.HandleFunc("/bundles/base.bundle", func(w http.ResponseWriter, _ *http.Request) {
		s.cdnDownloads.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(cdnBundleBytes)
	})
	s.cdnSrv = &http.Server{Handler: cdnMux}
	s.cdnWg.Add(1)
	go func() {
		defer s.cdnWg.Done()
		_ = s.cdnSrv.Serve(cdnLn)
	}()

	// Public clients see only upstream refs (refs/heads/main) even though the
	// underlying pack store is shared across the entire fork network.
	publicRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		_ = s.cdnSrv.Close()
		_ = s.cdnLn.Close()
		s.cdnWg.Wait()
		return nil, err
	}
	if err := reference.Apply(ctx, publicRefs,
		reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(mainTipID)},
		reference.Update{Name: reference.MustNewName("HEAD"), Old: reference.ExpectAny(), New: reference.SetSymbolic(mainRef), NoDeref: true},
	); err != nil {
		_ = s.cdnSrv.Close()
		_ = s.cdnLn.Close()
		s.cdnWg.Wait()
		return nil, err
	}

	cdnBundleURL := fmt.Sprintf("http://%s/bundles/base.bundle", cdnLn.Addr().String())
	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Objects = accelReader
	upOpts.References = publicRefs
	upOpts.ReachabilityAccelerator = accelReader
	upOpts.Features.BundleURI = true
	upOpts.Features.BundleMode = transport.BundleModeAll
	upOpts.Features.BundleHeuristic = bundle.HeuristicCreationToken
	upOpts.OfferedBundles = []transport.OfferedBundle{{
		ID:            "base-c1",
		URI:           cdnBundleURL,
		CreationToken: opt.Of(creationToken),
		Asserted:      true,
	}}
	upHandler := transport.NewUploadPackHandler(upOpts)

	httpSrvOpts := transport.DefaultHTTPServerOptions()
	httpSrvOpts.BasePath = "/acme/kernel.git"
	httpSrvOpts.RepositoryPath = "/acme/kernel.git"
	httpSrvOpts.Services = transport.HTTPServiceEnablement{UploadPack: true}
	httpSrvOpts.SmartHandler = upHandler

	forgeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = s.cdnSrv.Close()
		_ = s.cdnLn.Close()
		s.cdnWg.Wait()
		return nil, err
	}
	s.forgeLn = forgeLn
	s.forgeSrv = &http.Server{Handler: transport.NewHTTPHandler(httpSrvOpts, nil)}
	s.forgeWg.Add(1)
	go func() {
		defer s.forgeWg.Done()
		_ = s.forgeSrv.Serve(forgeLn)
	}()
	return s, nil
}

// queryObjectInfo asks the Protocol v2 server for object kinds and sizes without
// transferring object payloads.
func queryObjectInfo(
	ctx context.Context,
	forgeURL string,
	dialOpts transport.DialOptions,
	ids []object.ID,
) (transport.ObjectInfoResult, error) {
	peer, err := transport.Dial(ctx, forgeURL, dialOpts)
	if err != nil {
		return transport.ObjectInfoResult{}, err
	}
	defer func() { _ = peer.Close() }()

	infoOpts := transport.DefaultObjectInfoOptions()
	infoOpts.IDs = ids
	infoOpts.WantSize = true
	infoOpts.WantType = true
	res, err := peer.ObjectInfo(ctx, infoOpts)
	if err != nil {
		return transport.ObjectInfoResult{}, fmt.Errorf("Protocol v2 ObjectInfo: %w", err)
	}
	if len(res.Items) != len(ids) {
		return transport.ObjectInfoResult{}, fmt.Errorf("expected %d ObjectInfo items, got %d", len(ids), len(res.Items))
	}
	return res, nil
}

// fetchWithCDNBundle bootstraps base history from the advertised CDN bundle-uri
// and then negotiates only the newer commits incrementally from the forge server.
func fetchWithCDNBundle(
	ctx context.Context,
	tmpRoot string,
	servers *cdnAndForgeServers,
	dialOpts transport.DialOptions,
	mainRef reference.Name,
	expectedTipID object.ID,
) (transport.FetchResult, error) {
	clientStore, err := objpack.Open(ctx, filepath.Join(tmpRoot, "cdn-client-packs"), object.SHA1, objpack.DefaultOptions())
	if err != nil {
		return transport.FetchResult{}, err
	}
	defer func() { _ = clientStore.Close() }()

	fetchOpts := transport.DefaultFetchOptions()
	fetchOpts.Format = object.SHA1
	fetchOpts.Objects = clientStore
	fetchOpts.Persister = clientStore
	fetchOpts.Publisher = clientStore
	fetchOpts.WantRefs = []reference.Name{mainRef}
	fetchOpts.EnableBundleURI = true
	fetchOpts.BundleURLPolicy = urlpolicy.AllowAll()
	fetchOpts.BundleOpener = transport.BundleURIOpenerFunc(func(bCtx context.Context, uri string, _ urlpolicy.Origin) (io.ReadCloser, error) {
		req, err := http.NewRequestWithContext(bCtx, http.MethodGet, uri, nil)
		if err != nil {
			return nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("unexpected CDN status %d", resp.StatusCode)
		}
		return resp.Body, nil
	})

	res, err := transport.Fetch(ctx, servers.ForgeURL(), dialOpts, fetchOpts)
	if err != nil {
		return transport.FetchResult{}, fmt.Errorf("CDN bundle-uri fetch: %w", err)
	}
	if res.Bootstrap == nil || len(res.Bootstrap.AppliedHeads) != 1 || servers.CDNDownloads() != 1 {
		return transport.FetchResult{}, fmt.Errorf("expected CDN bundle bootstrap to apply 1 head, got bootstrap=%+v downloads=%d",
			res.Bootstrap, servers.CDNDownloads())
	}
	if hasTip, err := clientStore.Has(ctx, expectedTipID); err != nil || !hasTip {
		return transport.FetchResult{}, fmt.Errorf("expected %s in CDN client store, has=%v err=%v", expectedTipID, hasTip, err)
	}
	return res, nil
}

// fetchBloblessPartial performs a blob:none partial fetch into a promisor-wrapped
// store and confirms commits are materialized while blobs remain promised.
func fetchBloblessPartial(
	ctx context.Context,
	forgeURL string,
	dialOpts transport.DialOptions,
	mainRef reference.Name,
	expectedCommitID object.ID,
	omittedBlobID object.ID,
) error {
	partialMem, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		return err
	}
	promStore := promisor.WrapStore(partialMem)

	fetchOpts := transport.DefaultFetchOptions()
	fetchOpts.Format = object.SHA1
	fetchOpts.Objects = promStore
	fetchOpts.Persister = promStore
	fetchOpts.Promisor = promStore
	fetchOpts.WantRefs = []reference.Name{mainRef}
	fetchOpts.FilterSpec = "blob:none"
	fetchOpts.FromPromisor = true
	if _, err := transport.Fetch(ctx, forgeURL, dialOpts, fetchOpts); err != nil {
		return fmt.Errorf("blob:none partial fetch: %w", err)
	}

	// WithoutFetch inspects local promisor state without triggering lazy on-demand downloads.
	noFetchCtx := promisor.WithoutFetch(ctx)
	if _, err := promStore.Object(noFetchCtx, expectedCommitID); err != nil {
		return fmt.Errorf("expected commit %s in partial clone: %w", expectedCommitID, err)
	}
	if _, err := promStore.Object(noFetchCtx, omittedBlobID); !errors.Is(err, promisor.ErrPromised) {
		return fmt.Errorf("expected blob %s to be marked promised in blob:none partial clone, got err=%v", omittedBlobID, err)
	}
	return nil
}
