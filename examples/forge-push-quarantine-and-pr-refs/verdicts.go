package main

import (
	"context"
	"fmt"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
)

// composeForgeVerdicts combines built-in branch protections with custom
// pre-visibility gates that inspect newly pushed objects inside quarantine.
func composeForgeVerdicts(
	mainRef reference.Name,
	maxBlobBytes uint64,
	sshVerifier signature.Verifier,
) transport.PushVerdict {
	return transport.ComposePushVerdicts(
		transport.DenyDeletesVerdict(),
		transport.DenyNonFastForwardsVerdict(nil),
		newFsckVerdict(),
		newMaxBlobVerdict(maxBlobBytes),
		newSignatureAndCertVerdict(mainRef, sshVerifier),
	)
}

// newFsckVerdict runs fsck.CheckObjects over req.Sets.RepositoryNew so only
// objects newly introduced by the push are checked before publication.
func newFsckVerdict() transport.PushVerdict {
	return transport.PushVerdictFunc(func(ctx context.Context, req transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
		newIDs, err := req.Sets.RepositoryNew(ctx)
		if err != nil || len(newIDs) == 0 {
			return transport.PushVerdictResult{}, err
		}
		rep, err := fsck.CheckObjects(ctx, req.Objects, newIDs, fsck.DefaultCheckObjectsOptions())
		if err != nil {
			return transport.PushVerdictResult{}, err
		}
		if rep.HasErrors() {
			return transport.PushVerdictResult{
				RejectWhole: true,
				WholeReason: "fsck policy rejected pushed objects",
			}, nil
		}
		return transport.PushVerdictResult{}, nil
	})
}

// newMaxBlobVerdict rejects any push carrying a new blob larger than maxBytes.
func newMaxBlobVerdict(maxBytes uint64) transport.PushVerdict {
	return transport.PushVerdictFunc(func(ctx context.Context, req transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
		newIDs, err := req.Sets.RepositoryNew(ctx)
		if err != nil {
			return transport.PushVerdictResult{}, err
		}
		for _, id := range newIDs {
			obj, err := req.Objects.Object(ctx, id)
			if err != nil {
				return transport.PushVerdictResult{}, err
			}
			if obj.Kind() != object.KindBlob {
				continue
			}
			sz, err := obj.Size(ctx)
			if err != nil {
				return transport.PushVerdictResult{}, err
			}
			if sz > maxBytes {
				return transport.PushVerdictResult{
					RejectWhole: true,
					WholeReason: fmt.Sprintf("blob %s (%d bytes) exceeds %d byte limit", id, sz, maxBytes),
				}, nil
			}
		}
		return transport.PushVerdictResult{}, nil
	})
}

// newSignatureAndCertVerdict enforces two policies:
//   - Direct updates to mainRef require a verified signed push certificate.
//   - Every newly pushed commit must carry a trusted SSH signature.
func newSignatureAndCertVerdict(mainRef reference.Name, verifier signature.Verifier) transport.PushVerdict {
	return transport.PushVerdictFunc(func(ctx context.Context, req transport.PushVerdictRequest) (transport.PushVerdictResult, error) {
		for _, g := range req.Groups {
			if g.Refused {
				continue
			}
			if g.ResolvedName == mainRef {
				if !req.Certificate.Present || !req.Certificate.SignatureVerdict.Valid {
					return transport.PushVerdictResult{
						GroupRejections: []transport.GroupRejection{{
							GroupIndex: g.GroupIndex,
							Reason:     "signed push certificate required for refs/heads/main",
						}},
					}, nil
				}
			}
		}

		newIDs, err := req.Sets.RepositoryNew(ctx)
		if err != nil {
			return transport.PushVerdictResult{}, err
		}
		for _, id := range newIDs {
			obj, err := req.Objects.Object(ctx, id)
			if err != nil {
				return transport.PushVerdictResult{}, err
			}
			if obj.Kind() != object.KindCommit {
				continue
			}
			verdict, err := signature.Verify(ctx, obj, verifier, signature.SSH)
			if err != nil {
				return transport.PushVerdictResult{}, err
			}
			if !verdict.Signed || !verdict.Valid {
				return transport.PushVerdictResult{
					RejectWhole: true,
					WholeReason: fmt.Sprintf("commit %s lacks a trusted SSHSIG signature", id),
				}, nil
			}
		}
		return transport.PushVerdictResult{}, nil
	})
}

// runCertifiedMainPush sends an SSH-signed commit accompanied by a signed push
// certificate satisfying the refs/heads/main verdict gate.
func runCertifiedMainPush(
	ctx context.Context,
	env *pushDemoEnv,
	rpOpts transport.ReceivePackOptions,
	fixedNow time.Time,
) (object.Commit, transport.ReceivePackRecord, error) {
	signedMainCommit, _, err := buildCommit(
		ctx,
		env.clientObjs,
		env.baseTree,
		[]object.Commit{env.baseCommit},
		"pkg/verified.go",
		"package pkg\n\nconst Verified = true\n",
		"verified release commit\n",
		1700001400,
		env.sshSigner,
	)
	if err != nil {
		return nil, transport.ReceivePackRecord{}, err
	}

	pOpts := transport.DefaultPushOptions()
	pOpts.Format = object.SHA1
	pOpts.Objects = env.clientObjs
	pOpts.Commands = []transport.ClientPushCommand{{
		Ref:        env.mainRef,
		ExpectKind: transport.PushExpectID,
		ExpectedID: env.baseCommit.ID(),
		NewID:      signedMainCommit.ID(),
	}}
	pOpts.Cert = transport.PushCertSignOptions{
		Mode:             transport.PushSignRequired,
		Signer:           env.sshSigner,
		SignatureFormats: []signature.Format{signature.SSH},
		Pusher:           "Alice <alice@acme.example>",
		SigningTime:      fixedNow,
	}
	res, rec, err := runInMemoryPush(ctx, rpOpts, pOpts)
	if err != nil {
		return nil, rec, fmt.Errorf("signed main push failed: %w", err)
	}
	if !res.Certified || !rec.Certificate.Present || !rec.Certificate.SignatureVerdict.Valid {
		return nil, rec, fmt.Errorf("expected verified push certificate, got certified=%v ev=%+v", res.Certified, rec.Certificate)
	}
	return signedMainCommit, rec, nil
}
