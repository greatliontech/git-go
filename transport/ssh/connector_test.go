package ssh_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	gossh "golang.org/x/crypto/ssh"
	"pgregory.net/rapid"
)

type sshMemObjStore struct {
	mu   sync.RWMutex
	fmt  object.Format
	objs map[object.ID]object.Object
}

func newSSHMemObjStore(fmt object.Format) *sshMemObjStore {
	return &sshMemObjStore{fmt: fmt, objs: make(map[object.ID]object.Object)}
}

func (s *sshMemObjStore) Format() object.Format { return s.fmt }

func (s *sshMemObjStore) Has(_ context.Context, id object.ID) (bool, error) {
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *sshMemObjStore) Object(_ context.Context, id object.ID) (object.Object, error) {
	s.mu.RLock()
	o, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return o, nil
}

func (s *sshMemObjStore) Persist(ctx context.Context, objs ...object.Object) error {
	for _, obj := range objs {
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			return err
		}
		stored, err := object.NewLazyObject(obj.ID(), obj.Kind(), object.NewBytesContent(raw), s)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.objs[obj.ID()] = stored
		s.mu.Unlock()
	}
	return nil
}

func (s *sshMemObjStore) putRaw(ctx context.Context, kind object.Kind, payload []byte) object.ID {
	content := object.NewBytesContent(slices.Clone(payload))
	id, err := object.ComputeID(ctx, s.fmt, kind, content)
	if err != nil {
		panic(err)
	}
	lazy, err := object.NewLazyObject(id, kind, content, s)
	if err != nil {
		panic(err)
	}
	s.mu.Lock()
	s.objs[id] = lazy
	s.mu.Unlock()
	return id
}

func (s *sshMemObjStore) putBlob(ctx context.Context, text string) object.ID {
	return s.putRaw(ctx, object.KindBlob, []byte(text))
}

func (s *sshMemObjStore) putSingleFileTree(ctx context.Context, name string, blobID object.ID) object.ID {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%o %s\x00", uint32(object.ModeRegular), name)
	buf.Write(blobID.RawBytes())
	return s.putRaw(ctx, object.KindTree, buf.Bytes())
}

func (s *sshMemObjStore) putCommit(ctx context.Context, treeID object.ID, parents []object.ID, ts int64, msg string) object.ID {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "tree %s\n", treeID)
	for _, p := range parents {
		fmt.Fprintf(&buf, "parent %s\n", p)
	}
	sig := fmt.Sprintf("SSH User <ssh@example.com> %d +0000", ts)
	fmt.Fprintf(&buf, "author %s\ncommitter %s\n\n%s", sig, sig, msg)
	return s.putRaw(ctx, object.KindCommit, buf.Bytes())
}

type sshMemRefStore struct {
	mu   sync.RWMutex
	fmt  object.Format
	refs map[string]reference.Value
}

func newSSHMemRefStore(fmt object.Format) *sshMemRefStore {
	return &sshMemRefStore{fmt: fmt, refs: make(map[string]reference.Value)}
}

func (r *sshMemRefStore) Format() object.Format { return r.fmt }

func (r *sshMemRefStore) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	r.mu.RLock()
	val, ok := r.refs[name.String()]
	r.mu.RUnlock()
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return val, nil
}

func (r *sshMemRefStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	r.mu.RLock()
	names := make([]string, 0, len(r.refs))
	for n := range r.refs {
		if strings.HasPrefix(n, prefix) {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	snap := make([]reference.Ref, 0, len(names))
	for _, n := range names {
		snap = append(snap, reference.Ref{
			Name:          n,
			ValidName:     reference.MustNewName(n),
			Value:         r.refs[n],
			PeelCertified: true,
		})
	}
	r.mu.RUnlock()
	for _, entry := range snap {
		if err := fn(entry); err != nil {
			return err
		}
	}
	return nil
}

func (r *sshMemRefStore) Update(_ context.Context, batch reference.Batch) (reference.BatchResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	outcomes := make([]reference.UpdateOutcome, len(batch.Updates))
	for i, u := range batch.Updates {
		cur, exists := r.refs[u.Name.String()]
		switch u.Old.Kind() {
		case reference.ExpectAbsent:
			if exists {
				err := &reference.AlreadyExistsError{Name: u.Name, Found: cur}
				outcomes[i] = reference.UpdateOutcome{Index: i, Update: u, Target: u.Name, Rejected: true, Kind: reference.ErrAlreadyExists, Found: cur, HasFound: true, Err: err}
				if !batch.Partial {
					return reference.BatchResult{Outcomes: outcomes}, err
				}
				continue
			}
		case reference.ExpectDirect:
			if !exists || !cur.IsDirect() || cur.TargetID() != u.Old.ID() {
				err := &reference.WrongOldValueError{Name: u.Name, Expected: u.Old, Found: cur}
				outcomes[i] = reference.UpdateOutcome{Index: i, Update: u, Target: u.Name, Rejected: true, Kind: reference.ErrWrongOldValue, Found: cur, HasFound: exists, Err: err}
				if !batch.Partial {
					return reference.BatchResult{Outcomes: outcomes}, err
				}
				continue
			}
		}
		switch u.New.Kind() {
		case reference.UpdateDelete:
			delete(r.refs, u.Name.String())
		case reference.UpdateSet:
			r.refs[u.Name.String()] = u.New.Value()
		}
		outcomes[i] = reference.UpdateOutcome{Index: i, Update: u, Target: u.Name, Applied: true, Found: cur, HasFound: exists}
	}
	return reference.BatchResult{Outcomes: outcomes}, nil
}

func mustGenSigner(t *testing.T) gossh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	sig, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("gossh.NewSignerFromKey: %v", err)
	}
	return sig
}

func TestSSHCarrierHostKeyMandatoryVerificationAddressFamilyVersionFallbackAndTransfer(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-dependencies",
		"REQ-carrier-ssh-forms",
		"REQ-carrier-ssh-host-key",
		"REQ-carrier-ssh-command",
		"REQ-carrier-service-program",
		"REQ-carrier-ssh-version",
		"REQ-carrier-ssh-stream",
		"REQ-carrier-address-family",
		"REQ-carrier-ssh-adapter",
		"REQ-carrier-ssh-adapter-env",
		"REQ-carrier-invalid-first",
		"REQ-carrier-cancel",
		"REQ-carrier-policy",
		"REQ-carrier-scheme-policy",
		"REQ-carrier-bounds",
		"REQ-carrier-idle",
		"REQ-carrier-close",
		"REQ-carrier-ownership",
	)

	ctx := context.Background()
	hostSigner := mustGenSigner(t)
	wrongHostSigner := mustGenSigner(t)
	clientSigner := mustGenSigner(t)

	// 1. Nil *Func adapter guards and missing HostKeyVerifier preflight BEFORE contact!
	var nilDial tssh.DialerFunc
	if _, err := nilDial.DialContext(ctx, "tcp", "127.0.0.1:22"); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("nil DialerFunc = %v, want ErrCarrierFailure", err)
	}
	var nilHK tssh.HostKeyVerifierFunc
	if err := nilHK.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{Host: "example.com"}); !errors.Is(err, tssh.ErrHostKeyRejected) {
		t.Fatalf("nil HostKeyVerifierFunc = %v, want ErrHostKeyRejected", err)
	}
	var nilAuth tssh.AuthProviderFunc
	if _, err := nilAuth.AuthMethods(ctx, tssh.AuthRequest{Host: "example.com"}); !errors.Is(err, tssh.ErrAuthenticationFailed) {
		t.Fatalf("nil AuthProviderFunc = %v, want ErrAuthenticationFailed", err)
	}
	var nilBanner tssh.BannerHandlerFunc
	if err := nilBanner.OnBanner("welcome"); err != nil {
		t.Fatalf("nil BannerHandlerFunc = %v", err)
	}

	addr, err := transport.ParseAddress("git@git.example.com:team/repo's!name.git")
	if err != nil {
		t.Fatalf("ParseAddress: %v", err)
	}

	var dialAttempts atomic.Int32
	countingDialer := tssh.DialerFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
		dialAttempts.Add(1)
		return nil, errors.New("unexpected dial")
	})

	// Missing HostKeyVerifier MUST fail BEFORE dialing (`REQ-carrier-ssh-host-key`, `REQ-carrier-invalid-first`)!
	noHKCarrier := tssh.NewCarrier(tssh.CarrierOptions{
		Dialer: countingDialer,
		Auth:   tssh.PublicKeyAuth(clientSigner),
	})
	_, err = noHKCarrier.Open(ctx, transport.ServiceRequest{
		Address:        addr,
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
	})
	if !errors.Is(err, transport.ErrCarrierFailure) || !errors.Is(err, tssh.ErrHostKeyRejected) || !errors.Is(err, credential.ErrServerUnverified) || dialAttempts.Load() != 0 {
		t.Fatalf("missing HostKeyVerifier = %v (dials=%d), want ErrCarrierFailure+ErrHostKeyRejected+ErrServerUnverified with 0 dials", err, dialAttempts.Load())
	}

	// Cancelled context after preflight fails with context.Canceled BEFORE policy callbacks or dial (`REQ-carrier-cancel`)!
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	validCarrier := tssh.NewCarrier(tssh.CarrierOptions{
		Dialer:          countingDialer,
		HostKeyVerifier: tssh.PinnedHostKeysVerifier(hostSigner.PublicKey()),
		Auth:            tssh.PublicKeyAuth(clientSigner),
	})

	// Leading `-` SSH option-lookalikes fail with ErrCarrierFailure BEFORE cancellation (`REQ-carrier-invalid-first`)!
	for _, badRaw := range []string{"git@example.com:--stateless-rpc", "ssh://-evil/repo.git"} {
		badAddr, pErr := transport.ParseAddress(badRaw)
		if pErr != nil {
			t.Fatalf("ParseAddress(%q): %v", badRaw, pErr)
		}
		if _, oErr := validCarrier.Open(cancelCtx, transport.ServiceRequest{
			Address:        badAddr,
			Service:        transport.ServiceUploadPack,
			OfferedVersion: transport.ProtocolV2,
			Bounds:         transport.DefaultCarrierBounds(),
		}); !errors.Is(oErr, transport.ErrCarrierFailure) || errors.Is(oErr, context.Canceled) || dialAttempts.Load() != 0 {
			t.Fatalf("option-lookalike %q = %v, want ErrCarrierFailure ahead of context.Canceled", badRaw, oErr)
		}
	}
	if _, err := validCarrier.Open(cancelCtx, transport.ServiceRequest{
		Address:        addr,
		Origin:         urlpolicy.Origin{Kind: urlpolicy.OriginRedirect},
		URLPolicy:      urlpolicy.AllowAll(),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
	}); !errors.Is(err, context.Canceled) || dialAttempts.Load() != 0 {
		t.Fatalf("cancelled Open = %v (dials=%d), want context.Canceled with 0 dials", err, dialAttempts.Load())
	}

	// Indirect URL denied by URLPolicy fails with ErrURLRefused BEFORE dial (`REQ-carrier-policy`)!
	if _, err := validCarrier.Open(ctx, transport.ServiceRequest{
		Address:        addr,
		Origin:         urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule},
		URLPolicy:      urlpolicy.DenyAll(),
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
	}); !errors.Is(err, urlpolicy.ErrURLRefused) || dialAttempts.Load() != 0 {
		t.Fatalf("denied URLPolicy Open = %v (dials=%d), want ErrURLRefused with 0 dials", err, dialAttempts.Load())
	}

	// 2. Host key mismatch rejects during SSH handshake BEFORE any channel/service opens!
	var serviceInvocations atomic.Int32
	srvObjs := newSSHMemObjStore(object.SHA1)
	srvRefs := newSSHMemRefStore(object.SHA1)
	blobID := srvObjs.putBlob(ctx, "ssh-payload\n")
	treeID := srvObjs.putSingleFileTree(ctx, "a.txt", blobID)
	cmID := srvObjs.putCommit(ctx, treeID, nil, 1700020000, "initial over ssh\n")
	srvRefs.refs["refs/heads/main"] = reference.MustDirect(cmID)

	srvCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if string(key.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized public key")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	var acceptGitProtocol atomic.Bool
	acceptGitProtocol.Store(true)
	var lastRepoPath atomic.Value
	var seenNetworks sync.Map

	var srvWg sync.WaitGroup
	defer srvWg.Wait()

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
				upOpts := transport.DefaultUploadPackOptions()
				upOpts.Format = object.SHA1
				upOpts.Objects = srvObjs
				upOpts.References = srvRefs
				upHandler := transport.NewUploadPackHandler(upOpts)

				rpOpts := transport.DefaultReceivePackOptions()
				rpOpts.Format = object.SHA1
				rpOpts.Objects = srvObjs
				rpOpts.Persister = srvObjs
				rpOpts.References = srvRefs
				rpOpts.Updater = srvRefs
				rpHandler := transport.NewReceivePackHandler(rpOpts)

				sOpts := tssh.DefaultServerConnOptions()
				sOpts.ServerConfig = srvCfg
				if !acceptGitProtocol.Load() {
					sOpts.AcceptedEnv = nil
				}
				sOpts.Handler = tssh.GitExecHandler(transport.ServiceHandlerFunc(func(sCtx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
					serviceInvocations.Add(1)
					lastRepoPath.Store(req.RepositoryPath)
					switch req.Service {
					case transport.ServiceUploadPack:
						return upHandler.ServeGitService(sCtx, req, streams)
					case transport.ServiceReceivePack:
						return rpHandler.ServeGitService(sCtx, req, streams)
					default:
						return errors.New("unsupported service")
					}
				}))
				_ = tssh.ServeConn(ctx, c2, sOpts)
			}(sConn)
		}
	}()

	inMemDialer := tssh.DialerFunc(func(dCtx context.Context, network, _ string) (net.Conn, error) {
		seenNetworks.Store(network, true)
		var nd net.Dialer
		return nd.DialContext(dCtx, "tcp", sshLn.Addr().String())
	})

	wrongPinCarrier := tssh.NewCarrier(tssh.CarrierOptions{
		Dialer:          inMemDialer,
		HostKeyVerifier: tssh.PinnedHostKeysVerifier(wrongHostSigner.PublicKey()),
		Auth:            tssh.PublicKeyAuth(clientSigner),
	})
	if _, err := wrongPinCarrier.Open(ctx, transport.ServiceRequest{
		Address:        addr,
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
	}); !errors.Is(err, transport.ErrCarrierFailure) || !errors.Is(err, tssh.ErrHostKeyRejected) || serviceInvocations.Load() != 0 {
		t.Fatalf("wrong pinned host key = %v (invocations=%d), want ErrCarrierFailure+ErrHostKeyRejected with 0 invocations", err, serviceInvocations.Load())
	}

	// 3. End-to-end Fetch (Protocol v2 over GIT_PROTOCOL, AddressFamilyIPv6 -> "tcp6", quoted `!` and `'` in path)
	// and Push over real encrypted golang.org/x/crypto/ssh channels!
	sshCarrier := tssh.NewCarrier(tssh.CarrierOptions{
		Dialer:          inMemDialer,
		HostKeyVerifier: tssh.PinnedHostKeysVerifier(hostSigner.PublicKey()),
		Auth:            tssh.PublicKeyAuth(clientSigner),
	})
	carriers := transport.NewCarrierSet(transport.CarrierEntry{Name: "ssh", Carrier: sshCarrier})

	dialOpts := transport.DefaultDialOptions()
	dialOpts.Carriers = carriers
	dialOpts.AddressFamily = transport.AddressFamilyIPv6
	dialOpts.Format = object.SHA1

	listRes, err := transport.ListRefs(ctx, "git@git.example.com:team/repo's!name.git", dialOpts, transport.DefaultListRefsOptions())
	if err != nil {
		t.Fatalf("ListRefs over SSH v2: %v", err)
	}
	if listRes.Version != transport.ProtocolV2 || len(listRes.Refs) != 1 || listRes.Refs[0].ID != cmID {
		t.Fatalf("unexpected SSH v2 ListRefs result: %+v", listRes)
	}
	if _, sawTCP6 := seenNetworks.Load("tcp6"); !sawTCP6 {
		t.Fatalf("AddressFamilyIPv6 did not dial tcp6")
	}
	if gotPath, _ := lastRepoPath.Load().(string); gotPath != "team/repo's!name.git" {
		t.Fatalf("SSH path quoting/dequoting mismatch: got %q, want %q", gotPath, "team/repo's!name.git")
	}

	// 4. When SSH server declines GIT_PROTOCOL env request (`AcceptGitProtocol = false`),
	// client falls back cleanly to Protocol v0 advertisement (`REQ-carrier-ssh-version`)!
	acceptGitProtocol.Store(false)
	listResV0, err := transport.ListRefs(ctx, "ssh://git@git.example.com:2222/team/repo's!name.git", dialOpts, transport.DefaultListRefsOptions())
	if err != nil {
		t.Fatalf("ListRefs over SSH with declined env: %v", err)
	}
	if listResV0.Version != transport.ProtocolV0 || len(listResV0.Refs) != 1 || listResV0.Refs[0].ID != cmID {
		t.Fatalf("expected fallback to ProtocolV0 when SSH server declines env, got %+v", listResV0)
	}
	acceptGitProtocol.Store(true)

	// Fetch into a fresh local store over SSH, then Push a new branch back over SSH!
	cliObjs := newSSHMemObjStore(object.SHA1)
	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Objects = cliObjs
	fOpts.Persister = cliObjs
	fOpts.WantIDs = []object.ID{cmID}
	fRes, err := transport.Fetch(ctx, "git@git.example.com:team/repo's!name.git", dialOpts, fOpts)
	if err != nil || len(fRes.ObtainedIDs) == 0 {
		t.Fatalf("Fetch over SSH: (%+v, %v)", fRes, err)
	}
	if ok, _ := cliObjs.Has(ctx, blobID); !ok {
		t.Fatalf("expected fetched blob in client store")
	}

	newBlobID := cliObjs.putBlob(ctx, "pushed-over-ssh\n")
	newTreeID := cliObjs.putSingleFileTree(ctx, "a.txt", newBlobID)
	newCommitID := cliObjs.putCommit(ctx, newTreeID, []object.ID{cmID}, 1700025000, "pushed over ssh\n")

	pOpts := transport.DefaultPushOptions()
	pOpts.Format = object.SHA1
	pOpts.Objects = cliObjs
	pOpts.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/heads/feature"),
		ExpectKind: transport.PushExpectAbsent,
		NewID:      newCommitID,
	}}
	pRes, err := transport.Push(ctx, "git@git.example.com:team/repo's!name.git", dialOpts, pOpts)
	if err != nil || len(pRes.Commands) != 1 || pRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("Push over SSH: (%+v, %v)", pRes, err)
	}
	if gotRef, lErr := srvRefs.Lookup(ctx, reference.MustNewName("refs/heads/feature")); lErr != nil || gotRef.TargetID() != newCommitID {
		t.Fatalf("server ref after SSH push = (%v, %v), want %s", gotRef, lErr, newCommitID)
	}

	// 5. OpenSSH Host Certificate CA verification + stderr EventProgramMessage + nonzero exit status (`ExitCode`)!
	caSigner := mustGenSigner(t)
	certHostKey := mustGenSigner(t)
	hostCert := &gossh.Certificate{
		Key:             certHostKey.PublicKey(),
		Serial:          1,
		CertType:        gossh.HostCert,
		KeyId:           "git.example.com",
		ValidPrincipals: []string{"git.example.com"},
		ValidAfter:      uint64(time.Now().Add(-time.Hour).Unix()),
		ValidBefore:     uint64(time.Now().Add(time.Hour).Unix()),
	}
	if err := hostCert.SignCert(rand.Reader, caSigner); err != nil {
		t.Fatalf("SignCert: %v", err)
	}
	certHostSigner, err := gossh.NewCertSigner(hostCert, certHostKey)
	if err != nil {
		t.Fatalf("NewCertSigner: %v", err)
	}

	certSrvCfg := &gossh.ServerConfig{
		PasswordCallback: func(conn gossh.ConnMetadata, pass []byte) (*gossh.Permissions, error) {
			if conn.User() == "git" && string(pass) == "s3cr3t" {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("bad password")
		},
	}
	certSrvCfg.AddHostKey(certHostSigner)

	certLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(cert): %v", err)
	}
	defer func() { _ = certLn.Close() }()
	srvWg.Add(1)
	go func() {
		defer srvWg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			sConn, aErr := certLn.Accept()
			if aErr != nil {
				return
			}
			connWg.Add(1)
			go func(c2 net.Conn) {
				defer connWg.Done()
				defer func() { _ = c2.Close() }()
				sOpts := tssh.DefaultServerConnOptions()
				sOpts.ServerConfig = certSrvCfg
				sOpts.Handler = tssh.GitExecHandler(transport.ServiceHandlerFunc(func(_ context.Context, _ transport.ServiceServerRequest, _ *transport.ServiceStreams) error {
					return errors.New("repository access denied")
				}))
				_ = tssh.ServeConn(ctx, c2, sOpts)
			}(sConn)
		}
	}()

	failExitDialer := tssh.DialerFunc(func(dCtx context.Context, _, _ string) (net.Conn, error) {
		var nd net.Dialer
		return nd.DialContext(dCtx, "tcp", certLn.Addr().String())
	})

	var stderrEvents []string
	var evMu sync.Mutex
	certCarrier := tssh.NewCarrier(tssh.CarrierOptions{
		Dialer: failExitDialer,
		HostKeyVerifier: tssh.CertAuthorityHostKeyVerifier(func(ca gossh.PublicKey, _ string) bool {
			return string(ca.Marshal()) == string(caSigner.PublicKey().Marshal())
		}, nil, nil),
		Auth: tssh.ChainAuthProviders(tssh.PasswordAuth("s3cr3t")),
	})
	conv, err := certCarrier.Open(ctx, transport.ServiceRequest{
		Address:        addr,
		Service:        transport.ServiceUploadPack,
		OfferedVersion: transport.ProtocolV2,
		Bounds:         transport.DefaultCarrierBounds(),
		Events: transport.EventSinkFunc(func(ev transport.Event) {
			if ev.Kind == transport.EventProgramMessage {
				evMu.Lock()
				stderrEvents = append(stderrEvents, string(ev.Message))
				evMu.Unlock()
			}
		}),
	})
	if err != nil {
		t.Fatalf("certCarrier.Open: %v", err)
	}
	_, rErr := io.ReadAll(conv.Reader())
	_ = conv.Close()
	var cferr *transport.CarrierFailureError
	if !errors.As(rErr, &cferr) || !cferr.HasExitCode || cferr.ExitCode != 128 {
		t.Fatalf("expected CarrierFailureError with ExitCode=128 on remote service error, got %v (%+v)", rErr, cferr)
	}
	evMu.Lock()
	gotStderr := strings.Join(stderrEvents, "")
	evMu.Unlock()
	if !strings.Contains(gotStderr, "repository access denied") {
		t.Fatalf("expected stderr EventProgramMessage containing error, got %q", gotStderr)
	}
}

func TestRapidSSHHostKeyPinningAuthChainAndPreflightInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-host-key",
		"REQ-carrier-invalid-first",
	)

	ctx := context.Background()
	const keyPoolSize = 4
	pool := make([]gossh.PublicKey, keyPoolSize)
	for i := range pool {
		var seed [ed25519.SeedSize]byte
		seed[0] = byte(i + 1)
		priv := ed25519.NewKeyFromSeed(seed[:])
		pub, err := gossh.NewPublicKey(priv.Public())
		if err != nil {
			t.Fatalf("NewPublicKey: %v", err)
		}
		pool[i] = pub
	}

	rapid.Check(t, func(rt *rapid.T) {
		mask := rapid.Uint8Range(0, (1<<keyPoolSize)-1).Draw(rt, "pinnedMask")
		var pinned []gossh.PublicKey
		for i := range pool {
			if mask&(1<<i) != 0 {
				pinned = append(pinned, pool[i])
			}
		}
		verifier := tssh.PinnedHostKeysVerifier(pinned...)
		candidateIdx := rapid.IntRange(0, keyPoolSize-1).Draw(rt, "candidateIdx")
		host := rapid.SampledFrom([]string{"git.example.com", "2001:db8::1", "internal.local"}).Draw(rt, "host")
		err := verifier.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
			Host:      host,
			Port:      22,
			PublicKey: pool[candidateIdx],
		})
		wantAccept := mask&(1<<candidateIdx) != 0
		if wantAccept && err != nil {
			rt.Fatalf("VerifyHostKey unexpectedly rejected pinned key %d: %v", candidateIdx, err)
		}
		if !wantAccept && !errors.Is(err, tssh.ErrHostKeyRejected) {
			rt.Fatalf("VerifyHostKey accepted unpinned key %d (mask=%04b): err=%v", candidateIdx, mask, err)
		}

		// ChainAuthProviders concatenates non-empty providers in exact order and fails only when empty.
		p1Count := rapid.IntRange(0, 2).Draw(rt, "p1Count")
		p2Count := rapid.IntRange(0, 2).Draw(rt, "p2Count")
		makeProv := func(n int, tag string) tssh.AuthProvider {
			return tssh.AuthProviderFunc(func(_ context.Context, _ tssh.AuthRequest) ([]gossh.AuthMethod, error) {
				var out []gossh.AuthMethod
				for j := range n {
					out = append(out, gossh.Password(fmt.Sprintf("%s-%d", tag, j)))
				}
				return out, nil
			})
		}
		chained := tssh.ChainAuthProviders(nil, makeProv(p1Count, "a"), makeProv(p2Count, "b"))
		methods, cErr := chained.AuthMethods(ctx, tssh.AuthRequest{Host: host, User: "git", Port: 22})
		if p1Count+p2Count == 0 {
			if !errors.Is(cErr, tssh.ErrAuthenticationFailed) {
				rt.Fatalf("empty ChainAuthProviders = %v, want ErrAuthenticationFailed", cErr)
			}
		} else if cErr != nil || len(methods) != p1Count+p2Count {
			rt.Fatalf("ChainAuthProviders len=%d err=%v, want %d", len(methods), cErr, p1Count+p2Count)
		}
	})
}

func TestNewCommandOpenerExecutesCustomSSHCommandWithHostKeyVerification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-carrier-ssh-host-key",
		"REQ-carrier-ssh-command",
	)

	ctx := context.Background()
	_, hostPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	srvCfg := &gossh.ServerConfig{
		PasswordCallback: func(c gossh.ConnMetadata, pass []byte) (*gossh.Permissions, error) {
			if c.User() == "git" && string(pass) == "pw" {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("denied")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	var srvWG sync.WaitGroup
	defer func() {
		_ = ln.Close()
		srvWG.Wait()
	}()

	var gotCmd atomic.Value
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		rawConn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer rawConn.Close()
		sConn, chans, reqs, hErr := gossh.NewServerConn(rawConn, srvCfg)
		if hErr != nil {
			return
		}
		defer sConn.Close()
		var reqWG sync.WaitGroup
		reqWG.Add(1)
		go func() {
			defer reqWG.Done()
			gossh.DiscardRequests(reqs)
		}()
		defer reqWG.Wait()

		for newCh := range chans {
			if newCh.ChannelType() != "session" {
				_ = newCh.Reject(gossh.UnknownChannelType, "unsupported")
				continue
			}
			ch, chReqs, chErr := newCh.Accept()
			if chErr != nil {
				return
			}
			for r := range chReqs {
				if r.Type == "exec" && len(r.Payload) >= 4 {
					var execPayload struct{ Command string }
					if uErr := gossh.Unmarshal(r.Payload, &execPayload); uErr == nil {
						gotCmd.Store(execPayload.Command)
					}
					if r.WantReply {
						_ = r.Reply(true, nil)
					}
					_, _ = ch.Write([]byte(`{"href":"https://lfs.example.com/repo.git/info/lfs"}`))
					_, _ = ch.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{Status: 0}))
					_ = ch.Close()
					return
				}
				if r.WantReply {
					_ = r.Reply(false, nil)
				}
			}
		}
	}()

	opener := tssh.NewCommandOpener(tssh.CarrierOptions{
		Dialer: tssh.DialerFunc(func(dCtx context.Context, _, _ string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(dCtx, "tcp", ln.Addr().String())
		}),
		HostKeyVerifier: tssh.PinnedHostKeysVerifier(hostSigner.PublicKey()),
		Auth:            tssh.PasswordAuth("pw"),
	})
	conv, err := opener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address: transport.MustParseAddress("git@example.com:org/repo.git"),
		Program: "git-lfs-authenticate",
		Args:    []string{"download"},
		Bounds:  transport.DefaultCarrierBounds(),
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand: %v", err)
	}
	out, err := io.ReadAll(conv.Reader())
	_ = conv.Close()
	if err != nil || !strings.Contains(string(out), "lfs.example.com") {
		t.Fatalf("OpenSSHCommand output = (%q, %v)", out, err)
	}
	if got, _ := gotCmd.Load().(string); got != "git-lfs-authenticate 'org/repo.git' download" {
		t.Fatalf("remote exec command = %q, want %q", got, "git-lfs-authenticate 'org/repo.git' download")
	}
}

func TestHostKeyCallbackVerifierPortFallbackRemoteAddrAndErrorWrapping(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-carrier-ssh-host-key")

	ctx := context.Background()
	hostSigner := mustGenSigner(t)
	wrongSigner := mustGenSigner(t)

	// 1. Nil callback and nil public key reject with ErrHostKeyRejected + ErrServerUnverified
	// (including ahead of context.Canceled and during NewCarrier preflight before dialing!).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	nilCB := tssh.HostKeyCallbackVerifier(nil)
	if err := nilCB.VerifyHostKey(cancelCtx, tssh.HostKeyCheckRequest{
		Host:      "example.com",
		PublicKey: hostSigner.PublicKey(),
	}); !errors.Is(err, tssh.ErrHostKeyRejected) || !errors.Is(err, credential.ErrServerUnverified) || errors.Is(err, context.Canceled) {
		t.Fatalf("HostKeyCallbackVerifier(nil) on cancelled ctx = %v, want ErrHostKeyRejected ahead of context.Canceled", err)
	}
	var dialCount atomic.Int32
	nilCBCarrier := tssh.NewCarrier(tssh.CarrierOptions{
		Dialer: tssh.DialerFunc(func(_ context.Context, _, _ string) (net.Conn, error) {
			dialCount.Add(1)
			return nil, errors.New("unexpected dial")
		}),
		HostKeyVerifier: nilCB,
		Auth:            tssh.PasswordAuth("pw"),
	})
	if _, cErr := nilCBCarrier.Open(ctx, transport.ServiceRequest{
		Address: transport.MustParseAddress("git@example.com:org/repo.git"),
		Service: transport.ServiceUploadPack,
		Bounds:  transport.DefaultCarrierBounds(),
	}); !errors.Is(cErr, tssh.ErrHostKeyRejected) || dialCount.Load() != 0 {
		t.Fatalf("NewCarrier(HostKeyCallbackVerifier(nil)).Open = %v (dials=%d), want ErrHostKeyRejected with 0 dials", cErr, dialCount.Load())
	}

	fixedCB := tssh.HostKeyCallbackVerifier(gossh.FixedHostKey(hostSigner.PublicKey()))
	if err := fixedCB.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
		Host: "example.com",
	}); !errors.Is(err, tssh.ErrHostKeyRejected) {
		t.Fatalf("HostKeyCallbackVerifier(nil PublicKey) = %v, want ErrHostKeyRejected", err)
	}

	// 2. Zero/negative ports normalize to DefaultPort (22), IPv6 hosts bracket cleanly,
	// and nil RemoteAddr receives a non-nil fallback TCPAddr.
	if tssh.DefaultPort != 22 {
		t.Fatalf("DefaultPort = %d, want 22", tssh.DefaultPort)
	}
	var gotHostPort string
	var gotRemote net.Addr
	inspectVerifier := tssh.HostKeyCallbackVerifier(func(hostname string, remote net.Addr, key gossh.PublicKey) error {
		gotHostPort = hostname
		gotRemote = remote
		return gossh.FixedHostKey(hostSigner.PublicKey())(hostname, remote, key)
	})

	if err := inspectVerifier.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
		Host:      "2001:db8::1",
		Port:      0,
		PublicKey: hostSigner.PublicKey(),
	}); err != nil {
		t.Fatalf("VerifyHostKey(IPv6 default port) = %v, want nil", err)
	}
	if gotHostPort != "[2001:db8::1]:22" {
		t.Fatalf("callback hostname = %q, want %q", gotHostPort, "[2001:db8::1]:22")
	}
	if tcpAddr, ok := gotRemote.(*net.TCPAddr); !ok || tcpAddr == nil || tcpAddr.Port != 22 {
		t.Fatalf("fallback RemoteAddr = %#v, want non-nil *net.TCPAddr{Port:22}", gotRemote)
	}

	if err := inspectVerifier.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
		Host:       "git.example.com",
		Port:       2222,
		RemoteAddr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 2222},
		PublicKey:  hostSigner.PublicKey(),
	}); err != nil {
		t.Fatalf("VerifyHostKey(custom port) = %v, want nil", err)
	}
	if gotHostPort != "git.example.com:2222" {
		t.Fatalf("callback hostname = %q, want %q", gotHostPort, "git.example.com:2222")
	}

	// 3. Mismatched host key wraps callback error into *HostKeyRejectedError with metadata and Cause.
	sentinelErr := errors.New("known_hosts key mismatch")
	rejectVerifier := tssh.HostKeyCallbackVerifier(func(_ string, _ net.Addr, _ gossh.PublicKey) error {
		return sentinelErr
	})
	err := rejectVerifier.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
		Host:       "git.example.com",
		Port:       22,
		RemoteAddr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 22},
		PublicKey:  wrongSigner.PublicKey(),
	})
	if !errors.Is(err, tssh.ErrHostKeyRejected) || !errors.Is(err, transport.ErrServerUnverified) || !errors.Is(err, sentinelErr) {
		t.Fatalf("rejected callback error = %v, want ErrHostKeyRejected + ErrServerUnverified + sentinelErr", err)
	}
	var hkErr *tssh.HostKeyRejectedError
	if !errors.As(err, &hkErr) || hkErr.Host != "git.example.com" || hkErr.RemoteAddr != "192.0.2.10:22" || hkErr.KeyAlgorithm == "" || hkErr.Fingerprint == "" {
		t.Fatalf("HostKeyRejectedError metadata incomplete: %#v", hkErr)
	}

	// 4. Existing *HostKeyRejectedError returned by callback is preserved without double-wrapping.
	origHKErr := &tssh.HostKeyRejectedError{Host: "custom.example.com", Reason: "revoked"}
	passthrough := tssh.HostKeyCallbackVerifier(func(_ string, _ net.Addr, _ gossh.PublicKey) error {
		return origHKErr
	})
	if gotErr := passthrough.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
		Host:      "git.example.com",
		PublicKey: wrongSigner.PublicKey(),
	}); gotErr != origHKErr {
		t.Fatalf("passthrough HostKeyRejectedError = %#v, want %#v", gotErr, origHKErr)
	}

	// 5. CertAuthorityHostKeyVerifier normalizes Port <= 0 to DefaultPort (22) and nil RemoteAddr
	// both when inspecting CA hostPort and when delegating plain host keys to fallback.
	var sawCAHostPort string
	var sawFallbackPort int
	caVerifier := tssh.CertAuthorityHostKeyVerifier(
		func(_ gossh.PublicKey, hp string) bool {
			sawCAHostPort = hp
			return true
		},
		nil,
		tssh.HostKeyVerifierFunc(func(_ context.Context, r tssh.HostKeyCheckRequest) error {
			sawFallbackPort = r.Port
			return nil
		}),
	)
	caKey := mustGenSigner(t)
	cert := &gossh.Certificate{
		Key:             hostSigner.PublicKey(),
		Serial:          7,
		CertType:        gossh.HostCert,
		KeyId:           "git.example.com",
		ValidPrincipals: []string{"git.example.com"},
		ValidAfter:      uint64(time.Now().Add(-time.Hour).Unix()),
		ValidBefore:     uint64(time.Now().Add(time.Hour).Unix()),
	}
	if err := cert.SignCert(rand.Reader, caKey); err != nil {
		t.Fatal(err)
	}
	if err := caVerifier.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
		Host:      "git.example.com",
		Port:      0,
		PublicKey: cert,
	}); err != nil || sawCAHostPort != "git.example.com:22" {
		t.Fatalf("CertAuthorityHostKeyVerifier(Port=0) = (%v, %q), want (nil, git.example.com:22)", err, sawCAHostPort)
	}
	if err := caVerifier.VerifyHostKey(ctx, tssh.HostKeyCheckRequest{
		Host:      "git.example.com",
		Port:      -1,
		PublicKey: hostSigner.PublicKey(),
	}); err != nil || sawFallbackPort != 22 {
		t.Fatalf("CertAuthorityHostKeyVerifier fallback(Port=-1) = (%v, %d), want (nil, 22)", err, sawFallbackPort)
	}
}

func TestMultiPublicKeyChainingAuthCallbackAndBannerEvents(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-carrier-ssh-stream",
		"REQ-credential-ssh-sources",
	)

	ctx := context.Background()
	hostSigner := mustGenSigner(t)
	unauthSigner1 := mustGenSigner(t)
	unauthSigner2 := mustGenSigner(t)
	authorizedSigner := mustGenSigner(t)

	var offeredKeys atomic.Int32
	srvCfg := &gossh.ServerConfig{
		BannerCallback: func(_ gossh.ConnMetadata) string {
			return "Welcome to https://alice:secretbanner@forge.example.com!\n"
		},
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			offeredKeys.Add(1)
			if string(key.Marshal()) == string(authorizedSigner.PublicKey().Marshal()) {
				return &gossh.Permissions{}, nil
			}
			return nil, errors.New("rejected key")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var srvWg sync.WaitGroup
	defer func() {
		_ = ln.Close()
		srvWg.Wait()
	}()
	srvWg.Add(1)
	go func() {
		defer srvWg.Done()
		var connWg sync.WaitGroup
		defer connWg.Wait()
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			connWg.Add(1)
			go func(conn net.Conn) {
				defer connWg.Done()
				defer func() { _ = conn.Close() }()
				sOpts := tssh.DefaultServerConnOptions()
				sOpts.ServerConfig = srvCfg
				sOpts.Handler = tssh.SessionHandlerFunc(func(_ context.Context, sess *tssh.SessionContext) (uint32, error) {
					_, _ = sess.Channel.Write([]byte("ok\n"))
					return 0, nil
				})
				_ = tssh.ServeConn(ctx, conn, sOpts)
			}(c)
		}
	}()

	dialer := tssh.DialerFunc(func(dCtx context.Context, _, _ string) (net.Conn, error) {
		var nd net.Dialer
		return nd.DialContext(dCtx, "tcp", ln.Addr().String())
	})

	// 0. Direct ChainAuthProviders coalescing + raw gossh.ClientConfig.Auth handshake + non-adjacent preservation!
	chainedAuth := tssh.ChainAuthProviders(
		tssh.PublicKeyAuth(unauthSigner1),
		tssh.PublicKeyAuth(unauthSigner1, unauthSigner2),
		tssh.PublicKeyAuth(authorizedSigner),
		tssh.PasswordAuth("unused-password-not-in-allowed-methods"),
	)
	directMethods, err := chainedAuth.AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22})
	if err != nil || len(directMethods) != 2 {
		t.Fatalf("ChainAuthProviders(adjacent publickey + password) = (%d, %v), want 2 methods", len(directMethods), err)
	}
	offeredKeys.Store(0)
	rawC, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	rawCliConn, _, _, err := gossh.NewClientConn(rawC, ln.Addr().String(), &gossh.ClientConfig{
		User:            "git",
		Auth:            directMethods,
		HostKeyCallback: gossh.FixedHostKey(hostSigner.PublicKey()),
	})
	if rawCliConn != nil {
		_ = rawCliConn.Close()
	}
	_ = rawC.Close()
	if err != nil {
		t.Fatalf("raw gossh.ClientConfig{Auth: directMethods} handshake failed: %v", err)
	}
	if gotOffered := offeredKeys.Load(); gotOffered != 3 {
		t.Fatalf("deduplicated offered public keys = %d, want 3 (unauth1, unauth2, authorized)", gotOffered)
	}

	nonAdjMethods, err := tssh.ChainAuthProviders(
		tssh.PublicKeyAuth(unauthSigner1),
		tssh.PasswordAuth("pw"),
		tssh.PublicKeyAuth(authorizedSigner),
	).AuthMethods(ctx, tssh.AuthRequest{Host: "forge.example.com", User: "git", Port: 22})
	if err != nil || len(nonAdjMethods) != 3 {
		t.Fatalf("ChainAuthProviders(non-adjacent publickey) = (%d, %v), want 3 methods", len(nonAdjMethods), err)
	}

	// 1. ChainAuthProviders coalesces multiple PublicKeyAuth providers into one deduplicated method,
	// AND BannerCallback emits redacted EventProgramMessage to EventSink even when BannerHandler is nil!
	chainedOpener := tssh.NewCommandOpener(tssh.CarrierOptions{
		Dialer:          dialer,
		HostKeyVerifier: tssh.PinnedHostKeysVerifier(hostSigner.PublicKey()),
		Auth:            chainedAuth,
	})
	var banners []string
	var bMu sync.Mutex
	conv, err := chainedOpener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address: transport.MustParseAddress("git@forge.example.com:org/repo.git"),
		Program: "git-lfs-authenticate",
		Args:    []string{"download"},
		Bounds:  transport.DefaultCarrierBounds(),
		Events: transport.EventSinkFunc(func(ev transport.Event) {
			if ev.Kind == transport.EventProgramMessage && ev.Phase == "banner" {
				bMu.Lock()
				banners = append(banners, string(ev.Message))
				bMu.Unlock()
			}
		}),
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand(chained PublicKeyAuth): %v", err)
	}
	body, rErr := io.ReadAll(conv.Reader())
	_ = conv.Close()
	if rErr != nil || string(body) != "ok\n" {
		t.Fatalf("chained output = (%q, %v), want (\"ok\\n\", nil)", body, rErr)
	}
	bMu.Lock()
	gotBanner := strings.Join(banners, "")
	bMu.Unlock()
	if !strings.Contains(gotBanner, "Welcome to") || strings.Contains(gotBanner, "secretbanner") {
		t.Fatalf("banner EventSink = %q, want redacted banner message", gotBanner)
	}

	// 2. ClientConfig.AuthCallback also steps sequentially through untagged custom []gossh.AuthMethod
	// entries sharing the "publickey" RFC 4252 method name!
	rawMultiOpener := tssh.NewCommandOpener(tssh.CarrierOptions{
		Dialer:          dialer,
		HostKeyVerifier: tssh.PinnedHostKeysVerifier(hostSigner.PublicKey()),
		Auth: tssh.AuthProviderFunc(func(_ context.Context, _ tssh.AuthRequest) ([]gossh.AuthMethod, error) {
			return []gossh.AuthMethod{
				gossh.PublicKeys(unauthSigner1),
				gossh.PublicKeys(authorizedSigner),
			}, nil
		}),
	})
	conv2, err := rawMultiOpener.OpenSSHCommand(ctx, transport.SSHCommandRequest{
		Address: transport.MustParseAddress("git@forge.example.com:org/repo.git"),
		Program: "git-lfs-authenticate",
		Args:    []string{"download"},
		Bounds:  transport.DefaultCarrierBounds(),
	})
	if err != nil {
		t.Fatalf("OpenSSHCommand(raw multi gossh.PublicKeys): %v", err)
	}
	body2, rErr := io.ReadAll(conv2.Reader())
	_ = conv2.Close()
	if rErr != nil || string(body2) != "ok\n" {
		t.Fatalf("raw multi output = (%q, %v)", body2, rErr)
	}
}
