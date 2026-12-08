package credfile_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/stores/credential/file"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestStoreValidationAndLockTimeoutClassification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-store-lock",
		"REQ-credential-precedence",
		"REQ-credential-error-data",
	)

	if _, err := credfile.OpenAll(context.Background(), nil, credfile.DefaultOptions()); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential on empty paths, got %v", err)
	}
	if _, err := credfile.Open(context.Background(), "/tmp/cred", credfile.Options{LockTimeout: -5 * time.Millisecond}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential on negative LockTimeout without UnboundedWait, got %v", err)
	}
	mem := filetree.NewMem(filetree.MemOptions{})
	for _, badRel := range []string{"", ".", "..", "sub/", "/abs", "../escape"} {
		if _, err := credfile.OpenTrees(context.Background(), []credfile.TreeTarget{{Tree: mem, Path: badRel}}, credfile.DefaultOptions()); !errors.Is(err, credential.ErrInvalidCredential) {
			t.Fatalf("OpenTrees(%q) = %v, want ErrInvalidCredential", badRel, err)
		}
	}

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	target := filepath.Join(t.TempDir(), ".git-credentials")
	heldLock, err := lockfile.Acquire(ctx, target, lockfile.AcquireOptions{BaseMode: 0o600})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = heldLock.Rollback() }()

	store, err := credfile.Open(context.Background(), target, credfile.Options{
		LockTimeout:   5 * time.Millisecond,
		CreateParents: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Validation precedes context cancellation (`REQ-credential-precedence`).
	if _, _, err := store.Get(canceledCtx, credential.Request{}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential on zero destination before canceled ctx, got %v", err)
	}
	if err := store.ReportOutcome(canceledCtx, credential.Outcome{}); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential on zero Outcome.Kind before canceled ctx, got %v", err)
	}

	dest, _ := credential.NewDestination("https", "example.com", "")
	cred, _ := credential.NewBasic(dest, "alice", "secret", credential.BasicOptions{})

	// Lock contention fails as ErrSourceFailed with LimitName="lock-timeout" and Limit=5 (`REQ-credential-store-lock`).
	outErr := store.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  cred,
	})
	var sf *credential.SourceFailedError
	if !errors.Is(outErr, credential.ErrSourceFailed) || !errors.As(outErr, &sf) {
		t.Fatalf("expected *SourceFailedError on held credential lock, got %v", outErr)
	}
	if sf.LimitName != "lock-timeout" || sf.Limit != 5 {
		t.Fatalf("SourceFailedError limit = (%q, %d), want (\"lock-timeout\", 5)", sf.LimitName, sf.Limit)
	}

	// Closing the store classifies subsequent Reject outcomes under PhaseReject.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	rejErr := store.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeRejected,
		Destination: dest,
		Credential:  cred,
	})
	var rejSF *credential.SourceFailedError
	if !errors.As(rejErr, &rejSF) || rejSF.Phase != credential.PhaseReject {
		t.Fatalf("closed store Reject error = %v (phase=%q), want PhaseReject", rejErr, rejSF.Phase)
	}
}
