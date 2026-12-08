package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
)

// newPRTakeover intercepts pushes targeting refs/for/<branch>, creates a
// sequential refs/pulls/<N>/head reference instead, sends a human-readable
// sideband-2 message, and reports the real destination via report-status-v2.
func newPRTakeover(refs reference.Store, nextPRNumber *atomic.Uint64) transport.PushTakeover {
	return transport.PushTakeoverFunc(func(
		ctx context.Context,
		req transport.PushTakeoverRequest,
	) ([]transport.TakeoverCommandResult, error) {
		results := make([]transport.TakeoverCommandResult, 0, len(req.Groups))
		for _, g := range req.Groups {
			targetBranch := strings.TrimPrefix(g.ResolvedName.String(), "refs/for/")
			prNum := nextPRNumber.Add(1)
			prRef := reference.MustNewName(fmt.Sprintf("refs/pulls/%d/head", prNum))

			if err := reference.Apply(ctx, refs, reference.Update{
				Name: prRef,
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(g.New),
			}); err != nil {
				results = append(results, transport.TakeoverCommandResult{
					Ref:     g.ResolvedName,
					Outcome: transport.TakeoverOutcomeRejected,
					Reason:  "failed to create PR reference",
				})
				continue
			}

			req.SendBand2.WriteBand2([]byte(fmt.Sprintf("Created PR #%d targeting %s (%s)\n", prNum, targetBranch, prRef)))
			results = append(results, transport.TakeoverCommandResult{
				Ref:     g.ResolvedName,
				Outcome: transport.TakeoverOutcomeAccepted,
				Destinations: []transport.TakeoverDestinationReport{{
					Ref:       prRef,
					HasRef:    true,
					NewOID:    g.New,
					HasNewOID: true,
				}},
			})
		}
		return results, nil
	})
}

// runVirtualPRPush pushes a signed commit to refs/for/main and verifies the
// takeover created refs/pulls/1/head while leaving refs/for/main absent.
func runVirtualPRPush(
	ctx context.Context,
	env *pushDemoEnv,
	rpOpts transport.ReceivePackOptions,
	parentCommit object.Commit,
) (reference.Name, object.ID, string, error) {
	parentTree, err := parentCommit.Tree(ctx)
	if err != nil {
		return reference.Name{}, object.ID{}, "", err
	}
	prCommit, _, err := buildCommit(
		ctx,
		env.clientObjs,
		parentTree,
		[]object.Commit{parentCommit},
		"pkg/feature.go",
		"package pkg\n\nfunc Feature() string { return \"pr-1\" }\n",
		"propose feature via refs/for/main\n",
		1700001500,
		env.sshSigner,
	)
	if err != nil {
		return reference.Name{}, object.ID{}, "", err
	}

	var sideband2Buf bytes.Buffer
	pOpts := transport.DefaultPushOptions()
	pOpts.Format = object.SHA1
	pOpts.Objects = env.clientObjs
	pOpts.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/for/main"),
		ExpectKind: transport.PushExpectAbsent,
		NewID:      prCommit.ID(),
	}}
	pOpts.Events = transport.EventSinkFunc(func(ev transport.Event) {
		if ev.Kind == transport.EventProgress {
			_, _ = sideband2Buf.Write(ev.Message)
		}
	})
	prRes, _, err := runInMemoryPush(ctx, rpOpts, pOpts)
	if err != nil {
		return reference.Name{}, object.ID{}, "", fmt.Errorf("virtual refs/for/main push failed: %w", err)
	}
	if len(prRes.Commands) != 1 || len(prRes.Commands[0].ActualDestinations) != 1 {
		return reference.Name{}, object.ID{}, "", fmt.Errorf("expected report-status-v2 destination for refs/for/main, got %+v", prRes.Commands)
	}
	reportedDest := prRes.Commands[0].ActualDestinations[0].Ref

	prRefVal, err := env.serverRepo.References().Lookup(ctx, reference.MustNewName("refs/pulls/1/head"))
	if err != nil {
		return reference.Name{}, object.ID{}, "", fmt.Errorf("lookup refs/pulls/1/head: %w", err)
	}
	if prRefVal.TargetID() != prCommit.ID() {
		return reference.Name{}, object.ID{}, "", fmt.Errorf("refs/pulls/1/head = %s, want %s", prRefVal.TargetID(), prCommit.ID())
	}
	if _, err := env.serverRepo.References().Lookup(ctx, reference.MustNewName("refs/for/main")); !errors.Is(err, reference.ErrNotExist) {
		return reference.Name{}, object.ID{}, "", fmt.Errorf("expected virtual refs/for/main to remain absent, got err=%v", err)
	}
	return reportedDest, prRefVal.TargetID(), sideband2Buf.String(), nil
}
