// Command forge-lfs-batch-tus-locks-and-ssh demonstrates a complete Git LFS
// server supporting HTTP Batch with presigned HMAC actions, single-pass
// streaming Range downloads, mid-stream corrupt download aborts, resumable
// tus.io uploads, HTTP file locking, and pure-SSH pkt-line v3 transfers.
package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/greatliontech/git-go/lfs"
)

const lfsRepoName = "acme/assets.git"

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	tmpRoot, err := os.MkdirTemp("", "forge-lfs-showcase-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	// Open server-side LFS stores (payloads, resumable tus staging, file locks)
	// and separate client upload/download caches.
	stores, err := openLFSStores(ctx, tmpRoot)
	if err != nil {
		return err
	}
	defer func() { _ = stores.Close() }()

	hostSigner, err := deterministicEd25519Signer(0x41)
	if err != nil {
		return err
	}
	aliceSigner, err := deterministicEd25519Signer(0x42)
	if err != nil {
		return err
	}

	auth := newLFSAuth(
		lfs.NewRepositoryID(lfsRepoName),
		lfs.NewPrincipalID("user-alice"),
		[]byte("forge-lfs-action-hmac-secret"),
	)

	// Start the combined HTTP LFS server (Batch, streaming objects, tus.io, and Locks).
	httpSrv, err := startLFSHTTPServer(stores, auth)
	if err != nil {
		return err
	}
	defer httpSrv.Close()

	// Start the SSH LFS server multiplexing git-lfs-authenticate and pure-SSH v3 transfer.
	sshSrv, err := startLFSSSHServer(ctx, stores, auth, hostSigner, aliceSigner)
	if err != nil {
		return err
	}
	defer sshSrv.Close()

	// Configure HTTP exchange options that obtain short-lived Bearer tokens via SSH.
	sshOpener, sshAddr := newSSHLFSClientConfig(sshSrv.Addr(), hostSigner.PublicKey(), aliceSigner)
	baseExOpts := newHybridHTTPExchangeOptions(httpSrv.BaseURL(), sshAddr, sshOpener)

	// 1 & 2. Basic 64 KiB upload, single-pass 32 KiB holdback download, and HTTP Range GET.
	basicPair, rangeStatus, rangeLen, err := exerciseBasicAndRangeHTTP(ctx, stores, auth, httpSrv.BaseURL(), baseExOpts)
	if err != nil {
		return err
	}

	// 3. Mid-stream corruption past 32 KiB forces http.ErrAbortHandler re-panic in middleware.
	if err := exerciseMidStreamCorruption(ctx, stores, auth, httpSrv, baseExOpts); err != nil {
		return err
	}

	// 4. Resumable tus.io 1.0.0 upload from a staged 4096-byte partial PATCH.
	stagedOffset, tusAdapter, err := exerciseResumableTus(ctx, stores, auth, httpSrv.BaseURL(), baseExOpts)
	if err != nil {
		return err
	}

	// 5. HTTP File Locking lifecycle (Create, 409 conflict check, Unlock).
	httpLockPath, err := exerciseHTTPLocks(ctx, baseExOpts)
	if err != nil {
		return err
	}

	// 6. Pure-SSH pkt-line v3 upload, download, and file lock lifecycle.
	sshPair, sshLockPath, err := exercisePureSSHTransferAndLocks(ctx, stores, sshAddr, sshOpener)
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "basic_64k_oid=%s range_status=%d range_bytes=%d\n",
		basicPair.OID.Hex(), rangeStatus, rangeLen)
	fmt.Fprintf(out, "corrupt_abort_repanics=%d tus_resumed_from=%d tus_adapter=%s\n",
		httpSrv.AbortRepanicCount(), stagedOffset, tusAdapter)
	fmt.Fprintf(out, "http_lock_path=%s ssh_v3_oid=%s ssh_lock_path=%s\n",
		httpLockPath, sshPair.OID.Hex(), sshLockPath)
	return nil
}
