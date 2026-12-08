package signature_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
)

var (
	benchSignedCommitSink object.Commit
	benchSplitPayloadSink []byte
	benchSigVerdictSink   signature.Verdict
)

//gofresh:pure
func BenchmarkSignatures(b *testing.B) {
	ctx := context.Background()
	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("one\n"))
	if err != nil {
		b.Fatalf("NewBlob: %v", err)
	}
	baseTree, err := object.PutPaths(ctx, object.SHA1, nil,
		object.MustNewPathEntry("dir/sub/a.txt", object.ModeRegular, b1),
	)
	if err != nil {
		b.Fatalf("PutPaths: %v", err)
	}
	ident := object.Identity{
		Name:  "Alice Developer",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	baseCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      baseTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("Initial commit\n"),
	})
	if err != nil {
		b.Fatalf("NewCommit: %v", err)
	}
	pgpArmor := []byte("-----BEGIN PGP SIGNATURE-----\niQIzBAABCAAdFiEEExample==\n-----END PGP SIGNATURE-----\n")
	signer := signature.SignerFunc(func(context.Context, []byte) ([]byte, error) {
		return pgpArmor, nil
	})
	signedCommit, err := signature.SignCommit(ctx, baseCommit, signer)
	if err != nil {
		b.Fatalf("SignCommit: %v", err)
	}

	b.Run("SignCommit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			sc, err := signature.SignCommit(ctx, baseCommit, signer)
			if err != nil {
				b.Fatal(err)
			}
			benchSignedCommitSink = sc
		}
	})

	b.Run("SplitSignedCommit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			sp, err := signature.SplitObject(ctx, signedCommit)
			if err != nil || len(sp.Signature) == 0 {
				b.Fatalf("SplitObject: %v", err)
			}
			benchSplitPayloadSink = sp.Payload
		}
	})

	b.Run("VerifyCommit", func(b *testing.B) {
		verifier := signature.VerifierFunc(func(_ context.Context, _, _ []byte, fmt signature.Format) (signature.VerifierOutput, error) {
			return signature.VerifierOutput{Valid: fmt.Name() == signature.OpenPGP.Name()}, nil
		})
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			verdict, err := signature.Verify(ctx, signedCommit, verifier)
			if err != nil || !verdict.Valid {
				b.Fatalf("Verify: valid=%v err=%v", verdict.Valid, err)
			}
			benchSigVerdictSink = verdict
		}
	})
}
