package sshsig_test

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/object/signature/sshsig"
)

func ExampleSignArmored() {
	ctx := context.Background()
	seed := make([]byte, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)

	payload := []byte("hello sshsig\n")
	armored, err := sshsig.SignArmored(ctx, priv, payload, sshsig.DefaultSignOptions())
	if err != nil {
		panic(err)
	}

	cand, err := sshsig.VerifyArmored(ctx, payload, armored, sshsig.DefaultVerifyOptions())
	if err != nil {
		panic(err)
	}
	fmt.Println(strings.HasPrefix(string(armored), sshsig.ArmorBegin))
	fmt.Println(cand.PublicKey.Algorithm(), cand.Namespace, cand.HashAlgorithm)
	// Output:
	// true
	// ssh-ed25519 git sha512
}

func ExampleNewSigner() {
	ctx := context.Background()
	seed := make([]byte, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	expectedPub, err := sshsig.PublicKeyFromCrypto(priv.Public())
	if err != nil {
		panic(err)
	}

	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	tree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		panic(err)
	}
	unsignedCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("Initial signed commit\n"),
	})
	if err != nil {
		panic(err)
	}

	signer, err := sshsig.NewSigner(priv, sshsig.DefaultSignOptions())
	if err != nil {
		panic(err)
	}
	signedCommit, err := signature.SignCommit(ctx, unsignedCommit, signer)
	if err != nil {
		panic(err)
	}

	verifier, err := sshsig.NewVerifier(sshsig.TrustEvaluatorFunc(func(_ context.Context, cand sshsig.TrustCandidate) (sshsig.TrustVerdict, error) {
		if cand.PublicKey == expectedPub {
			return sshsig.TrustVerdict{
				Trusted:    true,
				Principal:  "alice@example.com",
				TrustLevel: "fully",
			}, nil
		}
		return sshsig.TrustVerdict{Trusted: false}, nil
	}), sshsig.DefaultVerifyOptions())
	if err != nil {
		panic(err)
	}

	verdict, err := signature.Verify(ctx, signedCommit, verifier)
	if err != nil {
		panic(err)
	}
	fmt.Println(verdict.Signed, verdict.Valid, verdict.Signer)
	// Output:
	// true true alice@example.com
}
