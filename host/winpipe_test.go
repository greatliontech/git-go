package host_test

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOpenWindowsNamedPipeNilContextPanics(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on nil context")
		}
	}()
	_, _ = host.OpenWindowsNamedPipe(nil, `\\.\pipe\openssh-ssh-agent`) //nolint:staticcheck // intentional misuse test
}

func TestOpenWindowsNamedPipeValidationAndPlatformBehavior(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-ssh-forms",
		"REQ-credential-ssh-sources",
		"REQ-credential-precedence",
	)

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Invalid, non-pipe, SMB UNC, device, or traversal pipe paths fail before cancelled context.
	for _, bad := range []string{
		"",
		"/tmp/agent.sock",
		`C:\Users\alice\file.txt`,
		`\\.\PhysicalDrive0`,
		`\\attacker.example.com\share\pipe`,
		`\\.\pipe\`,
		`\\.\pipe\trailing\`,
		`\\.\pipe\\empty`,
		`\\.\pipe\.\dot`,
		`\\.\pipe\..\dotdot`,
		"\\\\.\\pipe\\bad\x00name",
	} {
		if _, err := host.OpenWindowsNamedPipe(cancelledCtx, bad); err == nil || errors.Is(err, context.Canceled) {
			t.Fatalf("OpenWindowsNamedPipe(%q) on cancelled ctx = %v, want validation error ahead of context.Canceled", bad, err)
		}
	}

	if _, err := host.OpenWindowsNamedPipe(cancelledCtx, `//./pipe/openssh-ssh-agent`); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenWindowsNamedPipe(cancelled) = %v, want context.Canceled", err)
	}

	if runtime.GOOS != "windows" {
		if _, err := host.OpenWindowsNamedPipe(context.Background(), `\\.\pipe\openssh-ssh-agent`); !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("OpenWindowsNamedPipe on %s = %v, want errors.ErrUnsupported", runtime.GOOS, err)
		}
	}
	if !host.HasWindowsPipePrefix(`//./PIPE/agent`) || host.HasWindowsPipePrefix(`/tmp/agent.sock`) {
		t.Fatal("HasWindowsPipePrefix mismatch")
	}
	if norm, err := host.ValidateWindowsPipePath(`//./PIPE/Sub/Agent`); err != nil || norm != `\\.\pipe\Sub\Agent` {
		t.Fatalf("ValidateWindowsPipePath = (%q, %v)", norm, err)
	}
}
