// Command forge-push-quarantine-and-pr-refs demonstrates pre-visibility push
// quarantine validation (fsck object checks, blob size limits, and SSH commit
// signature verification), signed push certificate verification, and virtual
// refs/for/* pull-request reference creation.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/transport"
)

const maxBlobBytes = 4096

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	env, err := setupPushDemo(ctx)
	if err != nil {
		return err
	}
	defer env.Close()

	fixedNow := time.Unix(1700002000, 0).UTC()
	nonceOpts := transport.PushCertNonceOptions{
		Secret:      []byte("forge-hmac-push-cert-secret-key"),
		Identity:    "acme/core.git",
		Clock:       object.FixedClock(fixedNow),
		SlopSeconds: 300,
	}

	var nextPRNumber atomic.Uint64
	var quarantineSessionsOpened atomic.Int32

	// Configure receive-pack with streaming quarantine, composed pre-visibility
	// verdicts, strict push-certificate nonces, and virtual refs/for/* takeover.
	rpOpts := transport.DefaultReceivePackOptions()
	rpOpts.Objects = env.serverRepo.Objects()
	rpOpts.Persister = env.serverRepo.Objects()
	rpOpts.QuarantineOpener = newQuarantineOpener(env.quarantineDir, &quarantineSessionsOpened)
	rpOpts.References = env.serverRepo.References()
	rpOpts.AllReferences = env.serverRepo.References()
	rpOpts.Updater = env.serverRepo.References()
	rpOpts.SignatureFormats = []signature.Format{signature.SSH}
	rpOpts.SignatureVerifier = env.sshVerifier
	rpOpts.Nonce = nonceOpts
	rpOpts.NoncePolicy = transport.StrictNoncePolicy()
	rpOpts.Verdict = composeForgeVerdicts(env.mainRef, maxBlobBytes, env.sshVerifier)
	rpOpts.TakeoverSelectors = transport.ParseTakeoverSelectors("refs/for")
	rpOpts.Takeover = newPRTakeover(env.serverRepo.References(), &nextPRNumber)

	// 1-3. Run three rejected pushes (fsck error, oversized blob, unsigned commit)
	// and verify zero quarantined objects leak into the backing store.
	rejectedIDs, err := runRejectedPushes(ctx, env, rpOpts)
	if err != nil {
		return err
	}
	afterRejectionsCount, err := assertNoObjectLeaks(ctx, env.serverRepo.Objects(), env.initialObjCount, rejectedIDs)
	if err != nil {
		return err
	}

	// 4. Push an SSH-signed commit with a signed push certificate to refs/heads/main,
	// then audit the archived push certificate offline.
	signedMainCommit, certRec, err := runCertifiedMainPush(ctx, env, rpOpts, fixedNow)
	if err != nil {
		return err
	}
	auditNonceOpts := nonceOpts
	auditNonceOpts.IssuedNonce = certRec.IssuedNonce
	offlineEv, err := transport.VerifyPushCertificate(
		ctx,
		object.SHA1,
		certRec.Certificate.Certificate,
		env.sshVerifier,
		true,
		false,
		auditNonceOpts,
	)
	if err != nil {
		return fmt.Errorf("offline VerifyPushCertificate: %w", err)
	}
	if !offlineEv.SignatureVerdict.Valid || offlineEv.Nonce.Status != transport.NonceOK {
		return fmt.Errorf("unexpected offline push cert audit: valid=%v nonce=%s",
			offlineEv.SignatureVerdict.Valid, offlineEv.Nonce.Status)
	}

	// 5. Push to virtual refs/for/main and verify takeover creates refs/pulls/1/head.
	reportedDest, prTip, sideband, err := runVirtualPRPush(ctx, env, rpOpts, signedMainCommit)
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "initial_objects=%d after_3_rejections=%d quarantine_sessions=%d\n",
		env.initialObjCount, afterRejectionsCount, quarantineSessionsOpened.Load())
	fmt.Fprintf(out, "certified_main_tip=%s cert_nonce=%s cert_signer=%s\n",
		signedMainCommit.ID(), offlineEv.Nonce.Status, offlineEv.SignatureVerdict.Signer)
	fmt.Fprintf(out, "takeover_dest=%s pr_tip=%s sideband=%s\n",
		reportedDest, prTip, strings.TrimSpace(sideband))
	return nil
}
