package main

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sync"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
)

type smartHTTPServer struct {
	ln       net.Listener
	srv      *http.Server
	wg       sync.WaitGroup
	routesMu sync.Mutex
	routes   []string
}

func (s *smartHTTPServer) BaseURL() string {
	return "http://" + s.ln.Addr().String()
}

func (s *smartHTTPServer) RepoURL() string {
	return s.BaseURL() + "/acme/engine.git"
}

func (s *smartHTTPServer) RouteCount() int {
	s.routesMu.Lock()
	defer s.routesMu.Unlock()
	return len(s.routes)
}

func (s *smartHTTPServer) Close() {
	_ = s.srv.Close()
	_ = s.ln.Close()
	s.wg.Wait()
}

// startSmartHTTPServer mounts a dynamic Smart HTTP handler that resolves
// /{owner}/{repo}.git routes per request, enforces Basic Auth on pushes, and
// closes the opened repository handle once the HTTP exchange finishes.
func startSmartHTTPServer(backend *forgeBackend, apiToken string) (*smartHTTPServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &smartHTTPServer{ln: ln}

	handler := transport.NewDynamicHTTPHandler(transport.DynamicHTTPHandlerOptions{
		// Resolver inspects the parsed Git route before opening any repository so
		// unknown paths return 404 and unauthenticated pushes receive a 401 challenge.
		Resolver: transport.HTTPRequestResolverFunc(func(
			rCtx context.Context,
			r *http.Request,
			route transport.ParsedHTTPRoute,
		) (transport.HTTPRequestResolution, error) {
			diskPath, exists := backend.resolveDiskRepo(route.BasePath)
			if !exists {
				return transport.HTTPRequestResolution{StatusCode: http.StatusNotFound}, nil
			}

			authedUser, challenge := authenticateHTTPRequest(r, route.Service, apiToken)
			if challenge != nil {
				return *challenge, nil
			}

			backend.mu.Lock()
			repo, oErr := gitdir.Open(rCtx, diskPath, gitdir.DefaultOpenOptions())
			if oErr != nil {
				backend.mu.Unlock()
				return transport.HTTPRequestResolution{}, oErr
			}

			upOpts := transport.DefaultUploadPackOptions()
			upOpts.Objects = repo.Objects()
			upOpts.References = repo.References()
			upHandler := transport.NewUploadPackHandler(upOpts)

			rpOpts := transport.DefaultReceivePackOptions()
			rpOpts.Objects = repo.Objects()
			rpOpts.Persister = repo.Objects()
			rpOpts.References = repo.References()
			rpOpts.Updater = repo.References()
			rpHandler := transport.NewReceivePackHandler(rpOpts)

			srvOpts := transport.DefaultHTTPServerOptions()
			srvOpts.BasePath = route.BasePath
			srvOpts.RepositoryPath = route.BasePath
			srvOpts.AuthenticatedUser = authedUser
			srvOpts.PeerAddress = r.RemoteAddr
			// ResolveHTTPServiceEnablement derives default anonymous-clone / authenticated-push
			// service rules from the resolved identity.
			srvOpts.Services = transport.ResolveHTTPServiceEnablement(
				transport.HTTPServiceConfigOption{},
				transport.HTTPServiceConfigOption{},
				transport.HTTPServiceConfigOption{},
				authedUser,
			)
			srvOpts.SmartHandler = transport.ServiceHandlerFunc(func(
				hCtx context.Context,
				req transport.ServiceServerRequest,
				streams *transport.ServiceStreams,
			) error {
				switch req.Service {
				case transport.ServiceUploadPack:
					return upHandler.ServeGitService(hCtx, req, streams)
				case transport.ServiceReceivePack:
					return rpHandler.ServeGitService(hCtx, req, streams)
				default:
					return &transport.RequestDeniedError{
						Service: req.Service,
						Path:    req.RepositoryPath,
						Reason:  "service disabled",
					}
				}
			})

			// The Close callback runs after the streaming HTTP response finishes,
			// ensuring the bare repo handle and lock stay valid for the whole request.
			return transport.HTTPRequestResolution{
				Options: srvOpts,
				Close: func() error {
					err := gitdir.Close(repo)
					backend.mu.Unlock()
					return err
				},
			}, nil
		}),
		OnComplete: transport.HTTPCompletionHandlerFunc(func(
			r *http.Request,
			rec transport.HTTPServeRecord,
			_ error,
		) {
			if parsed, ok := transport.ParseHTTPRoute(r.URL.Path, r.URL.RawQuery); ok {
				s.routesMu.Lock()
				s.routes = append(s.routes, fmt.Sprintf("%s:%s:%d", parsed.BasePath, parsed.Service, rec.Status))
				s.routesMu.Unlock()
			}
		}),
	})

	s.srv = &http.Server{Handler: handler}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_ = s.srv.Serve(s.ln)
	}()
	return s, nil
}

func authenticateHTTPRequest(r *http.Request, service transport.Service, apiToken string) (string, *transport.HTTPRequestResolution) {
	if u, pass, hasBasic := r.BasicAuth(); hasBasic {
		if u == "alice" && subtle.ConstantTimeCompare([]byte(pass), []byte(apiToken)) == 1 {
			return u, nil
		}
		return "", unauthorizedHTTPResolution()
	}
	if service == transport.ServiceReceivePack {
		return "", unauthorizedHTTPResolution()
	}
	return "", nil
}

func unauthorizedHTTPResolution() *transport.HTTPRequestResolution {
	hdr := make(http.Header)
	hdr.Set("WWW-Authenticate", `Basic realm="Forge Git"`)
	return &transport.HTTPRequestResolution{
		StatusCode: http.StatusUnauthorized,
		Headers:    hdr,
	}
}

// exerciseSmartHTTP clones over HTTP, pushes a new commit with Basic credentials,
// and confirms an unknown repository path resolves to 404.
func exerciseSmartHTTP(
	ctx context.Context,
	tmpRoot string,
	srv *smartHTTPServer,
	apiToken string,
	seedCommitID object.ID,
) (object.ID, error) {
	// AllowCleartextCreds is explicitly opted in because this demo uses loopback HTTP.
	httpSettings := transport.DefaultHTTPClientSettings()
	httpSettings.AllowCleartextCreds = true
	httpCarrier, err := transport.NewHTTPCarrierFromSettings(httpSettings, transport.DefaultHTTPCarrierOptions())
	if err != nil {
		return object.ID{}, err
	}

	dest, err := credential.NewDestination("http", srv.ln.Addr().String(), "")
	if err != nil {
		return object.ID{}, err
	}
	tokenSrc, err := credential.NewFixedTokenSource(dest, apiToken, credential.FixedTokenOptions{
		Username: "alice",
	})
	if err != nil {
		return object.ID{}, err
	}

	dial := transport.DefaultDialOptions()
	dial.UserInitiated = true
	dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "http", Carrier: httpCarrier})
	dial.Credentials = []credential.Source{tokenSrc}

	cloneDir := filepath.Join(tmpRoot, "http-client")
	cloneOpts := git.DefaultCloneOptions()
	cloneOpts.Bare = true
	cloneOpts.Dial = dial
	cloneRes, err := git.Clone(ctx, srv.RepoURL(), cloneDir, cloneOpts)
	if err != nil {
		return object.ID{}, fmt.Errorf("smart HTTP clone: %w", err)
	}
	defer func() { _ = cloneRes.Repository.Close() }()

	httpCommitID, err := writeDirectCommit(
		ctx,
		cloneRes.Repository.Objects(),
		cloneRes.Repository.References(),
		reference.MustNewName("refs/heads/main"),
		seedCommitID,
		"docs/http.md",
		"pushed via Smart HTTP\n",
		"add Smart HTTP doc\n",
		1700000200,
	)
	if err != nil {
		return object.ID{}, err
	}

	pushOpts := transport.DefaultPushOptions()
	pushOpts.Format = object.SHA1
	pushOpts.Objects = cloneRes.Repository.Objects()
	pushOpts.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/heads/main"),
		ExpectKind: transport.PushExpectID,
		ExpectedID: seedCommitID,
		NewID:      httpCommitID,
	}}
	if _, err := transport.Push(ctx, srv.RepoURL(), dial, pushOpts); err != nil {
		return object.ID{}, fmt.Errorf("smart HTTP push: %w", err)
	}

	// Verify 404 routing for an unknown repository path over Smart HTTP.
	notFoundResp, err := http.Get(srv.BaseURL() + "/unknown/missing.git/info/refs?service=git-upload-pack")
	if err != nil {
		return object.ID{}, err
	}
	_ = notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		return object.ID{}, fmt.Errorf("expected 404 for unknown HTTP repo, got %d", notFoundResp.StatusCode)
	}
	return httpCommitID, nil
}
