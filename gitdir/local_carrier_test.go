package gitdir_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestNewLocalCarrierUploadReceiveAndPolicy(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-memory-dialer",
	)

	ctx := context.Background()
	root := t.TempDir()

	bareDir := filepath.Join(root, "origin.git")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Bare = true
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	bareRepo, err := gitdir.Init(ctx, bareDir, initOpts)
	if err != nil {
		t.Fatalf("gitdir.Init(bare): %v", err)
	}
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("local carrier payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bareRepo.Objects().Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}
	ent, err := object.NewEntry("README.md", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		t.Fatal(err)
	}
	if err := bareRepo.Objects().Persist(ctx, tree); err != nil {
		t.Fatal(err)
	}
	actor := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    actor,
		Committer: actor,
		Message:   object.NewStringContent("initial\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := bareRepo.Objects().Persist(ctx, commit); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, bareRepo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(commit.ID()),
	}); err != nil {
		t.Fatal(err)
	}
	commitID := commit.ID()

	lcOpts := gitdir.DefaultLocalCarrierOptions()
	lcOpts.StartingDir = root
	carrier := gitdir.NewLocalCarrier(lcOpts)

	dial := transport.DefaultDialOptions()
	dial.Carriers = dial.Carriers.WithCarrier("file", carrier)
	dial.SchemePolicy = transport.AllowAllSchemes()

	// 1. Relative local path without `.git` suffix (including trailing `/` and `\`) resolves `origin.git` and lists refs via UploadPack.
	for _, relTarget := range []string{"origin", "origin/", `origin\`} {
		peer, err := transport.Dial(ctx, relTarget, dial)
		if err != nil {
			t.Fatalf("transport.Dial(%q): %v", relTarget, err)
		}
		listRes, err := peer.ListRefs(ctx, transport.DefaultListRefsOptions())
		_ = peer.Close()
		if err != nil {
			t.Fatalf("peer.ListRefs(%q): %v", relTarget, err)
		}
		if len(listRes.Refs) == 0 {
			t.Fatalf("expected advertised refs from local carrier for %q", relTarget)
		}
	}

	// 2. `file://` URL resolves and pushes a new branch via ReceivePack with a stateful client Events sink (verifying no server/client goroutine race).
	var clientEvents []transport.Event
	eventsDial := dial
	eventsDial.Events = transport.EventSinkFunc(func(ev transport.Event) {
		clientEvents = append(clientEvents, ev)
	})
	filePeer, err := transport.Dial(ctx, "file://"+bareDir, eventsDial)
	if err != nil {
		t.Fatalf("transport.Dial(file://): %v", err)
	}
	defer func() { _ = filePeer.Close() }()
	pushOpts := transport.DefaultPushOptions()
	pushOpts.Format = object.SHA1
	pushOpts.Objects = bareRepo.Objects()
	pushOpts.Events = eventsDial.Events
	pushOpts.Commands = []transport.ClientPushCommand{
		{
			Ref:        reference.MustNewName("refs/heads/feature"),
			ExpectKind: transport.PushExpectAbsent,
			NewID:      commitID,
		},
	}
	pushRes, err := filePeer.Push(ctx, pushOpts)
	if err != nil {
		t.Fatalf("filePeer.Push: %v", err)
	}
	if len(pushRes.Commands) != 1 || pushRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("unexpected push commands: %+v", pushRes.Commands)
	}
	_ = clientEvents
	_ = gitdir.Close(bareRepo)

	// 3. URLPolicy rejection surfaces cleanly before opening repository.
	denied := errors.New("denied by policy")
	denyDial := dial
	denyDial.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error {
		return denied
	})
	denyPeer, err := transport.Dial(ctx, bareDir, denyDial)
	if err != nil {
		t.Fatalf("transport.Dial(deny): %v", err)
	}
	defer func() { _ = denyPeer.Close() }()
	if _, err := denyPeer.ListRefs(ctx, transport.DefaultListRefsOptions()); !errors.Is(err, denied) {
		t.Fatalf("ListRefs under deny policy = %v, want %v", err, denied)
	}

	// 4. Missing local repository returns repository.ErrNoRepository.
	missingPeer, err := transport.Dial(ctx, filepath.Join(root, "does-not-exist"), dial)
	if err != nil {
		t.Fatalf("transport.Dial(missing): %v", err)
	}
	defer func() { _ = missingPeer.Close() }()
	if _, err := missingPeer.ListRefs(ctx, transport.DefaultListRefsOptions()); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("ListRefs(missing) = %v, want ErrNoRepository", err)
	}

	// 5. Non-local address passed directly to carrier fails as CarrierFailureError.
	httpsAddr, err := transport.ParseAddress("https://example.com/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := carrier.Open(ctx, transport.ServiceRequest{
		Service: transport.ServiceUploadPack,
		Address: httpsAddr,
	}); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("carrier.Open(https) = %v, want ErrCarrierFailure", err)
	}

	// 6. Open.Trust runs before repository config parsing and receives StartingDir.
	untrustedBrokenDir := filepath.Join(root, "untrusted-broken.git")
	ubRepo, err := gitdir.Init(ctx, untrustedBrokenDir, initOpts)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(ubRepo)
	if err := os.WriteFile(filepath.Join(untrustedBrokenDir, "config"), []byte("[broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	trustDenied := errors.New("local carrier trust denied")
	var gotTrustCand gitdir.Candidate
	trustCarrierOpts := gitdir.DefaultLocalCarrierOptions()
	trustCarrierOpts.StartingDir = root
	trustCarrierOpts.Open.Trust = func(_ context.Context, cand gitdir.Candidate) error {
		gotTrustCand = cand
		return trustDenied
	}
	trustDial := dial
	trustDial.Carriers = trustDial.Carriers.WithCarrier("file", gitdir.NewLocalCarrier(trustCarrierOpts))
	trustPeer, err := transport.Dial(ctx, "untrusted-broken", trustDial)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = trustPeer.Close() }()
	if _, err := trustPeer.ListRefs(ctx, transport.DefaultListRefsOptions()); !errors.Is(err, trustDenied) {
		t.Fatalf("ListRefs(untrusted + broken config) = %v, want %v", err, trustDenied)
	}
	if gotTrustCand.StartingDir != fsio.CanonicalizeBestEffort(root) {
		t.Fatalf("Trust Candidate.StartingDir = %q, want %q", gotTrustCand.StartingDir, fsio.CanonicalizeBestEffort(root))
	}
}
