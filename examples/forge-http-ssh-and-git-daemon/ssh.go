package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/lfs"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	lfsfs "github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	gossh "golang.org/x/crypto/ssh"
)

type sshServer struct {
	ln     net.Listener
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (s *sshServer) Addr() string {
	return s.ln.Addr().String()
}

func (s *sshServer) Close() {
	s.cancel()
	_ = s.ln.Close()
	s.wg.Wait()
}

// startSSHServer runs a single-port SSH listener multiplexing interactive
// `ssh -T` banners, `git-lfs-authenticate`, `git-lfs-transfer`, and Git
// upload-pack/receive-pack sessions on one connection handler.
func startSSHServer(
	ctx context.Context,
	backend *forgeBackend,
	httpBaseURL string,
	hostSigner gossh.Signer,
	aliceSigner gossh.Signer,
) (*sshServer, error) {
	// Map verified SSH public keys to forge principal metadata in Permissions.Extensions
	// so every multiplexed session reads the authenticated identity from one place.
	sshSrvCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if subtle.ConstantTimeCompare(key.Marshal(), aliceSigner.PublicKey().Marshal()) == 1 {
				return &gossh.Permissions{
					Extensions: map[string]string{
						"principal-id": "user-alice",
						"username":     "alice",
					},
				}, nil
			}
			return nil, errors.New("unknown public key")
		},
	}
	sshSrvCfg.AddHostKey(hostSigner)

	lfsAuthorizer := backend.lfsAuthorizer()
	lfsTransferMinter := newSSHLFSTransferMinter()
	lfsTransferValidator := newSSHLFSTransferValidator()

	sshCtx, cancel := context.WithCancel(ctx)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		return nil, err
	}

	s := &sshServer{ln: ln, cancel: cancel}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			rawConn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			connWg.Add(1)
			go func(c net.Conn) {
				defer connWg.Done()
				defer func() { _ = c.Close() }()

				opts := tssh.DefaultServerConnOptions()
				opts.ServerConfig = sshSrvCfg
				opts.MaxConcurrentSessions = 16
				opts.DrainTimeout = time.Second
				opts.Handler = tssh.SessionHandlerFunc(func(sCtx context.Context, sess *tssh.SessionContext) (uint32, error) {
					return dispatchSSHSession(
						sCtx, sess, backend, httpBaseURL,
						lfsAuthorizer, lfsTransferMinter, lfsTransferValidator,
					)
				})
				_ = tssh.ServeConn(sshCtx, c, opts)
			}(rawConn)
		}
	}()
	return s, nil
}

func dispatchSSHSession(
	ctx context.Context,
	sess *tssh.SessionContext,
	backend *forgeBackend,
	httpBaseURL string,
	lfsAuthorizer lfs.ServerAuthorizer,
	lfsTransferMinter lfsssh.TransferActionMinter,
	lfsTransferValidator lfsssh.TransferActionValidator,
) (uint32, error) {
	principalID := sess.Conn.User
	displayUser := sess.Conn.User
	if sess.Conn.Permissions != nil {
		if v := sess.Conn.Permissions.Extensions["principal-id"]; v != "" {
			principalID = v
		}
		if v := sess.Conn.Permissions.Extensions["username"]; v != "" {
			displayUser = v
		}
	}

	// Interactive `ssh -T` shell requests return an authenticated greeting instead of a shell.
	if sess.Kind == tssh.SessionShell {
		banner := fmt.Sprintf("Hi %s (%s)! You have successfully authenticated, but Forge does not provide shell access.\n", displayUser, principalID)
		_, _ = sess.Channel.Write([]byte(banner))
		return 0, nil
	}

	cmd := strings.TrimSpace(sess.Command)
	if strings.HasPrefix(cmd, "git-lfs-authenticate") {
		repoPath, op, err := lfsssh.ParseAuthenticateCommand(cmd)
		if err != nil {
			return 128, err
		}
		authOpts := lfsssh.DefaultAuthenticateServerOptions()
		authOpts.Repo = lfs.NewRepositoryID(strings.TrimPrefix(repoPath, "/"))
		authOpts.Principal = lfs.NewPrincipalID(principalID)
		authOpts.Operation = op
		authOpts.Authorizer = lfsAuthorizer
		authOpts.Minter = lfsssh.AuthenticateMinterFunc(func(_ context.Context, mReq lfsssh.AuthenticateMintRequest) (lfsssh.AuthenticateReply, error) {
			return lfsssh.AuthenticateReply{
				Href:      fmt.Sprintf("%s/%s/info/lfs", httpBaseURL, mReq.Repo),
				Header:    map[string]string{"Authorization": "Bearer hybrid-" + string(mReq.Principal)},
				ExpiresIn: opt.Of(int64(600)),
			}, nil
		})
		if err := lfsssh.ServeAuthenticate(ctx, sess.Channel, authOpts); err != nil {
			return 128, err
		}
		return 0, nil
	}

	if strings.HasPrefix(cmd, "git-lfs-transfer") {
		repoPath, op, err := lfsssh.ParseTransferCommand(cmd)
		if err != nil {
			return 128, err
		}
		trOpts := lfsssh.DefaultTransferServerOptions()
		trOpts.Repo = lfs.NewRepositoryID(strings.TrimPrefix(repoPath, "/"))
		trOpts.Principal = lfs.NewPrincipalID(principalID)
		trOpts.PrincipalName = displayUser
		trOpts.Operation = op
		trOpts.Payloads = backend.lfsPayloads
		trOpts.Locks = backend.lfsLocks
		trOpts.Authorizer = lfsAuthorizer
		trOpts.ActionMinter = lfsTransferMinter
		trOpts.ActionValidator = lfsTransferValidator
		if _, err := lfsssh.ServeTransfer(ctx, sess.Channel, sess.Channel, trOpts); err != nil {
			return 128, err
		}
		return 0, nil
	}

	var peerAddr string
	if sess.Conn.RemoteAddr != nil {
		peerAddr = sess.Conn.RemoteAddr.String()
	}
	// Forward GIT_PROTOCOL and session bounds into transport.ServeSSH so Protocol v2
	// negotiation works seamlessly over the multiplexed SSH channel.
	if err := transport.ServeSSH(ctx, sess.Channel, sess.Channel, transport.SSHServerOptions{
		CommandLine:       cmd,
		GitProtocolEnv:    sess.Env["GIT_PROTOCOL"],
		AuthenticatedUser: principalID,
		PeerAddress:       peerAddr,
		Bounds:            sess.Bounds,
	}, transport.ServiceHandlerFunc(backend.serveGitService), sess.Events); err != nil {
		return 128, err
	}
	return 0, nil
}

func newSSHLFSTransferMinter() lfsssh.TransferActionMinter {
	return lfsssh.TransferActionMinterFunc(func(_ context.Context, req lfsssh.TransferMintRequest) (lfsssh.TransferMintResult, error) {
		ttl := opt.Of(int64(300))
		tok := fmt.Sprintf("ssh-tok:%s:%s:%s:%d", req.Repo, req.Operation, req.Pair.OID.Hex(), req.Pair.Size)
		if req.Operation == lfs.TransferDownload {
			return lfsssh.TransferMintResult{
				Download: lfsssh.NewAction(lfsssh.ActionSpec{
					ID:        "dl-" + req.Pair.OID.Hex()[:12],
					Token:     tok,
					ExpiresIn: ttl,
				}),
			}, nil
		}
		verTok := fmt.Sprintf("ssh-tok:%s:%s:%s:%d", req.Repo, lfs.TransferVerify, req.Pair.OID.Hex(), req.Pair.Size)
		return lfsssh.TransferMintResult{
			Upload: lfsssh.NewAction(lfsssh.ActionSpec{
				ID:        "up-" + req.Pair.OID.Hex()[:12],
				Token:     tok,
				ExpiresIn: ttl,
			}),
			Verify: lfsssh.NewAction(lfsssh.ActionSpec{
				ID:        "ver-" + req.Pair.OID.Hex()[:12],
				Token:     verTok,
				ExpiresIn: ttl,
			}),
		}, nil
	})
}

func newSSHLFSTransferValidator() lfsssh.TransferActionValidator {
	return lfsssh.TransferActionValidatorFunc(func(_ context.Context, req lfsssh.TransferValidateRequest) error {
		want := fmt.Sprintf("ssh-tok:%s:%s:%s:%d", req.Repo, req.Operation, req.Pair.OID.Hex(), req.Pair.Size)
		if subtle.ConstantTimeCompare([]byte(req.Token), []byte(want)) != 1 {
			return &transport.RequestDeniedError{Reason: "invalid SSH LFS action token"}
		}
		return nil
	})
}

type sshExerciseResult struct {
	banner         string
	commitID       object.ID
	hybridEndpoint string
	assetPair      lfs.PayloadPair
}

// exerciseSSH verifies all four SSH capabilities on the same port: interactive
// shell banner, Git clone + push, LFS hybrid auth, and pure-SSH LFS transfer.
func exerciseSSH(
	ctx context.Context,
	tmpRoot string,
	sshAddrStr string,
	hostPub gossh.PublicKey,
	aliceSigner gossh.Signer,
	parentCommitID object.ID,
) (sshExerciseResult, error) {
	banner, err := runSSHShellCheck(sshAddrStr, hostPub, aliceSigner)
	if err != nil {
		return sshExerciseResult{}, fmt.Errorf("ssh -T banner check: %w", err)
	}
	if !strings.Contains(banner, "Hi alice (user-alice)!") {
		return sshExerciseResult{}, fmt.Errorf("unexpected ssh -T banner: %q", banner)
	}

	// One shared SSH carrier configuration powers both Git transport and LFS SSH commands.
	sshCarrierOpts := tssh.DefaultCarrierOptions()
	sshCarrierOpts.HostKeyVerifier = tssh.PinnedHostKeysVerifier(hostPub)
	sshCarrierOpts.Auth = tssh.PublicKeyAuth(aliceSigner)
	sshCarrier := tssh.NewCarrier(sshCarrierOpts)
	sshCmdOpener := tssh.NewCommandOpener(sshCarrierOpts)

	sshRepoURL := fmt.Sprintf("ssh://git@%s/acme/engine.git", sshAddrStr)
	sshAddr := transport.MustParseAddress(sshRepoURL)
	sshDial := transport.DefaultDialOptions()
	sshDial.UserInitiated = true
	sshDial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "ssh", Carrier: sshCarrier})

	cloneDir := filepath.Join(tmpRoot, "ssh-client")
	cloneOpts := git.DefaultCloneOptions()
	cloneOpts.Bare = true
	cloneOpts.Dial = sshDial
	cloneRes, err := git.Clone(ctx, sshRepoURL, cloneDir, cloneOpts)
	if err != nil {
		return sshExerciseResult{}, fmt.Errorf("SSH clone: %w", err)
	}
	defer func() { _ = cloneRes.Repository.Close() }()

	sshCommitID, err := writeDirectCommit(
		ctx,
		cloneRes.Repository.Objects(),
		cloneRes.Repository.References(),
		reference.MustNewName("refs/heads/main"),
		parentCommitID,
		"docs/ssh.md",
		"pushed via multiplexed SSH\n",
		"add SSH doc\n",
		1700000300,
	)
	if err != nil {
		return sshExerciseResult{}, err
	}

	pushOpts := transport.DefaultPushOptions()
	pushOpts.Format = object.SHA1
	pushOpts.Objects = cloneRes.Repository.Objects()
	pushOpts.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/heads/main"),
		ExpectKind: transport.PushExpectID,
		ExpectedID: parentCommitID,
		NewID:      sshCommitID,
	}}
	if _, err := transport.Push(ctx, sshRepoURL, sshDial, pushOpts); err != nil {
		return sshExerciseResult{}, fmt.Errorf("SSH push: %w", err)
	}

	// Request a short-lived HTTP LFS token via git-lfs-authenticate over the same SSH port.
	authOpts := lfsssh.DefaultAuthenticateOptions()
	authOpts.Address = sshAddr
	authOpts.UserInitiated = true
	authOpts.Operation = lfs.TransferUpload
	authOpts.Opener = sshCmdOpener
	authOpts.URLPolicy = urlpolicy.AllowAll()
	authOpts.HTTPSchemePolicy = transport.SchemePolicyFunc(func(req transport.SchemeCheckRequest) bool {
		return req.Scheme == "http" || req.Scheme == "https"
	})
	hybridTok, err := lfsssh.Authenticate(ctx, authOpts)
	if err != nil {
		return sshExerciseResult{}, fmt.Errorf("git-lfs-authenticate: %w", err)
	}

	// Upload and download an LFS payload purely over SSH via git-lfs-transfer.
	assetPair, err := exerciseSSHLFSTransfer(ctx, tmpRoot, sshAddr, sshCmdOpener)
	if err != nil {
		return sshExerciseResult{}, err
	}

	return sshExerciseResult{
		banner:         banner,
		commitID:       sshCommitID,
		hybridEndpoint: hybridTok.Endpoint(),
		assetPair:      assetPair,
	}, nil
}

func exerciseSSHLFSTransfer(
	ctx context.Context,
	tmpRoot string,
	sshAddr transport.Address,
	opener transport.SSHCommandOpener,
) (lfs.PayloadPair, error) {
	upStore, err := lfsfs.Open(ctx, filepath.Join(tmpRoot, "lfs-cli-up"), lfsfs.DefaultOptions())
	if err != nil {
		return lfs.PayloadPair{}, err
	}
	defer func() { _ = upStore.Close() }()

	assetBytes := []byte("compiled binary artifact streamed over SSH port 22\n")
	assetPair, err := lfs.HashBytes(assetBytes)
	if err != nil {
		return lfs.PayloadPair{}, err
	}
	putOpts := lfs.DefaultPutPayloadOptions()
	putOpts.Expected = assetPair
	if _, err := upStore.PutPayload(ctx, bytes.NewReader(assetBytes), putOpts); err != nil {
		return lfs.PayloadPair{}, err
	}

	upSessOpts := lfsssh.DefaultSessionOptions()
	upSessOpts.Address = sshAddr
	upSessOpts.UserInitiated = true
	upSessOpts.Operation = lfs.TransferUpload
	upSessOpts.Opener = opener
	upClient, err := lfsssh.NewClient(upSessOpts)
	if err != nil {
		return lfs.PayloadPair{}, err
	}
	if _, err := upClient.UploadBatch(ctx, upStore, []lfs.PayloadPair{assetPair}, "refs/heads/main"); err != nil {
		return lfs.PayloadPair{}, fmt.Errorf("git-lfs-transfer upload: %w", err)
	}

	dlStore, err := lfsfs.Open(ctx, filepath.Join(tmpRoot, "lfs-cli-dl"), lfsfs.DefaultOptions())
	if err != nil {
		return lfs.PayloadPair{}, err
	}
	defer func() { _ = dlStore.Close() }()

	dlSessOpts := upSessOpts
	dlSessOpts.Operation = lfs.TransferDownload
	dlClient, err := lfsssh.NewClient(dlSessOpts)
	if err != nil {
		return lfs.PayloadPair{}, err
	}
	if _, err := dlClient.DownloadBatch(ctx, dlStore, []lfs.PayloadPair{assetPair}, "refs/heads/main"); err != nil {
		return lfs.PayloadPair{}, fmt.Errorf("git-lfs-transfer download: %w", err)
	}

	dlReader, err := dlStore.OpenPayload(ctx, assetPair, lfs.DefaultIOBounds())
	if err != nil {
		return lfs.PayloadPair{}, err
	}
	dlBytes, err := io.ReadAll(dlReader)
	_ = dlReader.Close()
	if err != nil {
		return lfs.PayloadPair{}, err
	}
	if !bytes.Equal(dlBytes, assetBytes) {
		return lfs.PayloadPair{}, errors.New("downloaded LFS payload mismatch")
	}
	return assetPair, nil
}
