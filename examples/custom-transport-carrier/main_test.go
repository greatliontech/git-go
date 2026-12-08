package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
)

func TestShowcase(t *testing.T) {
	ctx := context.Background()

	var out bytes.Buffer
	if err := run(ctx, &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	rendered := out.String()
	if strings.TrimSpace(rendered) == "" {
		t.Fatal("expected non-empty output")
	}
	for _, want := range []string{
		`1. git.Clone(mempipe://repo):`,
		`readme="hello over mempipe"`,
		`2. transport.Push(mempipe://repo): unpack=ok`,
		`3. transport.Fetch(mempipe://repo):`,
		`present=true`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("output missing %q:\n%s", want, rendered)
		}
	}

	// Verify SchemePolicy confinement: without AllowRegisteredCarriers, non-user-initiated
	// DefaultGitSchemePolicy denies custom schemes, while AllowRegisteredCarriers admits
	// registered "mempipe" and still blocks unregistered schemes and unknown repos.
	fabric := newMempipeFabric()
	if _, err := fabric.CreateRepo("alpha", object.SHA1); err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}

	deniedDial := transport.DefaultDialOptions()
	deniedDial.Carriers = transport.NewCarrierSet(
		transport.CarrierEntry{Name: "mempipe", Carrier: fabric.Carrier()},
	)
	deniedDial.SchemePolicy = transport.DefaultGitSchemePolicy()
	deniedDial.UserInitiated = false
	deniedPeer, err := transport.Dial(ctx, "mempipe://alpha", deniedDial)
	if err == nil {
		_, err = deniedPeer.ListRefs(ctx, transport.DefaultListRefsOptions())
		_ = deniedPeer.Close()
	}
	if !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected DefaultGitSchemePolicy alone to deny mempipe when UserInitiated=false, got %v", err)
	}

	allowedDial := fabric.DialOptions()
	allowedDial.UserInitiated = false
	peer, err := transport.Dial(ctx, "mempipe://alpha", allowedDial)
	if err != nil {
		t.Fatalf("transport.Dial(mempipe://alpha) with AllowRegisteredCarriers failed: %v", err)
	}
	// Verify persistent Protocol v2 session survives cancellation of the first
	// per-operation context across subsequent commands on the same Peer.
	callCtx1, cancel1 := context.WithCancel(ctx)
	if _, err := peer.ListRefs(callCtx1, transport.DefaultListRefsOptions()); err != nil {
		cancel1()
		_ = peer.Close()
		t.Fatalf("first peer.ListRefs over mempipe://alpha failed: %v", err)
	}
	cancel1()

	if _, err := peer.ListRefs(ctx, transport.DefaultListRefsOptions()); err != nil {
		_ = peer.Close()
		t.Fatalf("second peer.ListRefs after callCtx1 cancel failed: %v", err)
	}
	if err := peer.Close(); err != nil {
		t.Fatalf("peer.Close: %v", err)
	}

	// Dialing an unknown repository on mempipe:// must fail cleanly during stream open/discovery.
	missingPeer, err := transport.Dial(ctx, "mempipe://does-not-exist", allowedDial)
	if err == nil {
		_, err = missingPeer.ListRefs(ctx, transport.DefaultListRefsOptions())
		_ = missingPeer.Close()
	}
	if !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure for unknown mempipe repo, got %v", err)
	}
}
