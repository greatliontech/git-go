package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

// seededRemote holds the in-memory remote repository and known object IDs used
// to verify which blobs were hydrated lazily vs. never downloaded.
type seededRemote struct {
	objs          *objmem.Store
	refs          *refmem.Store
	tipCommitID   object.ID
	tokenV1BlobID object.ID
	tokenV2BlobID object.ID
	uninspected   []object.ID
}

func buildRemoteRepository(ctx context.Context, format object.Format) (*seededRemote, error) {
	objs, err := objmem.New(format, objmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	sharedRefs, err := refmem.New(format, refmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	privRefs, err := refmem.New(format, refmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	idx, err := idxmem.New(format, idxmem.DefaultOptions())
	if err != nil {
		return nil, err
	}

	mainBranch := reference.MustNewName("refs/heads/main")
	sessOpts := worktree.DefaultTreeSessionOptions()
	sessOpts.Branch = mainBranch
	wt, ws, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, privRefs, idx, sessOpts)
	if err != nil {
		return nil, err
	}

	commitFiles := func(files map[string]string, msg string, sec int64) (object.ID, error) {
		for path, content := range files {
			if err := ws.WriteFile(ctx, path, strings.NewReader(content), worktree.WriteOptions{CreateParents: true}); err != nil {
				return object.ID{}, err
			}
		}
		addOpts := worktree.DefaultAddOptions()
		addOpts.All = true
		if _, err := wt.Add(ctx, addOpts); err != nil {
			return object.ID{}, err
		}
		actor := merge.ActorFromIdentity(object.Identity{
			Name:  "Remote Maintainer",
			Email: "maint@example.com",
			When:  object.RecordedTime{Seconds: sec},
		})
		cOpts := worktree.DefaultCommitOptions()
		cOpts.Prepare.Author = actor
		cOpts.Prepare.Committer = actor
		cOpts.Prepare.Message = []byte(msg)
		res, err := wt.Commit(ctx, cOpts)
		if err != nil {
			return object.ID{}, err
		}
		return res.ID(), nil
	}

	tokenV1 := "package auth\n\nconst MaxTTLSeconds = 3600\n"
	tokenV2 := "package auth\n\nconst MaxTTLSeconds = 300\n"
	weightsData := strings.Repeat("large-binary-weights-payload\n", 128)
	docsV1 := "# System Architecture\n\nInitial design overview.\n"
	docsV2 := "# System Architecture\n\nUpdated deployment diagram.\n"

	if _, err := commitFiles(map[string]string{
		"assets/weights.bin":     weightsData,
		"docs/architecture.txt":  docsV1,
		"services/auth/token.go": tokenV1,
	}, "initial platform import\n", 1700000000); err != nil {
		return nil, err
	}

	// Second commit touches only docs/architecture.txt and should be pruned
	// when inspecting services/auth/token.go.
	if _, err := commitFiles(map[string]string{
		"docs/architecture.txt": docsV2,
	}, "refresh architecture documentation\n", 1700000060); err != nil {
		return nil, err
	}

	// Third commit updates services/auth/token.go.
	tipID, err := commitFiles(map[string]string{
		"services/auth/token.go": tokenV2,
	}, "tighten token expiry bound\n", 1700000120)
	if err != nil {
		return nil, err
	}

	if err := reference.Apply(ctx, sharedRefs, reference.Update{
		Name:    reference.MustNewName("HEAD"),
		Old:     reference.ExpectAny(),
		New:     reference.SetSymbolic(mainBranch),
		NoDeref: true,
	}); err != nil {
		return nil, err
	}

	hashBlob := func(s string) (object.ID, error) {
		b, err := object.NewBlob(ctx, format, object.NewStringContent(s))
		if err != nil {
			return object.ID{}, err
		}
		return b.ID(), nil
	}
	v1ID, err := hashBlob(tokenV1)
	if err != nil {
		return nil, err
	}
	v2ID, err := hashBlob(tokenV2)
	if err != nil {
		return nil, err
	}
	wID, err := hashBlob(weightsData)
	if err != nil {
		return nil, err
	}
	d1ID, err := hashBlob(docsV1)
	if err != nil {
		return nil, err
	}
	d2ID, err := hashBlob(docsV2)
	if err != nil {
		return nil, err
	}

	return &seededRemote{
		objs:          objs,
		refs:          sharedRefs,
		tipCommitID:   tipID,
		tokenV1BlobID: v1ID,
		tokenV2BlobID: v2ID,
		uninspected:   []object.ID{wID, d1ID, d2ID},
	}, nil
}

func newSmartHTTPServer(objs object.Reader, refs transport.ReferenceSource, repoPath string) *httptest.Server {
	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Objects = objs
	upOpts.References = refs
	upHandler := transport.NewUploadPackHandler(upOpts)

	handler := transport.NewDynamicHTTPHandler(transport.DynamicHTTPHandlerOptions{
		Resolver: transport.HTTPRequestResolverFunc(func(
			_ context.Context,
			r *http.Request,
			route transport.ParsedHTTPRoute,
		) (transport.HTTPRequestResolution, error) {
			if route.BasePath != repoPath {
				return transport.HTTPRequestResolution{StatusCode: http.StatusNotFound}, nil
			}
			srvOpts := transport.DefaultHTTPServerOptions()
			srvOpts.BasePath = route.BasePath
			srvOpts.RepositoryPath = route.BasePath
			srvOpts.PeerAddress = r.RemoteAddr
			srvOpts.Services = transport.ResolveHTTPServiceEnablement(
				transport.HTTPServiceConfigOption{},
				transport.HTTPServiceConfigOption{},
				transport.HTTPServiceConfigOption{},
				"",
			)
			srvOpts.SmartHandler = upHandler
			return transport.HTTPRequestResolution{Options: srvOpts}, nil
		}),
	})
	return httptest.NewServer(handler)
}
