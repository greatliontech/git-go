// Command custom-signature-and-attestations demonstrates signing and verifying
// commits with custom armored Ed25519 signature envelopes via
// object/signature.NewArmorFormat and MuxVerifier, attaching structured
// CommitSpec.ExtraHeaders provenance, and indexing JSON attestations in
// object/notes fanout trees.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/object/signature"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
)

const (
	armorOpenMarker  = "-----BEGIN ATTESTATION SIGNATURE-----"
	armorCloseMarker = "-----END ATTESTATION SIGNATURE-----"
	formatName       = "attestation-ed25519"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "custom-signature-and-attestations: %v\n", err)
		os.Exit(1)
	}
}

type slsaAttestation struct {
	PredicateType string `json:"predicateType"`
	CommitID      string `json:"commitId"`
	BuilderID     string `json:"builderId"`
	InvocationID  string `json:"invocationId"`
	Verified      bool   `json:"verified"`
}

func newEd25519ArmorSigner(priv ed25519.PrivateKey) signature.Signer {
	return signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
		sig := ed25519.Sign(priv, payload)
		b64 := base64.StdEncoding.EncodeToString(sig)
		return []byte(armorOpenMarker + "\n" + b64 + "\n" + armorCloseMarker + "\n"), nil
	})
}

func newEd25519ArmorVerifier(pub ed25519.PublicKey, signerIdentity string) signature.Verifier {
	sum := sha256.Sum256(pub)
	fp := "SHA256:" + hex.EncodeToString(sum[:8])
	keyID := strings.ToUpper(hex.EncodeToString(pub[:8]))

	return signature.VerifierFunc(func(_ context.Context, payload, rawArmor []byte, format signature.Format) (signature.VerifierOutput, error) {
		lines := strings.Split(strings.TrimSpace(string(rawArmor)), "\n")
		if len(lines) < 3 || lines[0] != armorOpenMarker || lines[len(lines)-1] != armorCloseMarker {
			return signature.VerifierOutput{Valid: false}, nil
		}
		b64Body := strings.Join(lines[1:len(lines)-1], "")
		sigBytes, err := base64.StdEncoding.DecodeString(b64Body)
		if err != nil || len(sigBytes) != ed25519.SignatureSize {
			return signature.VerifierOutput{Valid: false}, nil
		}
		valid := ed25519.Verify(pub, payload, sigBytes)
		return signature.VerifierOutput{
			Valid:       valid,
			Signer:      signerIdentity,
			KeyID:       keyID,
			Fingerprint: fp,
			TrustLevel:  "verified-builder",
			RawStatus:   []byte("format=" + format.Name()),
		}, nil
	})
}

func run(ctx context.Context, out io.Writer) error {
	const format = object.SHA256

	// 1. Register a custom ASCII-armored Ed25519 signature envelope alongside
	// built-in OpenPGP, X.509, and SSH formats.
	attestFormat, err := signature.NewArmorFormat(formatName, signature.ArmorBlock{
		OpenMarker:  armorOpenMarker,
		CloseMarker: armorCloseMarker,
	})
	if err != nil {
		return err
	}
	formats := append(signature.DefaultFormats(), attestFormat)

	seed := sha256.Sum256([]byte("gitgo-deterministic-attestation-key-v1"))
	privKey := ed25519.NewKeyFromSeed(seed[:])
	pubKey := privKey.Public().(ed25519.PublicKey)

	signer := newEd25519ArmorSigner(privKey)
	muxVerifier := signature.MuxVerifier(map[string]signature.Verifier{
		formatName: newEd25519ArmorVerifier(pubKey, "Provenance Builder <builder@example.com>"),
	})

	// 2. Build 256 signed commits carrying structured ExtraHeaders, crossing
	// DefaultFanoutPolicy's threshold to trigger automatic 2-hex-digit fanout
	// sharding in object/notes.
	notesTree, err := notes.New(format)
	if err != nil {
		return err
	}

	const commitCount = 256
	var (
		tipCommit    object.Commit
		allToPersist []object.Object
	)

	artifactBlob, err := object.NewBlob(ctx, format, object.NewStringContent("release-binary-v1\n"))
	if err != nil {
		return err
	}
	artifactEntry, err := object.NewEntry("artifact.txt", object.ModeRegular, artifactBlob)
	if err != nil {
		return err
	}
	rootTree, err := object.NewTree(ctx, format, []object.Entry{artifactEntry})
	if err != nil {
		return err
	}

	for seq := range commitCount {
		invocationID := fmt.Sprintf("inv-2026-%04d", seq)
		ident := object.Identity{
			Name:  "Provenance Builder",
			Email: "builder@example.com",
			When:  object.RecordedTime{Seconds: 1700000000 + int64(seq)},
		}
		var parents []object.Commit
		if tipCommit != nil {
			parents = []object.Commit{tipCommit}
		}
		unsigned, err := object.NewCommit(ctx, format, object.CommitSpec{
			Tree:      rootTree,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			ExtraHeaders: []object.Header{
				{Name: "attestation-schema", Value: "slsa-provenance-v1"},
				{Name: "build-invocation", Value: invocationID},
			},
			Message: object.NewStringContent(fmt.Sprintf("release build %s\n", invocationID)),
		})
		if err != nil {
			return err
		}

		signed, err := signature.SignCommit(ctx, unsigned, signer, formats...)
		if err != nil {
			return err
		}
		tipCommit = signed

		att := slsaAttestation{
			PredicateType: "https://slsa.dev/provenance/v1",
			CommitID:      signed.ID().String(),
			BuilderID:     "https://ci.example.com/builders/ed25519",
			InvocationID:  invocationID,
			Verified:      true,
		}
		attBytes, err := json.Marshal(att)
		if err != nil {
			return err
		}
		attBytes = append(attBytes, '\n')
		if _, err := notesTree.SetBytes(ctx, signed.ID(), attBytes); err != nil {
			return err
		}
	}

	builtNotes, err := notesTree.Build(ctx)
	if err != nil {
		return err
	}
	notesIdent := object.Identity{
		Name:  "Attestation Ledger",
		Email: "ledger@example.com",
		When:  object.RecordedTime{Seconds: 1700009000},
	}
	notesCommit, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      builtNotes.Root,
		Author:    notesIdent,
		Committer: notesIdent,
		Message:   object.NewStringContent("publish per-commit JSON attestations\n"),
	})
	if err != nil {
		return err
	}

	allToPersist = append(allToPersist, tipCommit)
	allToPersist = append(allToPersist, builtNotes.NewObjects...)
	allToPersist = append(allToPersist, notesCommit)

	// 3. Persist everything into a standard Git packfile on disk, close the
	// store, and reopen fresh to prove wire-level pack round-trip compatibility.
	packDir, err := os.MkdirTemp("", "gitgo-custom-sig-pack-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(packDir) }()
	if err := os.MkdirAll(filepath.Join(packDir, "pack"), 0o755); err != nil {
		return err
	}

	writerPack, err := objpack.Open(ctx, filepath.Join(packDir, "pack"), format, objpack.DefaultOptions())
	if err != nil {
		return err
	}
	if err := writerPack.Persist(ctx, allToPersist...); err != nil {
		_ = writerPack.Close()
		return fmt.Errorf("persist pack: %w", err)
	}
	packCount := len(writerPack.Packfiles())
	if err := writerPack.Close(); err != nil {
		return err
	}

	readerPack, err := objpack.Open(ctx, filepath.Join(packDir, "pack"), format, objpack.DefaultOptions())
	if err != nil {
		return err
	}
	defer func() { _ = readerPack.Close() }()

	// 4. Reload the tip signed commit from the reopened packfile and verify both
	// ExtraHeaders and the custom Ed25519 signature via MuxVerifier.
	rawTip, err := readerPack.Object(ctx, tipCommit.ID())
	if err != nil {
		return err
	}
	reloadedTip := object.BindReader(rawTip, readerPack).(object.Commit)

	headers, err := reloadedTip.ExtraHeaders(ctx)
	if err != nil {
		return err
	}
	headerMap := make(map[string]string, len(headers))
	for _, h := range headers {
		headerMap[h.Name] = h.Value
	}
	wantInv := fmt.Sprintf("inv-2026-%04d", commitCount-1)
	if headerMap["attestation-schema"] != "slsa-provenance-v1" || headerMap["build-invocation"] != wantInv {
		return fmt.Errorf("unexpected reloaded ExtraHeaders: %+v", headers)
	}

	verdict, err := signature.Verify(ctx, reloadedTip, muxVerifier, formats...)
	if err != nil {
		return fmt.Errorf("Verify reloaded tip: %w", err)
	}
	if !verdict.Signed || !verdict.Valid || verdict.SigFormat.Name() != formatName {
		return fmt.Errorf("unexpected signature verdict: %+v", verdict)
	}

	// 5. Reopen the fanout notes tree from the packfile and look up the tip's JSON attestation.
	rawNotesCommit, err := readerPack.Object(ctx, notesCommit.ID())
	if err != nil {
		return err
	}
	reloadedNotesTree, err := object.BindReader(rawNotesCommit, readerPack).(object.Commit).Tree(ctx)
	if err != nil {
		return err
	}
	boundNotesRoot := object.BindReader(reloadedNotesTree, readerPack).(object.Tree)
	rootEntries, err := boundNotesRoot.Entries(ctx)
	if err != nil {
		return err
	}
	fanoutDirs := 0
	for _, e := range rootEntries {
		if e.Mode() == object.ModeDir && len(e.Name()) == 2 {
			fanoutDirs++
		}
	}
	if fanoutDirs == 0 || fanoutDirs != len(rootEntries) {
		return fmt.Errorf("expected all root entries to be 2-hex-digit fanout directories, got %d/%d", fanoutDirs, len(rootEntries))
	}

	reopenedNotes, err := notes.Open(ctx, format, boundNotesRoot)
	if err != nil {
		return err
	}
	rawAtt, found, err := reopenedNotes.GetBytes(ctx, reloadedTip.ID())
	if err != nil {
		return err
	}
	if !found {
		return errors.New("expected attestation note for reloaded tip commit")
	}
	var decoded slsaAttestation
	if err := json.Unmarshal(rawAtt, &decoded); err != nil {
		return err
	}
	if decoded.CommitID != reloadedTip.ID().String() || decoded.InvocationID != wantInv || !decoded.Verified {
		return fmt.Errorf("unexpected decoded attestation: %+v", decoded)
	}

	fmt.Fprintf(out, "sig_format=%s signed=%v valid=%v signer=%q\n",
		verdict.SigFormat.Name(), verdict.Signed, verdict.Valid, verdict.Signer)
	fmt.Fprintf(out, "extra_schema=%s extra_invocation=%s packfiles=%d\n",
		headerMap["attestation-schema"], headerMap["build-invocation"], packCount)
	fmt.Fprintf(out, "annotated_commits=%d fanout_sharded=%v fanout_dirs=%d attestation_verified=%v\n",
		commitCount, fanoutDirs == len(rootEntries), fanoutDirs, decoded.Verified)
	return nil
}
