package signature_test

import (
	"context"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
)

func buildExampleUnsignedCommit(ctx context.Context, format object.Format) (object.Commit, error) {
	blob, err := object.NewBlob(ctx, format, object.NewStringContent("hello\n"))
	if err != nil {
		return nil, err
	}
	entry, err := object.NewEntry("README.md", object.ModeRegular, blob)
	if err != nil {
		return nil, err
	}
	tree, err := object.NewTree(ctx, format, []object.Entry{entry})
	if err != nil {
		return nil, err
	}
	ident := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When: object.RecordedTime{
			Seconds:       1700000000,
			OffsetMinutes: 0,
		},
	}
	return object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("Initial commit\n"),
	})
}

// ExampleSignCommit_openPGP demonstrates signing and verifying a commit in
// OpenPGP format through the public SignCommit and Verify seams.
func ExampleSignCommit_openPGP() {
	ctx := context.Background()
	unsigned, err := buildExampleUnsignedCommit(ctx, object.SHA1)
	if err != nil {
		panic(err)
	}

	openPGPSigner := signature.SignerFunc(func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte("-----BEGIN PGP SIGNATURE-----\n" +
			"iQIzBAABCAAdFiEEExampleOpenPGPSignature==\n" +
			"-----END PGP SIGNATURE-----\n"), nil
	})

	signed, err := signature.SignCommit(ctx, unsigned, openPGPSigner)
	if err != nil {
		panic(err)
	}

	verdict, err := signature.Verify(ctx, signed, signature.VerifierFunc(func(_ context.Context, _, _ []byte, format signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{
			Valid:  format.Name() == signature.OpenPGP.Name(),
			Signer: "Alice <alice@example.com>",
			KeyID:  "0123456789ABCDEF",
		}, nil
	}))
	if err != nil {
		panic(err)
	}
	fmt.Printf("signed=%v valid=%v format=%s signer=%s\n", verdict.Signed, verdict.Valid, verdict.SigFormat.Name(), verdict.Signer)
	// Output:
	// signed=true valid=true format=openpgp signer=Alice <alice@example.com>
}

// ExampleSignCommit_ssh demonstrates signing and verifying a SHA-256 commit in
// SSH signature format through the public SignCommit and Verify seams.
func ExampleSignCommit_ssh() {
	ctx := context.Background()
	unsigned, err := buildExampleUnsignedCommit(ctx, object.SHA256)
	if err != nil {
		panic(err)
	}

	sshSigner := signature.SignerFunc(func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte("-----BEGIN SSH SIGNATURE-----\n" +
			"U1NIU0lHAAAAAQAAADMAAAALc3NoLWVkMjU1MTk=\n" +
			"-----END SSH SIGNATURE-----\n"), nil
	})

	signed, err := signature.SignCommit(ctx, unsigned, sshSigner)
	if err != nil {
		panic(err)
	}

	verdict, err := signature.Verify(ctx, signed, signature.VerifierFunc(func(_ context.Context, _, _ []byte, format signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{
			Valid:       format.Name() == signature.SSH.Name(),
			Signer:      "alice@example.com",
			Fingerprint: "SHA256:exampleSSHKeyFingerprint",
		}, nil
	}))
	if err != nil {
		panic(err)
	}
	fmt.Printf("signed=%v valid=%v format=%s signer=%s\n", verdict.Signed, verdict.Valid, verdict.SigFormat.Name(), verdict.Signer)
	// Output:
	// signed=true valid=true format=ssh signer=alice@example.com
}

// ExampleSignTag_x509 demonstrates signing and verifying an annotated tag in
// X.509 / CMS format through the public SignTag and Verify seams.
func ExampleSignTag_x509() {
	ctx := context.Background()
	commit, err := buildExampleUnsignedCommit(ctx, object.SHA1)
	if err != nil {
		panic(err)
	}
	tagger := object.Identity{
		Name:  "Alice",
		Email: "alice@example.com",
		When: object.RecordedTime{
			Seconds:       1700000100,
			OffsetMinutes: 0,
		},
	}
	unsignedTag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  commit,
		Name:    "v1.0.0",
		Tagger:  opt.Of(tagger),
		Message: object.NewStringContent("Release v1.0.0\n"),
	})
	if err != nil {
		panic(err)
	}

	x509Signer := signature.SignerFunc(func(_ context.Context, _ []byte) ([]byte, error) {
		return []byte("-----BEGIN SIGNED MESSAGE-----\n" +
			"MIAGCSqGSIb3DQEHAqCAMIACAQExDzANBglghkgBZQMEAgEFAA==\n" +
			"-----END SIGNED MESSAGE-----\n"), nil
	})

	signedTag, err := signature.SignTag(ctx, unsignedTag, x509Signer)
	if err != nil {
		panic(err)
	}

	verdict, err := signature.Verify(ctx, signedTag, signature.VerifierFunc(func(_ context.Context, _, _ []byte, format signature.Format) (signature.VerifierOutput, error) {
		return signature.VerifierOutput{
			Valid:  format.Name() == signature.X509.Name(),
			Signer: "CN=Alice,O=Example",
		}, nil
	}))
	if err != nil {
		panic(err)
	}
	fmt.Printf("signed=%v valid=%v format=%s signer=%s\n", verdict.Signed, verdict.Valid, verdict.SigFormat.Name(), verdict.Signer)
	// Output:
	// signed=true valid=true format=x509 signer=CN=Alice,O=Example
}
