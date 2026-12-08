package ssh_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/ssh"
	gossh "golang.org/x/crypto/ssh"
)

func ExamplePinnedHostKeysVerifier() {
	ctx := context.Background()
	pinnedKey, err := gossh.NewPublicKey(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize)).Public())
	if err != nil {
		panic(err)
	}
	otherKey, err := gossh.NewPublicKey(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize)).Public())
	if err != nil {
		panic(err)
	}

	verifier := ssh.PinnedHostKeysVerifier(pinnedKey)
	addr := transport.MustParseAddress("ssh://git@git.example/team/repo.git")

	errPinned := verifier.VerifyHostKey(ctx, ssh.HostKeyCheckRequest{
		Host:      "git.example",
		Port:      ssh.DefaultPort,
		PublicKey: pinnedKey,
		Address:   addr,
	})
	errOther := verifier.VerifyHostKey(ctx, ssh.HostKeyCheckRequest{
		Host:      "git.example",
		Port:      ssh.DefaultPort,
		PublicKey: otherKey,
		Address:   addr,
	})

	fmt.Printf("pinned_ok=%v other_rejected=%v server_unverified=%v\n",
		errPinned == nil,
		errors.Is(errOther, ssh.ErrHostKeyRejected),
		errors.Is(errOther, transport.ErrServerUnverified),
	)
	// Output:
	// pinned_ok=true other_rejected=true server_unverified=true
}
