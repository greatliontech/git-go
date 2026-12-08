//go:build gitgo_oracle

package ssh_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/stipulator/stipulate"
	gossh "golang.org/x/crypto/ssh"
)

func TestOracleSSHCarrierInteropWithNativeGitUploadAndReceivePack(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-carrier-ssh-host-key",
		"REQ-carrier-ssh-command",
		"REQ-carrier-ssh-version",
		"REQ-carrier-ssh-stream",
		"REQ-carrier-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	lim := transport.DefaultWireLimits()

	// Create a bare repository with tricky characters (`'` and `!`) in its path!
	repoDir := filepath.Join(t.TempDir(), "repo's!oracle.git")
	workDir := filepath.Join(t.TempDir(), "work")
	h.Run(ctx, "", "init", "--bare", "--initial-branch=main", repoDir)
	h.Run(ctx, "", "init", "--initial-branch=main", workDir)
	if err := os.WriteFile(filepath.Join(workDir, "readme.txt"), []byte("hello from native git\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	h.Run(ctx, workDir, "add", "readme.txt")
	h.Run(ctx, workDir, "commit", "-m", "initial commit")
	h.RunWith(ctx, testoracle.RunRequest{
		Dir:      workDir,
		Args:     []string{"push", repoDir, "HEAD:refs/heads/main"},
		ExtraEnv: map[string]string{"GIT_ALLOW_PROTOCOL": "file"},
	})
	wantHeadHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/heads/main")
	wantHeadID, err := object.ParseID(object.SHA1, wantHeadHex)
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}

	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := gossh.NewSignerFromKey(hostPriv)
	_, cliPriv, _ := ed25519.GenerateKey(rand.Reader)
	cliSigner, _ := gossh.NewSignerFromKey(cliPriv)

	srvCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if string(key.Marshal()) == string(cliSigner.PublicKey().Marshal()) {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	var srvWg sync.WaitGroup
	defer srvWg.Wait()

	// Bridge our in-process SSH server (`tssh.ServeConn`) directly to native Git's
	// `upload-pack` and `receive-pack` wire engines via `testoracle.Harness`!
	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer func() { _ = sshLn.Close() }()
	srvWg.Add(1)
	go func() {
		defer srvWg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			sConn, aErr := sshLn.Accept()
			if aErr != nil {
				return
			}
			connWg.Add(1)
			go func(c2 net.Conn) {
				defer connWg.Done()
				defer func() { _ = c2.Close() }()
				sOpts := tssh.DefaultServerConnOptions()
				sOpts.ServerConfig = srvCfg
				sOpts.Handler = tssh.GitExecHandler(transport.ServiceHandlerFunc(func(sCtx context.Context, sreq transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
					extraEnv := map[string]string{}
					if sreq.Version > 0 {
						extraEnv["GIT_PROTOCOL"] = "version=" + sreq.Version.String()
					}
					switch sreq.Service {
					case transport.ServiceUploadPack:
						adv := h.RunWith(sCtx, testoracle.RunRequest{
							Args:     []string{"upload-pack", "--advertise-refs", sreq.RepositoryPath},
							ExtraEnv: extraEnv,
						})
						if _, wErr := streams.Writer.Write(adv); wErr != nil {
							return wErr
						}
						parsedAdvRd, _ := transport.NewProtocolReader(bytes.NewReader(adv), transport.ServiceUploadPack, opt.Unset[transport.ProtocolVersion](), "adv", lim)
						_, _ = transport.DiscoverVersion(sCtx, parsedAdvRd, transport.ServiceUploadPack, lim)
						parsedAdv, _ := transport.ReadV2Advertisement(sCtx, parsedAdvRd, transport.ServiceUploadPack, object.SHA1, lim)
						rd, _ := transport.NewProtocolReader(streams.Reader, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "req", lim)
						for {
							cmdReq, rErr := transport.ReadV2CommandRequest(sCtx, rd, parsedAdv.Capabilities, object.SHA1, nil, nil, lim)
							if rErr != nil || cmdReq.EOF {
								return rErr
							}
							var reqBuf bytes.Buffer
							wr, _ := transport.NewProtocolWriter(&reqBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "req", lim)
							_ = transport.WriteV2CommandRequest(sCtx, wr, cmdReq, parsedAdv.Capabilities, lim)
							reply := h.RunWith(sCtx, testoracle.RunRequest{
								Args:     []string{"upload-pack", "--stateless-rpc", sreq.RepositoryPath},
								ExtraEnv: extraEnv,
								Stdin:    reqBuf.Bytes(),
							})
							if _, wErr := streams.Writer.Write(reply); wErr != nil {
								return wErr
							}
						}

					case transport.ServiceReceivePack:
						adv := h.RunWith(sCtx, testoracle.RunRequest{
							Args: []string{"receive-pack", "--advertise-refs", sreq.RepositoryPath},
						})
						if _, wErr := streams.Writer.Write(adv); wErr != nil {
							return wErr
						}
						reqBytes, rErr := io.ReadAll(streams.Reader)
						if rErr != nil {
							return rErr
						}
						if len(reqBytes) == pktline.HeaderLength && string(reqBytes) == "0000" {
							return nil
						}
						reply := h.RunWith(sCtx, testoracle.RunRequest{
							Args:  []string{"receive-pack", "--stateless-rpc", sreq.RepositoryPath},
							Stdin: reqBytes,
						})
						_, wErr := streams.Writer.Write(reply)
						return wErr
					default:
						return errors.New("unsupported service")
					}
				}))
				_ = tssh.ServeConn(ctx, c2, sOpts)
			}(sConn)
		}
	}()

	nativeSSHDialer := tssh.DialerFunc(func(dCtx context.Context, _, _ string) (net.Conn, error) {
		var nd net.Dialer
		return nd.DialContext(dCtx, "tcp", sshLn.Addr().String())
	})

	carrier := tssh.NewCarrier(tssh.CarrierOptions{
		Dialer:          nativeSSHDialer,
		HostKeyVerifier: tssh.PinnedHostKeysVerifier(hostSigner.PublicKey()),
		Auth:            tssh.PublicKeyAuth(cliSigner),
	})
	dialOpts := transport.DefaultDialOptions()
	dialOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "ssh", Carrier: carrier})
	dialOpts.Format = object.SHA1

	sshURL := "git@oracle.local:" + repoDir
	cliObjs := newSSHMemObjStore(object.SHA1)
	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Objects = cliObjs
	fOpts.Persister = cliObjs
	fOpts.WantIDs = []object.ID{wantHeadID}

	fRes, err := transport.Fetch(ctx, sshURL, dialOpts, fOpts)
	if err != nil {
		t.Fatalf("Fetch from native git-upload-pack over SSH: %v", err)
	}
	if fRes.Version != transport.ProtocolV2 || !fRes.ObjectsPublished || len(fRes.ObtainedIDs) == 0 {
		t.Fatalf("expected ProtocolV2 non-empty fetch, got %+v", fRes)
	}

	// Push a commit from git-go back into native `git receive-pack` over SSH!
	b2ID := cliObjs.putBlob(ctx, "pushed from git-go ssh\n")
	t2ID := cliObjs.putSingleFileTree(ctx, "readme.txt", b2ID)
	c2ID := cliObjs.putCommit(ctx, t2ID, []object.ID{wantHeadID}, 1700030000, "pushed over ssh to native git\n")

	pOpts := transport.DefaultPushOptions()
	pOpts.Format = object.SHA1
	pOpts.Objects = cliObjs
	pOpts.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/heads/from-gitgo"),
		ExpectKind: transport.PushExpectAbsent,
		NewID:      c2ID,
	}}
	pRes, err := transport.Push(ctx, sshURL, dialOpts, pOpts)
	if err != nil || len(pRes.Commands) != 1 || pRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("Push to native git-receive-pack over SSH: (%+v, %v)", pRes, err)
	}

	gotRemoteHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/heads/from-gitgo")
	if gotRemoteHex != c2ID.String() {
		t.Fatalf("native git ref after SSH push = %s, want %s", gotRemoteHex, c2ID)
	}
	h.Run(ctx, repoDir, "fsck", "--full")
}
