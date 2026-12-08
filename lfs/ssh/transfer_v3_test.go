package ssh_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPureSSHTransferV3UploadDownloadVerifyLocksAndIsolation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-ssh-open",
		"REQ-lfs-transfer-ssh-server",
		"REQ-lfs-transfer-ssh-packets",
		"REQ-lfs-transfer-ssh-status",
		"REQ-lfs-transfer-ssh-batch",
		"REQ-lfs-transfer-ssh-action",
		"REQ-lfs-transfer-ssh-get",
		"REQ-lfs-transfer-ssh-put",
		"REQ-lfs-transfer-ssh-verify",
		"REQ-lfs-transfer-ssh-locks",
		"REQ-lfs-transfer-ssh-lock-records",
		"REQ-lfs-transfer-ssh-lock-permission",
		"REQ-lfs-transfer-ssh-close",
		"REQ-lfs-transfer-server-inputs",
		"REQ-lfs-transfer-authorization",
		"REQ-lfs-transfer-minter",
		"REQ-lfs-transfer-action-binding",
		"REQ-lfs-transfer-server-batch",
		"REQ-lfs-transfer-server-duplicate",
		"REQ-lfs-transfer-server-upload",
		"REQ-lfs-transfer-server-download",
		"REQ-lfs-transfer-server-verify",
		"REQ-lfs-transfer-server-missing",
		"REQ-lfs-transfer-upload-corrupt-status",
		"REQ-lfs-transfer-lock-pagination",
		"REQ-lfs-miss-private",
	)

	ctx := context.Background()
	now := time.Date(2026, 5, 2, 10, 0, 0, 0, time.UTC)

	serverPayloads := newMemPayloadStore()
	serverLocks := newMemLockStore()

	// Pre-populate a payload available ONLY to repo-other to verify cross-repo isolation (`REQ-lfs-miss-private`).
	secretOtherBytes := []byte("cross-repo-secret-payload")
	otherRes, err := serverPayloads.UploadAvailablePayload(ctx, "repo-other", "alice", bytes.NewReader(secretOtherBytes), lfs.PayloadPair{}, lfs.DefaultIOBounds(), now)
	if err != nil {
		t.Fatalf("UploadAvailablePayload(repo-other): %v", err)
	}

	// Prepare local client payload store with two payloads (one multi-packet > 65516 bytes!).
	clientStore := newMemPayloadStore()
	largePayload := bytes.Repeat([]byte("A1B2C3D4"), 10000) // 80,000 bytes (> 65516)
	putLarge, err := clientStore.PutPayload(ctx, bytes.NewReader(largePayload), lfs.DefaultPutPayloadOptions())
	if err != nil {
		t.Fatalf("PutPayload(large): %v", err)
	}

	var srvWG sync.WaitGroup
	defer srvWG.Wait()

	makeOpener := func(repo lfs.RepositoryID, principal lfs.PrincipalID, principalName string) transport.SSHCommandOpener {
		return transport.SSHCommandOpenerFunc(func(oCtx context.Context, req transport.SSHCommandRequest) (transport.Conversation, error) {
			cmdStr, fErr := transport.FormatSSHCustomCommand(req.Program, req.Address.Path(), req.Args...)
			if fErr != nil {
				return nil, fErr
			}
			_, parsedOp, pErr := lfsssh.ParseTransferCommand(cmdStr)
			if pErr != nil {
				return nil, pErr
			}
			clientEnd, serverEnd := pktline.NewMemoryPipe()
			srvOpts := lfsssh.DefaultTransferServerOptions()
			srvOpts.Repo = repo
			srvOpts.Principal = principal
			srvOpts.PrincipalName = principalName
			srvOpts.Operation = parsedOp
			srvOpts.Payloads = serverPayloads
			srvOpts.Locks = serverLocks
			srvOpts.Clock = object.FixedClock(now)
			srvOpts.Authorizer = lfs.ServerAuthorizerFunc(func(_ context.Context, _ lfs.ServerAuthRequest) (bool, error) {
				return true, nil
			})
			srvOpts.LockAuthorizer = lfs.LockAuthorizerFunc(func(_ context.Context, _ lfs.LockAuthRequest) (bool, error) {
				return true, nil
			})
			srvOpts.ActionMinter = lfsssh.TransferActionMinterFunc(func(_ context.Context, mReq lfsssh.TransferMintRequest) (lfsssh.TransferMintResult, error) {
				tok := fmt.Sprintf("sig-%s-%s-%s", mReq.Repo, mReq.Operation, mReq.Pair.OID.Hex()[:8])
				act := lfsssh.NewAction(lfsssh.ActionSpec{ID: "act-1", Token: tok, ExpiresIn: opt.Of(int64(300))})
				var vAct lfsssh.Action
				if mReq.Operation == lfs.TransferUpload {
					vTok := fmt.Sprintf("sig-%s-verify-%s", mReq.Repo, mReq.Pair.OID.Hex()[:8])
					vAct = lfsssh.NewAction(lfsssh.ActionSpec{ID: "ver-1", Token: vTok, ExpiresIn: opt.Of(int64(300))})
				}
				return lfsssh.TransferMintResult{
					Download: act,
					Upload:   act,
					Verify:   vAct,
				}, nil
			})
			srvOpts.ActionValidator = lfsssh.TransferActionValidatorFunc(func(_ context.Context, vReq lfsssh.TransferValidateRequest) error {
				want := fmt.Sprintf("sig-%s-%s-%s", vReq.Repo, vReq.Operation, vReq.Pair.OID.Hex()[:8])
				if vReq.Token != want {
					return &transport.RequestDeniedError{Reason: "token mismatch"}
				}
				return nil
			})

			started := make(chan struct{})
			srvWG.Add(1)
			go func() {
				close(started)
				defer srvWG.Done()
				defer serverEnd.Close()
				_, _ = lfsssh.ServeTransfer(oCtx, serverEnd, serverEnd, srvOpts)
			}()
			<-started
			return newPipeConversation(clientEnd, clientEnd, clientEnd), nil
		})
	}

	// 1. Cross-repo download attempt on `repo-main` for `otherRes.Pair` MUST fail as ErrPayloadMissing, indistinguishable from a physically missing OID!
	missingOID, _ := lfs.ParseOID(strings.Repeat("f", 64))
	missingPair := lfs.PayloadPair{OID: missingOID, Size: 12}

	cOpts := lfsssh.DefaultSessionOptions()
	cOpts.Address = transport.MustParseAddress("git@example.com:org/repo-main.git")
	cOpts.Opener = makeOpener("repo-main", "bob", "Bob")
	cOpts.Clock = object.FixedClock(now)
	badCliOpts := cOpts
	badCliOpts.Clock = object.ClockFunc(nil)
	if _, err := lfsssh.NewClient(badCliOpts); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewClient(ClockFunc(nil)) = %v, want ErrInvalidOptions", err)
	}
	if _, err := lfsssh.OpenSession(ctx, badCliOpts); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("OpenSession(ClockFunc(nil)) = %v, want ErrInvalidOptions", err)
	}
	if _, err := lfsssh.NewStreamSession(ctx, newPipeConversation(strings.NewReader(""), io.Discard, nil), "ssh://git@example.com/repo.git", lfs.TransferDownload, lfsssh.DefaultTransferBounds(), object.ClockFunc(nil)); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("NewStreamSession(ClockFunc(nil)) = %v, want ErrInvalidOptions", err)
	}
	badSrvOpts := lfsssh.DefaultTransferServerOptions()
	badSrvOpts.Repo = "repo-main"
	badSrvOpts.Operation = lfs.TransferDownload
	badSrvOpts.Payloads = serverPayloads
	badSrvOpts.Clock = object.ClockFunc(nil)
	if _, err := lfsssh.ServeTransfer(ctx, strings.NewReader(""), io.Discard, badSrvOpts); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("ServeTransfer(ClockFunc(nil)) = %v, want ErrInvalidOptions", err)
	}
	sshClient, err := lfsssh.NewClient(cOpts)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	dlSink := newMemPayloadStore()
	dlCross, dlErr := sshClient.DownloadBatch(ctx, dlSink, []lfs.PayloadPair{otherRes.Pair, missingPair}, "refs/heads/main")
	if !errors.Is(dlErr, lfs.ErrPayloadMissing) {
		t.Fatalf("DownloadBatch(cross-repo + missing) = %v, want ErrPayloadMissing", dlErr)
	}
	if !errors.Is(dlCross.Outcomes[0].Err, lfs.ErrPayloadMissing) || !errors.Is(dlCross.Outcomes[1].Err, lfs.ErrPayloadMissing) {
		t.Fatalf("expected both unavailable and missing items to report ErrPayloadMissing, got %+v", dlCross.Outcomes)
	}

	// 2. Upload `putLarge.Pair` AND deduplicated `otherRes.Pair` (from client having the bytes) to `repo-main`, then download into fresh store!
	_, _ = clientStore.PutPayload(ctx, bytes.NewReader(secretOtherBytes), lfs.DefaultPutPayloadOptions())
	upRes, err := sshClient.UploadBatch(ctx, clientStore, []lfs.PayloadPair{putLarge.Pair, otherRes.Pair}, "refs/heads/main")
	if err != nil {
		t.Fatalf("UploadBatch: %v", err)
	}
	for i, out := range upRes.Outcomes {
		if !out.Uploaded || !out.Verified || out.Err != nil {
			t.Fatalf("UploadBatch outcome[%d] = %+v", i, out)
		}
	}

	// Second UploadBatch for the same pairs receives `noop` and skips re-uploading!
	upRes2, err := sshClient.UploadBatch(ctx, clientStore, []lfs.PayloadPair{putLarge.Pair, otherRes.Pair}, "refs/heads/main")
	if err != nil {
		t.Fatalf("UploadBatch(noop): %v", err)
	}
	if !upRes2.Outcomes[0].SkippedExisting || !upRes2.Outcomes[1].SkippedExisting {
		t.Fatalf("expected noop SkippedExisting on second UploadBatch, got %+v", upRes2.Outcomes)
	}

	// Download both payloads into `dlSink` and verify byte-exact equality!
	dlOK, err := sshClient.DownloadBatch(ctx, dlSink, []lfs.PayloadPair{putLarge.Pair, otherRes.Pair}, "refs/heads/main")
	if err != nil {
		t.Fatalf("DownloadBatch(after upload): %v", err)
	}
	if !dlOK.Outcomes[0].Downloaded || !dlOK.Outcomes[1].Downloaded {
		t.Fatalf("DownloadBatch outcomes = %+v", dlOK.Outcomes)
	}
	narrowSSH := &narrowSSHPayloadWriter{}
	dlNarrowRes, err := sshClient.DownloadBatch(ctx, narrowSSH, []lfs.PayloadPair{putLarge.Pair}, "refs/heads/main")
	if err != nil || len(dlNarrowRes.Outcomes) != 1 || !dlNarrowRes.Outcomes[0].Downloaded || !bytes.Equal(narrowSSH.data[putLarge.Pair], largePayload) {
		t.Fatalf("SSH DownloadBatch(1-method PayloadWriter) = (%+v, %v)", dlNarrowRes, err)
	}

	// ExecuteDownloadRow / DownloadPayload / ExecuteUploadRow upfront direction, RefName, Concurrency, and HasDownload guards!
	canceledCtx, cancelRow := context.WithCancel(ctx)
	cancelRow()
	upSessOpts := cOpts
	upSessOpts.Operation = lfs.TransferUpload
	upSess, err := lfsssh.OpenSession(ctx, upSessOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, dDirErr := upSess.ExecuteDownloadRow(canceledCtx, narrowSSH, lfsssh.BatchObjectAnswer{Pair: putLarge.Pair, HasDownload: true}, ""); !errors.Is(dDirErr, lfs.ErrInvalidOptions) {
		t.Fatalf("ExecuteDownloadRow(on upload Session, canceledCtx) = %v, want ErrInvalidOptions", dDirErr)
	}
	if _, dPayErr := upSess.DownloadPayload(canceledCtx, narrowSSH, putLarge.Pair, lfsssh.Action{}); !errors.Is(dPayErr, lfs.ErrInvalidOptions) {
		t.Fatalf("DownloadPayload(on upload Session, canceledCtx) = %v, want ErrInvalidOptions", dPayErr)
	}
	if _, _, badRefErr := upSess.ExecuteUploadRow(canceledCtx, clientStore, lfsssh.BatchObjectAnswer{Pair: putLarge.Pair, HasUpload: true}, "bad\nref"); !errors.Is(badRefErr, lfs.ErrInvalidOptions) {
		t.Fatalf("ExecuteUploadRow(newline refName, canceledCtx) = %v, want ErrInvalidOptions", badRefErr)
	}
	_ = upSess.Close()

	dlSessOpts := cOpts
	dlSessOpts.Operation = lfs.TransferDownload
	dlSess, err := lfsssh.OpenSession(ctx, dlSessOpts)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, noActErr := dlSess.ExecuteDownloadRow(ctx, narrowSSH, lfsssh.BatchObjectAnswer{Pair: putLarge.Pair, HasDownload: false}, ""); !errors.Is(noActErr, lfs.ErrEndpointUnavailable) {
		t.Fatalf("ExecuteDownloadRow(!HasDownload) = %v, want ErrEndpointUnavailable", noActErr)
	}
	_ = dlSess.Close()
	rcLarge, err := dlSink.OpenPayload(ctx, putLarge.Pair, lfs.DefaultIOBounds())
	if err != nil {
		t.Fatalf("OpenPayload(large): %v", err)
	}
	gotLarge, err := io.ReadAll(rcLarge)
	_ = rcLarge.Close()
	if err != nil || !bytes.Equal(gotLarge, largePayload) {
		t.Fatalf("downloaded large payload mismatch (len=%d err=%v)", len(gotLarge), err)
	}

	// 3. Locks over SSH: CreateLock (201), duplicate CreateLock (409 -> ErrLockHeld with Existing),
	// paginated ListAllLocks & VerifyAllLocks (ours vs theirs by PrincipalID, NOT display name!),
	// download session lock permission refusal, and Unlock (200 / 404).
	upSessOpts = cOpts
	upSessOpts.Operation = lfs.TransferUpload
	bobSess, err := lfsssh.OpenSession(ctx, upSessOpts)
	if err != nil {
		t.Fatalf("OpenSession(bob upload): %v", err)
	}
	lk1, err := bobSess.CreateLock(ctx, "assets/tex1.png", "refs/heads/main")
	if err != nil {
		t.Fatalf("CreateLock(lk1): %v", err)
	}
	// Duplicate lock fails with ErrLockHeld carrying Existing lock.
	_, dupErr := bobSess.CreateLock(ctx, "assets/tex1.png", "refs/heads/main")
	var heldErr *lfs.LockHeldError
	if !errors.As(dupErr, &heldErr) || !heldErr.HasExisting || heldErr.Existing.ID != lk1.ID {
		t.Fatalf("duplicate CreateLock = %v, want *lfs.LockHeldError(Existing=%q)", dupErr, lk1.ID)
	}
	if err := bobSess.CloseGracefully(ctx); err != nil {
		t.Fatalf("bobSess.CloseGracefully: %v", err)
	}

	// Another principal ("eve") with the SAME display name "Bob" creates a second lock; VerifyAllLocks MUST partition by PrincipalID!
	eveOpts := cOpts
	eveOpts.Opener = makeOpener("repo-main", "eve", "Bob")
	eveOpts.Operation = lfs.TransferUpload
	eveSess, err := lfsssh.OpenSession(ctx, eveOpts)
	if err != nil {
		t.Fatalf("OpenSession(eve): %v", err)
	}
	lk2, err := eveSess.CreateLock(ctx, "assets/tex2.png", "refs/heads/main")
	if err != nil {
		t.Fatalf("CreateLock(lk2): %v", err)
	}
	ours, theirs, err := eveSess.VerifyAllLocks(ctx, lfsssh.ListLocksOptions{Limit: 1})
	if err != nil {
		t.Fatalf("VerifyAllLocks: %v", err)
	}
	if len(ours) != 1 || ours[0].ID != lk2.ID || len(theirs) != 1 || theirs[0].ID != lk1.ID {
		t.Fatalf("VerifyAllLocks(eve) ours=%+v theirs=%+v, want ours=[%s] theirs=[%s]", ours, theirs, lk2.ID, lk1.ID)
	}
	// Eve cannot unlock Bob's lock without force.
	if _, err := eveSess.Unlock(ctx, lk1.ID, false, ""); !errors.Is(err, lfs.ErrBatchRejected) {
		t.Fatalf("eve Unlock(bob lock, force=false) = %v, want ErrBatchRejected(403)", err)
	}
	removed, err := eveSess.Unlock(ctx, lk2.ID, false, "")
	if err != nil || removed.ID != lk2.ID {
		t.Fatalf("eve Unlock(own lock) = (%+v, %v)", removed, err)
	}
	if _, err := eveSess.Unlock(ctx, lk2.ID, false, ""); !errors.Is(err, lfs.ErrLockNotFound) {
		t.Fatalf("Unlock(already removed) = %v, want ErrLockNotFound", err)
	}
	if err := eveSess.CloseGracefully(ctx); err != nil {
		t.Fatalf("eveSess.CloseGracefully: %v", err)
	}

	// Download session permits ListAllLocks, but refuses CreateLock and Unlock!
	dlSessOpts = cOpts
	dlSessOpts.Operation = lfs.TransferDownload
	dlSess, err = lfsssh.OpenSession(ctx, dlSessOpts)
	if err != nil {
		t.Fatalf("OpenSession(download): %v", err)
	}
	listed, err := dlSess.ListAllLocks(ctx, lfsssh.ListLocksOptions{Limit: 1})
	if err != nil || len(listed) != 1 || listed[0].ID != lk1.ID {
		t.Fatalf("download ListAllLocks = (%+v, %v)", listed, err)
	}
	if _, err := dlSess.CreateLock(ctx, "assets/new.bin", ""); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("download CreateLock = %v, want ErrInvalidOptions", err)
	}
	if _, err := dlSess.Unlock(ctx, lk1.ID, false, ""); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("download Unlock = %v, want ErrInvalidOptions", err)
	}
	if err := dlSess.CloseGracefully(ctx); err != nil {
		t.Fatalf("dlSess.CloseGracefully: %v", err)
	}
}

func TestPureSSHPacketsOverCeilingAndRepeatedCursorRejected(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-ssh-packets",
		"REQ-lfs-transfer-lock-pagination",
	)

	ctx := context.Background()

	// 1. Packet header claiming 65521 bytes (> 65520 ceiling) is rejected as malformed protocol data.
	var oversized bytes.Buffer
	oversized.WriteString("fff1") // 0xfff1 == 65521 > 65520
	oversized.Write(bytes.Repeat([]byte("a"), 64))
	conv := newPipeConversation(&oversized, io.Discard, nil)
	_, err := lfsssh.NewStreamSession(ctx, conv, "ssh://git@example.com/repo.git", lfs.TransferDownload, lfsssh.DefaultTransferBounds(), nil)
	if !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("NewStreamSession(65521-byte packet) = %v, want ErrEndpointUnavailable", err)
	}

	// 2. Server returning a repeated non-empty `next-cursor` in list-lock is rejected as ErrEndpointUnavailable!
	var srvWG sync.WaitGroup
	defer srvWG.Wait()
	clientEnd, serverEnd := pktline.NewMemoryPipe()
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		defer serverEnd.Close()
		rd := pktline.NewReader(serverEnd)
		wr := pktline.NewWriter(serverEnd)
		_, _ = wr.WriteText(ctx, "version=1")
		_, _ = wr.WriteText(ctx, "locking")
		_ = wr.WriteFlush(ctx)
		// Read version 1 + flush
		_, _ = rd.ReadPacket(ctx)
		_, _ = rd.ReadPacket(ctx)
		_, _ = wr.WriteText(ctx, "status 200")
		_ = wr.WriteFlush(ctx)
		// Respond to list-lock with looping next-cursor=loop1 twice
		for range 2 {
			for {
				p, rErr := rd.ReadPacket(ctx)
				if rErr != nil || p.Kind == pktline.KindFlush {
					break
				}
			}
			_, _ = wr.WriteText(ctx, "status 200")
			_, _ = wr.WriteText(ctx, "next-cursor=loop1")
			_ = wr.WriteDelim(ctx)
			_ = wr.WriteFlush(ctx)
		}
	}()

	sess, err := lfsssh.NewStreamSession(ctx, newPipeConversation(clientEnd, clientEnd, clientEnd), "ssh://git@example.com/repo.git", lfs.TransferDownload, lfsssh.DefaultTransferBounds(), nil)
	if err != nil {
		t.Fatalf("NewStreamSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.ListAllLocks(ctx, lfsssh.DefaultListLocksOptions()); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("ListAllLocks(repeated cursor) = %v, want ErrEndpointUnavailable", err)
	}
	_ = clientEnd.Close()
}

func TestRapidSSHBatchPairValidationAndTransferRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-batch-pairs",
		"REQ-lfs-transfer-ssh-batch",
		"REQ-lfs-transfer-ssh-get",
		"REQ-lfs-transfer-ssh-put",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 4).Draw(rt, "count")
		srcStore := newMemPayloadStore()
		srvStore := newMemPayloadStore()
		dstStore := newMemPayloadStore()

		var pairs []lfs.PayloadPair
		expectedBytes := make(map[lfs.PayloadPair][]byte, n)
		for i := range n {
			data := rapid.SliceOfN(rapid.Byte(), 1, 2048).Draw(rt, fmt.Sprintf("payload_%d", i))
			putRes, err := srcStore.PutPayload(ctx, bytes.NewReader(data), lfs.DefaultPutPayloadOptions())
			if err != nil {
				rt.Fatalf("PutPayload: %v", err)
			}
			pairs = append(pairs, putRes.Pair)
			expectedBytes[putRes.Pair] = data
		}

		// Conflicting size for the same OID must fail ValidateBatchPairs!
		conflict := []lfs.PayloadPair{
			pairs[0],
			{OID: pairs[0].OID, Size: pairs[0].Size + 1},
		}
		if _, err := lfs.ValidateBatchPairs("test", conflict); !errors.Is(err, lfs.ErrInvalidOptions) {
			rt.Fatalf("ValidateBatchPairs(conflicting size) = %v, want ErrInvalidOptions", err)
		}

		var wg sync.WaitGroup
		defer wg.Wait()
		opener := transport.SSHCommandOpenerFunc(func(oCtx context.Context, req transport.SSHCommandRequest) (transport.Conversation, error) {
			clientEnd, serverEnd := pktline.NewMemoryPipe()
			sOpts := lfsssh.DefaultTransferServerOptions()
			sOpts.Repo = "repo-prop"
			sOpts.Principal = "u1"
			sOpts.Operation = lfs.TransferOperation(req.Args[0])
			sOpts.Payloads = srvStore
			sOpts.Authorizer = lfs.ServerAuthorizerFunc(func(_ context.Context, _ lfs.ServerAuthRequest) (bool, error) {
				return true, nil
			})
			started := make(chan struct{})
			wg.Add(1)
			go func() {
				close(started)
				defer wg.Done()
				defer serverEnd.Close()
				_, _ = lfsssh.ServeTransfer(oCtx, serverEnd, serverEnd, sOpts)
			}()
			<-started
			return newPipeConversation(clientEnd, clientEnd, clientEnd), nil
		})

		sOpts := lfsssh.DefaultSessionOptions()
		sOpts.Address = transport.MustParseAddress("git@example.com:org/prop.git")
		sOpts.Opener = opener
		cli, err := lfsssh.NewClient(sOpts)
		if err != nil {
			rt.Fatalf("NewClient: %v", err)
		}
		if _, err := cli.UploadBatch(ctx, srcStore, pairs, "refs/heads/main"); err != nil {
			rt.Fatalf("UploadBatch: %v", err)
		}
		if _, err := cli.DownloadBatch(ctx, dstStore, pairs, "refs/heads/main"); err != nil {
			rt.Fatalf("DownloadBatch: %v", err)
		}
		for _, p := range pairs {
			rc, err := dstStore.OpenPayload(ctx, p, lfs.DefaultIOBounds())
			if err != nil {
				rt.Fatalf("OpenPayload(%v): %v", p, err)
			}
			got, rErr := io.ReadAll(rc)
			_ = rc.Close()
			if rErr != nil || !bytes.Equal(got, expectedBytes[p]) {
				rt.Fatalf("round-trip mismatch for %v: err=%v", p, rErr)
			}
		}
	})
}

type nonEnumeratingServerStore struct {
	base    lfs.ServerPayloadStore
	lookups int
}

func (s *nonEnumeratingServerStore) HasPayload(ctx context.Context, pair lfs.PayloadPair) (bool, error) {
	return s.base.HasPayload(ctx, pair)
}
func (s *nonEnumeratingServerStore) OpenPayload(ctx context.Context, pair lfs.PayloadPair, bounds lfs.IOBounds) (io.ReadCloser, error) {
	return s.base.OpenPayload(ctx, pair, bounds)
}
func (s *nonEnumeratingServerStore) OwningRepository() (lfs.RepositoryID, bool) {
	return s.base.OwningRepository()
}
func (s *nonEnumeratingServerStore) HasAvailability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (bool, error) {
	return s.base.HasAvailability(ctx, repo, pair)
}
func (s *nonEnumeratingServerStore) Availability(ctx context.Context, repo lfs.RepositoryID, pair lfs.PayloadPair) (lfs.AvailabilityRecord, bool, error) {
	return s.base.Availability(ctx, repo, pair)
}
func (s *nonEnumeratingServerStore) UploadAvailablePayload(ctx context.Context, repo lfs.RepositoryID, uploader lfs.PrincipalID, r io.Reader, expected lfs.PayloadPair, bounds lfs.IOBounds, now time.Time) (lfs.PutPayloadResult, error) {
	return s.base.UploadAvailablePayload(ctx, repo, uploader, r, expected, bounds, now)
}
func (s *nonEnumeratingServerStore) LookupAvailableByOID(ctx context.Context, repo lfs.RepositoryID, oid lfs.OID) (lfs.PayloadPair, bool, error) {
	s.lookups++
	return s.base.LookupAvailableByOID(ctx, repo, oid)
}

func TestSSHGetPreAuthGuardBoundedDrainAndVerifyRediscovery(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-authorization",
		"REQ-lfs-transfer-size-admission",
		"REQ-lfs-transfer-limits",
		"REQ-lfs-transfer-verify-retry",
		"REQ-lfs-transfer-retries",
	)

	ctx := context.Background()
	now := time.Date(2026, 5, 3, 10, 0, 0, 0, time.UTC)

	// 1. Unauthorized get-object MUST be rejected BEFORE LookupAvailableByOID touches storage,
	// and authorized get-object succeeds on a store WITHOUT PayloadEnumerator!
	baseStore := newMemPayloadStore()
	payload := []byte("authorized-non-enum-payload")
	upRes, err := baseStore.UploadAvailablePayload(ctx, "repo-1", "alice", bytes.NewReader(payload), lfs.PayloadPair{}, lfs.DefaultIOBounds(), now)
	if err != nil {
		t.Fatal(err)
	}
	wrappedStore := &nonEnumeratingServerStore{base: baseStore}

	var wg sync.WaitGroup
	defer wg.Wait()

	// Unauthorized attempt:
	cEnd, sEnd := pktline.NewMemoryPipe()
	denyOpts := lfsssh.DefaultTransferServerOptions()
	denyOpts.Repo = "repo-1"
	denyOpts.Principal = "intruder"
	denyOpts.Operation = lfs.TransferDownload
	denyOpts.Payloads = wrappedStore
	denyOpts.Authorizer = lfs.ServerAuthorizerFunc(func(_ context.Context, _ lfs.ServerAuthRequest) (bool, error) {
		return false, nil
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer sEnd.Close()
		_, _ = lfsssh.ServeTransfer(ctx, sEnd, sEnd, denyOpts)
	}()
	denySess, err := lfsssh.NewStreamSession(ctx, newPipeConversation(cEnd, cEnd, cEnd), "ssh://git@example.com/repo.git", lfs.TransferDownload, lfsssh.DefaultTransferBounds(), nil)
	if err != nil {
		t.Fatal(err)
	}
	dlDst := newMemPayloadStore()
	if _, gErr := denySess.DownloadPayload(ctx, dlDst, upRes.Pair, lfsssh.Action{}); !errors.Is(gErr, lfs.ErrPayloadMissing) {
		t.Fatalf("denied DownloadPayload = %v, want ErrPayloadMissing", gErr)
	}
	_ = denySess.CloseGracefully(ctx)
	if wrappedStore.lookups != 0 {
		t.Fatalf("unauthorized get-object performed %d storage lookups before repo auth, want 0", wrappedStore.lookups)
	}

	// Authorized attempt without PayloadEnumerator:
	cEnd2, sEnd2 := pktline.NewMemoryPipe()
	allowOpts := denyOpts
	allowOpts.Principal = "alice"
	allowOpts.Authorizer = lfs.ServerAuthorizerFunc(func(_ context.Context, _ lfs.ServerAuthRequest) (bool, error) {
		return true, nil
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer sEnd2.Close()
		_, _ = lfsssh.ServeTransfer(ctx, sEnd2, sEnd2, allowOpts)
	}()
	allowSess, err := lfsssh.NewStreamSession(ctx, newPipeConversation(cEnd2, cEnd2, cEnd2), "ssh://git@example.com/repo.git", lfs.TransferDownload, lfsssh.DefaultTransferBounds(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, gErr := allowSess.DownloadPayload(ctx, dlDst, upRes.Pair, lfsssh.Action{}); gErr != nil {
		t.Fatalf("authorized DownloadPayload without PayloadEnumerator failed: %v", gErr)
	}
	_ = allowSess.CloseGracefully(ctx)

	// 2. Over-limit put-object (413) aborts immediately with ErrLimitExceeded without draining unbounded body!
	cEnd3, sEnd3 := pktline.NewMemoryPipe()
	limOpts := allowOpts
	limOpts.Operation = lfs.TransferUpload
	limOpts.Bounds.PayloadBounds.MaxPayloadBytes = 4
	srvDone := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer sEnd3.Close()
		_, sErr := lfsssh.ServeTransfer(ctx, sEnd3, sEnd3, limOpts)
		srvDone <- sErr
	}()
	rd3 := pktline.NewReader(cEnd3)
	wr3 := pktline.NewWriter(cEnd3)
	_, _ = rd3.ReadPacket(ctx) // version=1
	_, _ = rd3.ReadPacket(ctx) // flush
	_, _ = wr3.WriteText(ctx, "version 1")
	_ = wr3.WriteFlush(ctx)
	_, _ = rd3.ReadPacket(ctx) // status 200
	_, _ = rd3.ReadPacket(ctx) // flush
	_, _ = wr3.WriteText(ctx, "put-object "+upRes.Pair.OID.Hex())
	_, _ = wr3.WriteText(ctx, "size=100")
	_ = wr3.WriteDelim(ctx)
	var bodyWriteWG sync.WaitGroup
	defer func() {
		_ = cEnd3.Close()
		bodyWriteWG.Wait()
	}()
	bodyWriteWG.Add(1)
	go func() {
		defer bodyWriteWG.Done()
		_, _ = wr3.WriteData(ctx, []byte("unbounded-chunk"))
	}()
	st413Pkt, r413Err := rd3.ReadPacket(ctx)
	if r413Err != nil || !strings.HasPrefix(string(st413Pkt.Payload), "status 413") {
		t.Fatalf("over-limit put-object status = (%q, %v), want status 413", st413Pkt.Payload, r413Err)
	}
	for {
		pkt, pErr := rd3.ReadPacket(ctx)
		if pErr != nil || pkt.Kind == pktline.KindFlush {
			break
		}
	}
	// Notice we never even send Flush — ServeTransfer MUST abort immediately with ErrLimitExceeded!
	if sErr := <-srvDone; !errors.Is(sErr, lfs.ErrLimitExceeded) {
		t.Fatalf("over-limit put-object server err = %v, want ErrLimitExceeded", sErr)
	}
	_ = cEnd3.Close()
	bodyWriteWG.Wait()

	// 3. Expired verify action rediscovery returning upload-without-verify MUST fail (Uploaded: true, Verified: false), NOT report Verified: true!
	curTime := now
	batchCount := 0
	verifyRediscoverOpener := transport.SSHCommandOpenerFunc(func(oCtx context.Context, _ transport.SSHCommandRequest) (transport.Conversation, error) {
		ce, se := pktline.NewMemoryPipe()
		started := make(chan struct{})
		wg.Add(1)
		go func() {
			close(started)
			defer wg.Done()
			defer se.Close()
			rd := pktline.NewReader(se)
			wr := pktline.NewWriter(se)
			_, _ = wr.WriteText(oCtx, "version=1")
			_ = wr.WriteFlush(oCtx)
			_, _ = rd.ReadPacket(oCtx)
			_, _ = rd.ReadPacket(oCtx)
			_, _ = wr.WriteText(oCtx, "status 200")
			_ = wr.WriteFlush(oCtx)
			for {
				var lines []string
				for {
					p, rErr := rd.ReadPacket(oCtx)
					if rErr != nil {
						return
					}
					if p.Kind == pktline.KindFlush {
						break
					}
					if p.Kind == pktline.KindDelim {
						for {
							bp, bErr := rd.ReadPacket(oCtx)
							if bErr != nil || bp.Kind == pktline.KindFlush {
								break
							}
						}
						break
					}
					lines = append(lines, strings.TrimSuffix(string(p.Payload), "\n"))
				}
				if len(lines) == 0 {
					return
				}
				switch {
				case lines[0] == "batch":
					batchCount++
					_, _ = wr.WriteText(oCtx, "status 200")
					_ = wr.WriteDelim(oCtx)
					if batchCount == 1 {
						_, _ = wr.WriteText(oCtx, fmt.Sprintf("%s %d upload id=u1 expires-in=300", upRes.Pair.OID.Hex(), upRes.Pair.Size))
						_, _ = wr.WriteText(oCtx, fmt.Sprintf("%s %d verify id=v1 expires-in=1", upRes.Pair.OID.Hex(), upRes.Pair.Size))
					} else {
						// Rediscovery returns upload WITHOUT verify (not noop)!
						_, _ = wr.WriteText(oCtx, fmt.Sprintf("%s %d upload id=u2 expires-in=300", upRes.Pair.OID.Hex(), upRes.Pair.Size))
					}
					_ = wr.WriteFlush(oCtx)
				case strings.HasPrefix(lines[0], "put-object "):
					curTime = now.Add(5 * time.Second) // expire verify action v1!
					_, _ = wr.WriteText(oCtx, "status 200")
					_ = wr.WriteFlush(oCtx)
				case lines[0] == "quit":
					_, _ = wr.WriteText(oCtx, "status 200")
					_ = wr.WriteFlush(oCtx)
					return
				}
			}
		}()
		<-started
		return newPipeConversation(ce, ce, ce), nil
	})
	vCliOpts := lfsssh.DefaultSessionOptions()
	vCliOpts.Address = transport.MustParseAddress("git@example.com:org/repo.git")
	vCliOpts.Opener = verifyRediscoverOpener
	vCliOpts.Clock = object.ClockFunc(func() time.Time { return curTime })
	vCliOpts.Bounds.MaxRetryDelay = 0
	vCli, err := lfsssh.NewClient(vCliOpts)
	if err != nil {
		t.Fatal(err)
	}
	clientSrc := newMemPayloadStore()
	_, _ = clientSrc.PutPayload(ctx, bytes.NewReader(payload), lfs.DefaultPutPayloadOptions())
	badVerRes, badVerErr := vCli.UploadBatch(ctx, clientSrc, []lfs.PayloadPair{upRes.Pair}, "refs/heads/main")
	if !errors.Is(badVerErr, lfs.ErrEndpointUnavailable) {
		t.Fatalf("UploadBatch(verify rediscovery without noop) = %v, want ErrEndpointUnavailable", badVerErr)
	}
	if !badVerRes.Outcomes[0].Uploaded || badVerRes.Outcomes[0].Verified {
		t.Fatalf("expected Uploaded=true, Verified=false, got %+v", badVerRes.Outcomes[0])
	}

	// 4. Upload batch enforces MaxPayloadBytes upfront with per-object 413 error row,
	// and ServeTransfer enforces IdleTimeout over non-deadline io.Pipe streams!
	cEnd4, sEnd4 := pktline.NewMemoryPipe()
	defer cEnd4.Close()
	batchLimOpts := allowOpts
	batchLimOpts.Payloads = newMemPayloadStore()
	batchLimOpts.Operation = lfs.TransferUpload
	batchLimOpts.Bounds.PayloadBounds.MaxPayloadBytes = 4
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer sEnd4.Close()
		_, _ = lfsssh.ServeTransfer(ctx, sEnd4, sEnd4, batchLimOpts)
	}()
	batchLimSess, err := lfsssh.NewStreamSession(ctx, newPipeConversation(cEnd4, cEnd4, cEnd4), "ssh://git@example.com/repo.git", lfs.TransferUpload, lfsssh.DefaultTransferBounds(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ans413, err := batchLimSess.Batch(ctx, []lfs.PayloadPair{upRes.Pair}, "refs/heads/main")
	if err != nil || len(ans413) != 1 || !errors.Is(ans413[0].Err, lfs.ErrBatchRejected) {
		t.Fatalf("Batch(over MaxPayloadBytes) = (%+v, %v), want 1 per-object 413 ErrBatchRejected", ans413, err)
	}
	var rej413 *lfs.BatchRejectedError
	if !errors.As(ans413[0].Err, &rej413) || rej413.StatusCode != 413 {
		t.Fatalf("Batch(over MaxPayloadBytes) error = %+v, want StatusCode 413", ans413[0].Err)
	}
	_ = batchLimSess.CloseGracefully(ctx)

	// Non-deadline io.Pipe stream stalled after version=1 triggers IdleTimeout!
	prIdle, pwIdle := io.Pipe()
	var outDiscard bytes.Buffer
	idleOpts := allowOpts
	idleOpts.Bounds.PayloadBounds.IdleTimeout = 25 * time.Millisecond
	_, idleErr := lfsssh.ServeTransfer(ctx, prIdle, &outDiscard, idleOpts)
	_ = pwIdle.Close()
	_ = prIdle.Close()
	if !errors.Is(idleErr, lfs.ErrLimitExceeded) {
		t.Fatalf("ServeTransfer(non-deadline stalled pipe) = %v, want ErrLimitExceeded", idleErr)
	}

	// Client-side NewStreamSession over non-deadline io.Pipe also enforces IdleTimeout!
	prCliIdle, pwCliIdle := io.Pipe()
	var cliOutDiscard bytes.Buffer
	cliIdleBounds := lfsssh.DefaultTransferBounds()
	cliIdleBounds.PayloadBounds.IdleTimeout = 25 * time.Millisecond
	_, cliIdleErr := lfsssh.NewStreamSession(
		ctx,
		newPipeConversation(prCliIdle, &cliOutDiscard, prCliIdle),
		"ssh://git@example.com/repo.git",
		lfs.TransferDownload,
		cliIdleBounds,
		nil,
	)
	_ = pwCliIdle.Close()
	_ = prCliIdle.Close()
	if !errors.Is(cliIdleErr, lfs.ErrLimitExceeded) {
		t.Fatalf("NewStreamSession(non-deadline stalled pipe) = %v, want ErrLimitExceeded", cliIdleErr)
	}

	// 5. ServeTransfer over a non-io.Closer blocking reader aborts on IdleTimeout,
	// never closes a borrowed io.ReadCloser passed as io.Reader, and returns dual
	// transport.Err* + lfs.Err* sentinels on server callback errors!
	unblockSSH := make(chan struct{})
	defer close(unblockSSH)
	if _, err := lfsssh.ServeTransfer(ctx, nonCloserSSHReader{unblock: unblockSSH}, &bytes.Buffer{}, idleOpts); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("ServeTransfer(non-Closer stalled reader) = %v, want ErrLimitExceeded", err)
	}

	borrowedSSHClosed := false
	borrowedSSHReader := &borrowedSSHReadCloser{
		unblock: unblockSSH,
		onClose: func() { borrowedSSHClosed = true },
	}
	if _, err := lfsssh.ServeTransfer(ctx, borrowedSSHReader, &bytes.Buffer{}, idleOpts); !errors.Is(err, lfs.ErrLimitExceeded) {
		t.Fatalf("ServeTransfer(borrowed ReadCloser) = %v, want ErrLimitExceeded", err)
	}
	if borrowedSSHClosed {
		t.Fatal("ServeTransfer closed caller-borrowed io.Reader!")
	}

	// Dual sentinel verification on ServeAuthenticate (denied & callback failure) and ServeTransfer (ServerAuthorizer failure).
	authDenyErr := lfsssh.ServeAuthenticate(ctx, &bytes.Buffer{}, lfsssh.AuthenticateServerOptions{
		Repo:      "repo-ssh",
		Principal: "p-1",
		Operation: lfs.TransferDownload,
		Authorizer: lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) {
			return false, nil
		}),
	})
	if !errors.Is(authDenyErr, lfs.ErrRequestDenied) || !errors.Is(authDenyErr, transport.ErrRequestDenied) {
		t.Fatalf("ServeAuthenticate(denied) = %v, want both lfs.ErrRequestDenied and transport.ErrRequestDenied", authDenyErr)
	}

	authBoomErr := lfsssh.ServeAuthenticate(ctx, &bytes.Buffer{}, lfsssh.AuthenticateServerOptions{
		Repo:      "repo-ssh",
		Principal: "p-1",
		Operation: lfs.TransferDownload,
		Authorizer: lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) {
			return false, errors.New("backend outage")
		}),
	})
	if !errors.Is(authBoomErr, lfs.ErrServingFunctionFailed) || !errors.Is(authBoomErr, transport.ErrServingFunctionFailed) {
		t.Fatalf("ServeAuthenticate(callback failure) = %v, want both lfs.ErrServingFunctionFailed and transport.ErrServingFunctionFailed", authBoomErr)
	}
}

type nonCloserSSHReader struct {
	unblock <-chan struct{}
}

func (r nonCloserSSHReader) Read([]byte) (int, error) {
	<-r.unblock
	return 0, io.EOF
}

type borrowedSSHReadCloser struct {
	unblock <-chan struct{}
	onClose func()
}

func (r *borrowedSSHReadCloser) Read([]byte) (int, error) {
	<-r.unblock
	return 0, io.EOF
}

func (r *borrowedSSHReadCloser) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}

type narrowSSHPayloadWriter struct {
	mu   sync.Mutex
	data map[lfs.PayloadPair][]byte
}

func (w *narrowSSHPayloadWriter) PutPayload(ctx context.Context, r io.Reader, opts lfs.PutPayloadOptions) (lfs.PutPayloadResult, error) {
	var buf bytes.Buffer
	pair, err := lfs.ConsumeAndVerifyInput(ctx, "put", r, opts.Expected, opts.Bounds, &buf)
	if err != nil {
		return lfs.PutPayloadResult{}, err
	}
	w.mu.Lock()
	if w.data == nil {
		w.data = make(map[lfs.PayloadPair][]byte)
	}
	w.data[pair] = bytes.Clone(buf.Bytes())
	w.mu.Unlock()
	return lfs.PutPayloadResult{Pair: pair}, nil
}
