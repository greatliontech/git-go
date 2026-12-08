package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/lfs"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	gossh "golang.org/x/crypto/ssh"
)

type lfsSSHServer struct {
	ln     net.Listener
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (s *lfsSSHServer) Addr() string {
	return s.ln.Addr().String()
}

func (s *lfsSSHServer) Close() {
	s.cancel()
	_ = s.ln.Close()
	s.wg.Wait()
}

// startLFSSSHServer runs an SSH listener that handles both git-lfs-authenticate
// (minting HTTP Bearer tokens) and git-lfs-transfer (pkt-line v3 streaming + locks).
func startLFSSSHServer(
	ctx context.Context,
	stores *lfsStores,
	auth *lfsAuth,
	hostSigner gossh.Signer,
	aliceSigner gossh.Signer,
) (*lfsSSHServer, error) {
	sshCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if subtle.ConstantTimeCompare(key.Marshal(), aliceSigner.PublicKey().Marshal()) == 1 {
				return &gossh.Permissions{
					Extensions: map[string]string{
						"principal-id": string(auth.aliceID),
						"username":     "Alice Developer",
					},
				}, nil
			}
			return nil, errors.New("unauthorized SSH key")
		},
	}
	sshCfg.AddHostKey(hostSigner)

	serverAuth := auth.serverAuthorizer()
	lockAuth := auth.lockAuthorizer()
	authMinter := auth.sshAuthenticateMinter()
	sshMinter := auth.sshTransferMinter()
	sshValidator := auth.sshTransferValidator()

	sshCtx, cancel := context.WithCancel(ctx)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		return nil, err
	}

	s := &lfsSSHServer{ln: ln, cancel: cancel}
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
				opts.ServerConfig = sshCfg
				opts.Handler = tssh.SessionHandlerFunc(func(sCtx context.Context, sess *tssh.SessionContext) (uint32, error) {
					cmd := strings.TrimSpace(sess.Command)
					var prin lfs.PrincipalID
					var prinName string
					if sess.Conn.Permissions != nil {
						prin = lfs.NewPrincipalID(sess.Conn.Permissions.Extensions["principal-id"])
						prinName = sess.Conn.Permissions.Extensions["username"]
					}

					if strings.HasPrefix(cmd, "git-lfs-authenticate") {
						rPath, op, pErr := lfsssh.ParseAuthenticateCommand(cmd)
						if pErr != nil {
							return 128, pErr
						}
						aOpts := lfsssh.DefaultAuthenticateServerOptions()
						aOpts.Repo = lfs.NewRepositoryID(strings.TrimPrefix(rPath, "/"))
						aOpts.Principal = prin
						aOpts.Operation = op
						aOpts.Authorizer = serverAuth
						aOpts.Minter = authMinter
						if err := lfsssh.ServeAuthenticate(sCtx, sess.Channel, aOpts); err != nil {
							return 128, err
						}
						return 0, nil
					}

					if strings.HasPrefix(cmd, "git-lfs-transfer") {
						rPath, op, pErr := lfsssh.ParseTransferCommand(cmd)
						if pErr != nil {
							return 128, pErr
						}
						trOpts := lfsssh.DefaultTransferServerOptions()
						trOpts.Repo = lfs.NewRepositoryID(strings.TrimPrefix(rPath, "/"))
						trOpts.Principal = prin
						trOpts.PrincipalName = prinName
						trOpts.Operation = op
						trOpts.Payloads = stores.payloads
						trOpts.Locks = stores.lockStore
						trOpts.Authorizer = serverAuth
						trOpts.LockAuthorizer = lockAuth
						trOpts.ActionMinter = sshMinter
						trOpts.ActionValidator = sshValidator
						if _, err := lfsssh.ServeTransfer(sCtx, sess.Channel, sess.Channel, trOpts); err != nil {
							return 128, err
						}
						return 0, nil
					}
					return 128, errors.New("unsupported command")
				})
				_ = tssh.ServeConn(sshCtx, c, opts)
			}(rawConn)
		}
	}()
	return s, nil
}

func newSSHLFSClientConfig(
	sshAddrStr string,
	hostPub gossh.PublicKey,
	aliceSigner gossh.Signer,
) (transport.SSHCommandOpener, transport.Address) {
	carrierOpts := tssh.DefaultCarrierOptions()
	carrierOpts.HostKeyVerifier = tssh.PinnedHostKeysVerifier(hostPub)
	carrierOpts.Auth = tssh.PublicKeyAuth(aliceSigner)
	opener := tssh.NewCommandOpener(carrierOpts)
	addr := transport.MustParseAddress(fmt.Sprintf("ssh://git@%s/%s", sshAddrStr, lfsRepoName))
	return opener, addr
}

// exercisePureSSHTransferAndLocks uploads and downloads a payload over pkt-line v3
// SSH transfer and exercises file locking inside an OpenSession.
func exercisePureSSHTransferAndLocks(
	ctx context.Context,
	stores *lfsStores,
	sshAddr transport.Address,
	sshOpener transport.SSHCommandOpener,
) (lfs.PayloadPair, string, error) {
	sshPayload := []byte("pure-SSH pkt-line v3 binary texture payload\n")
	sshPair, err := seedClientPayload(ctx, stores.clientUpload, sshPayload)
	if err != nil {
		return lfs.PayloadPair{}, "", err
	}

	sshUpOpts := lfsssh.DefaultSessionOptions()
	sshUpOpts.Address = sshAddr
	sshUpOpts.UserInitiated = true
	sshUpOpts.Operation = lfs.TransferUpload
	sshUpOpts.Opener = sshOpener
	sshUpCli, err := lfsssh.NewClient(sshUpOpts)
	if err != nil {
		return lfs.PayloadPair{}, "", err
	}
	if _, err := sshUpCli.UploadBatch(ctx, stores.clientUpload, []lfs.PayloadPair{sshPair}, "refs/heads/main"); err != nil {
		return lfs.PayloadPair{}, "", fmt.Errorf("SSH v3 UploadBatch: %w", err)
	}

	sshDlOpts := sshUpOpts
	sshDlOpts.Operation = lfs.TransferDownload
	sshDlCli, err := lfsssh.NewClient(sshDlOpts)
	if err != nil {
		return lfs.PayloadPair{}, "", err
	}
	if _, err := sshDlCli.DownloadBatch(ctx, stores.clientDownload, []lfs.PayloadPair{sshPair}, "refs/heads/main"); err != nil {
		return lfs.PayloadPair{}, "", fmt.Errorf("SSH v3 DownloadBatch: %w", err)
	}

	// OpenSession exposes interactive SSH v3 lock commands alongside batch transfer.
	sshLockSess, err := lfsssh.OpenSession(ctx, sshUpOpts)
	if err != nil {
		return lfs.PayloadPair{}, "", fmt.Errorf("OpenSession for SSH lock: %w", err)
	}
	sshLock, err := sshLockSess.CreateLock(ctx, "models/character.blend", "refs/heads/main")
	if err != nil {
		_ = sshLockSess.Close()
		return lfs.PayloadPair{}, "", fmt.Errorf("SSH CreateLock: %w", err)
	}
	if _, err := sshLockSess.Unlock(ctx, sshLock.ID, false, "refs/heads/main"); err != nil {
		_ = sshLockSess.Close()
		return lfs.PayloadPair{}, "", fmt.Errorf("SSH Unlock: %w", err)
	}
	_ = sshLockSess.CloseGracefully(ctx)

	return sshPair, sshLock.Path, nil
}
