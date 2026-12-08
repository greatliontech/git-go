// Command forge-http-ssh-and-git-daemon demonstrates a multi-protocol Git and
// Git LFS forge server multiplexing dynamic Smart HTTP routing, single-port
// SSH sessions (banner, Git upload/receive-pack, and LFS authentication and
// transfer), and read-only git:// TCP over shared bare stores.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
)

const httpAPIToken = "forge-pat-secret"

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	tmpRoot, err := os.MkdirTemp("", "forge-multiprotocol-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	// Seed a single bare repository and LFS storage directory shared by all three protocols.
	backend, seedCommitID, err := initForgeBackend(ctx, tmpRoot)
	if err != nil {
		return err
	}
	defer func() { _ = backend.Close() }()

	hostSigner, err := deterministicSSHSigner(11)
	if err != nil {
		return err
	}
	aliceSigner, err := deterministicSSHSigner(22)
	if err != nil {
		return err
	}

	// 1. Start dynamic /{owner}/{repo}.git Smart HTTP server.
	httpSrv, err := startSmartHTTPServer(backend, httpAPIToken)
	if err != nil {
		return err
	}
	defer httpSrv.Close()

	// 2. Start single-port :22-style SSH server multiplexing shell banners, Git, and LFS.
	sshSrv, err := startSSHServer(ctx, backend, httpSrv.BaseURL(), hostSigner, aliceSigner)
	if err != nil {
		return err
	}
	defer sshSrv.Close()

	// 3. Start read-only git:// TCP daemon with connection limiting.
	daemonSrv, err := startGitDaemon(ctx, backend)
	if err != nil {
		return err
	}
	defer daemonSrv.Close()

	// Exercise Smart HTTP: clone, authenticated push, and 404 check for unknown repos.
	httpCommitID, err := exerciseSmartHTTP(ctx, tmpRoot, httpSrv, httpAPIToken, seedCommitID)
	if err != nil {
		return err
	}

	// Exercise single-port SSH: `ssh -T` banner, Git clone + push, LFS hybrid auth, and SSH v3 LFS transfer.
	sshResult, err := exerciseSSH(ctx, tmpRoot, sshSrv.Addr(), hostSigner.PublicKey(), aliceSigner, httpCommitID)
	if err != nil {
		return err
	}

	// Exercise read-only git:// TCP daemon clone and confirm it serves the latest pushed tip.
	daemonTip, err := exerciseGitDaemon(ctx, tmpRoot, daemonSrv.Addr(), sshResult.commitID)
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "seed_commit=%s\n", seedCommitID)
	fmt.Fprintf(out, "http_commit=%s http_routes_served=%d\n", httpCommitID, httpSrv.RouteCount())
	fmt.Fprintf(out, "ssh_banner=%s\n", strings.TrimSpace(sshResult.banner))
	fmt.Fprintf(out, "ssh_commit=%s\n", sshResult.commitID)
	fmt.Fprintf(out, "lfs_hybrid_endpoint=%s lfs_ssh_oid=%s lfs_ssh_size=%d\n",
		sshResult.hybridEndpoint, sshResult.assetPair.OID.Hex(), sshResult.assetPair.Size)
	fmt.Fprintf(out, "git_daemon_tip=%s match=%v\n", daemonTip, daemonTip == sshResult.commitID)
	return nil
}
