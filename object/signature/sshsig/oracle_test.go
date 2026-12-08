//go:build gitgo_oracle

package sshsig

import (
	"bytes"
	"context"
	"encoding/base64"
	"github.com/greatliontech/git-go/lib/opt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/stipulator/stipulate"
)

func runSSHKeygen(t *testing.T, ctx context.Context, bin, homeDir string, stdin []byte, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + homeDir,
		"LC_ALL=C",
		"TZ=UTC",
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ssh-keygen %v failed: %v\n%s", args, err, string(out))
	}
	return out
}

func formatAuthorizedKeyLine(alg, b64 string) string {
	return alg + " " + b64
}

func parseOpenSSHPubFileBlob(t *testing.T, path string) (string, []byte) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		t.Fatalf("unexpected .pub format in %s: %q", path, string(raw))
	}
	decoded, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		t.Fatalf("base64 decode %s: %v", path, err)
	}
	return fields[0], decoded
}

func TestSSHSigBidirectionalGitAndSSHKeygenOracle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-sshsig-wire-envelope",
		"REQ-sshsig-preimage",
		"REQ-sshsig-armor",
		"REQ-sshsig-key-algorithms",
		"REQ-sshsig-certificates",
		"REQ-sshsig-certificate-verification",
		"REQ-sshsig-adapters",
	)

	_ = testoracle.RequireGit(t)
	sshKeygenBin := testoracle.RequireTool(t, "ssh-keygen", "/usr/bin/ssh-keygen", "/bin/ssh-keygen")

	ctx := context.Background()
	h := testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
		AuthorName:     "Alice Signer",
		AuthorEmail:    "alice@example.com",
		AuthorDate:     "1700000000 +0000",
		CommitterName:  "Alice Signer",
		CommitterEmail: "alice@example.com",
		CommitterDate:  "1700000000 +0000",
	}))

	tmp := t.TempDir()

	// Part 1: Native ssh-keygen + native git commit -S / tag -s -> verified by sshsig!
	caKeyPath := filepath.Join(tmp, "ca_ed25519")
	runSSHKeygen(t, ctx, sshKeygenBin, h.HomeDir(), nil, "-t", "ed25519", "-N", "", "-f", caKeyPath, "-q")
	_, caWire := parseOpenSSHPubFileBlob(t, caKeyPath+".pub")
	caPub, err := ParsePublicKey(caWire)
	if err != nil {
		t.Fatalf("ParsePublicKey(ca): %v", err)
	}

	keygenSpecs := []struct {
		name string
		args []string
	}{
		{name: "ed25519", args: []string{"-t", "ed25519"}},
		{name: "ecdsa_p256", args: []string{"-t", "ecdsa", "-b", "256"}},
		{name: "ecdsa_p384", args: []string{"-t", "ecdsa", "-b", "384"}},
		{name: "ecdsa_p521", args: []string{"-t", "ecdsa", "-b", "521"}},
		{name: "rsa_2048", args: []string{"-t", "rsa", "-b", "2048"}},
	}

	for _, ks := range keygenSpecs {
		keyPath := filepath.Join(tmp, "native_"+ks.name)
		genArgs := append(append([]string{}, ks.args...), "-N", "", "-f", keyPath, "-q")
		runSSHKeygen(t, ctx, sshKeygenBin, h.HomeDir(), nil, genArgs...)

		_, pubWire := parseOpenSSHPubFileBlob(t, keyPath+".pub")
		parsedPub, err := ParsePublicKey(pubWire)
		if err != nil {
			t.Fatalf("%s ParsePublicKey: %v", ks.name, err)
		}
		if !bytes.Equal(parsedPub.WireBytes(), pubWire) {
			t.Fatalf("%s WireBytes mismatch vs ssh-keygen .pub", ks.name)
		}

		// Verify Fingerprint() matches `ssh-keygen -l -E sha256 -f <key>.pub`.
		fpOut := string(runSSHKeygen(t, ctx, sshKeygenBin, h.HomeDir(), nil, "-l", "-E", "sha256", "-f", keyPath+".pub"))
		fpFields := strings.Fields(fpOut)
		if len(fpFields) < 2 || fpFields[1] != parsedPub.Fingerprint() {
			t.Fatalf("%s fingerprint = %q, ssh-keygen -l = %q", ks.name, parsedPub.Fingerprint(), fpOut)
		}

		// Mint an OpenSSH user certificate with `ssh-keygen -s` and verify lossless round-trip + CA signature.
		runSSHKeygen(t, ctx, sshKeygenBin, h.HomeDir(), nil,
			"-s", caKeyPath,
			"-I", "id-"+ks.name,
			"-n", "alice@example.com,devs",
			"-z", "77",
			"-q", keyPath+".pub",
		)
		certPubPath := keyPath + "-cert.pub"
		_, certWire := parseOpenSSHPubFileBlob(t, certPubPath)
		parsedCert, err := ParseCertificate(certWire)
		if err != nil {
			t.Fatalf("%s ParseCertificate: %v", ks.name, err)
		}
		if err := parsedCert.VerifyCA(); err != nil {
			t.Fatalf("%s VerifyCA: %v", ks.name, err)
		}
		rewired, err := parsedCert.WireBytes()
		if err != nil || !bytes.Equal(rewired, certWire) {
			t.Fatalf("%s Certificate WireBytes mismatch vs ssh-keygen -s output", ks.name)
		}

		// Also verify ssh-keygen -Y sign with -Ohashalg=sha256 and -Ohashalg=sha512.
		for _, hashOpt := range []HashAlgorithm{HashSHA256, HashSHA512} {
			msgFile := filepath.Join(tmp, "msg_"+ks.name+"_"+string(hashOpt))
			msgBytes := []byte("direct sshsig test for " + ks.name + " " + string(hashOpt) + "\n")
			if err := os.WriteFile(msgFile, msgBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			runSSHKeygen(t, ctx, sshKeygenBin, h.HomeDir(), nil,
				"-q", "-Y", "sign", "-f", keyPath, "-n", "git", "-O", "hashalg="+string(hashOpt), msgFile,
			)
			sigBytes, err := os.ReadFile(msgFile + ".sig")
			if err != nil {
				t.Fatal(err)
			}
			cand, err := VerifyArmored(ctx, msgBytes, sigBytes, DefaultVerifyOptions())
			if err != nil {
				t.Fatalf("%s/%s VerifyArmored(ssh-keygen sig): %v", ks.name, hashOpt, err)
			}
			if !cand.PublicKey.Equal(parsedPub) || cand.HashAlgorithm != hashOpt {
				t.Fatalf("%s/%s unexpected candidate: %+v", ks.name, hashOpt, cand)
			}
		}

		// Native `git commit -S` & `git tag -s` in both SHA-1 and SHA-256 repos (raw key & user cert) -> verified by sshsig!
		for _, objFmt := range []object.Format{object.SHA1, object.SHA256} {
			for _, signWithCert := range []bool{false, true} {
				repoDir := filepath.Join(tmp, "native_repo_"+ks.name+"_"+objFmt.String()+"_"+boolLabel(signWithCert))
				h.Run(ctx, tmp, "init", "--object-format="+objFmt.String(), repoDir)
				h.Run(ctx, repoDir, "config", "gpg.format", "ssh")
				h.Run(ctx, repoDir, "config", "gpg.ssh.program", sshKeygenBin)
				if signWithCert {
					h.Run(ctx, repoDir, "config", "user.signingkey", certPubPath)
				} else {
					h.Run(ctx, repoDir, "config", "user.signingkey", keyPath)
				}

				if err := os.WriteFile(filepath.Join(repoDir, "file.txt"), []byte("hello "+ks.name+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				h.Run(ctx, repoDir, "add", "file.txt")
				h.Run(ctx, repoDir, "commit", "-S", "-m", "native signed commit")
				commitHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
				commitRaw := h.Run(ctx, repoDir, "cat-file", "commit", commitHex)

				h.Run(ctx, repoDir, "tag", "-s", "-m", "native signed tag", "v1.0")
				tagHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/tags/v1.0")
				tagRaw := h.Run(ctx, repoDir, "cat-file", "tag", tagHex)

				verifier, err := NewVerifier(TrustEvaluatorFunc(func(_ context.Context, cand TrustCandidate) (TrustVerdict, error) {
					if signWithCert {
						if cand.Certificate == nil || cand.Certificate.SignatureKey != caPub {
							return TrustVerdict{Trusted: false}, nil
						}
						return TrustVerdict{Trusted: true, Principal: "alice@example.com", TrustLevel: "fully"}, nil
					}
					if cand.PublicKey != parsedPub {
						return TrustVerdict{Trusted: false}, nil
					}
					return TrustVerdict{Trusted: true, Principal: "alice@example.com", TrustLevel: "fully"}, nil
				}), DefaultVerifyOptions())
				if err != nil {
					t.Fatalf("NewVerifier: %v", err)
				}

				cSplit, err := signature.SplitBytes(ctx, objFmt, object.KindCommit, commitRaw)
				if err != nil {
					t.Fatalf("%s/%s/cert=%v SplitBytes(commit): %v", ks.name, objFmt, signWithCert, err)
				}
				cVerdict, err := signature.VerifySplit(ctx, cSplit, verifier)
				if err != nil || !cVerdict.Signed || !cVerdict.Valid || cVerdict.Fingerprint != parsedPub.Fingerprint() {
					t.Fatalf("%s/%s/cert=%v VerifySplit(commit) = (%+v, %v)", ks.name, objFmt, signWithCert, cVerdict, err)
				}

				tSplit, err := signature.SplitBytes(ctx, objFmt, object.KindTag, tagRaw)
				if err != nil {
					t.Fatalf("%s/%s/cert=%v SplitBytes(tag): %v", ks.name, objFmt, signWithCert, err)
				}
				tVerdict, err := signature.VerifySplit(ctx, tSplit, verifier)
				if err != nil || !tVerdict.Signed || !tVerdict.Valid || tVerdict.Fingerprint != parsedPub.Fingerprint() {
					t.Fatalf("%s/%s/cert=%v VerifySplit(tag) = (%+v, %v)", ks.name, objFmt, signWithCert, tVerdict, err)
				}
			}
		}
	}

	// Part 2: Go sshsig.NewSigner + BuildUserCertificate -> verified by native oracle `git verify-commit` / `git verify-tag` & `ssh-keygen -L`!
	fx := getKeyFixtures()
	caPubB64 := base64.StdEncoding.EncodeToString(fx.altEdPub.WireBytes())

	for _, objFmt := range []object.Format{object.SHA1, object.SHA256} {
		repoDir := filepath.Join(tmp, "go_to_git_"+objFmt.String())
		h.Run(ctx, tmp, "init", "--object-format="+objFmt.String(), repoDir)
		h.Run(ctx, repoDir, "config", "gpg.format", "ssh")
		h.Run(ctx, repoDir, "config", "gpg.ssh.program", sshKeygenBin)

		// Write base blob & tree in oracle repo so git verify-commit / verify-tag has valid referents!
		uCommit, uTag, err := buildUnsignedTestCommitAndTag(ctx, objFmt)
		if err != nil {
			t.Fatal(err)
		}
		uTree, err := uCommit.Tree(ctx)
		if err != nil {
			t.Fatal(err)
		}
		entries, err := uTree.Entries(ctx)
		if err != nil {
			t.Fatal(err)
		}
		blobObj, _ := entries[0].Object()
		blobBytes, err := object.ReadAll(ctx, blobObj)
		if err != nil {
			t.Fatal(err)
		}
		h.RunStdin(ctx, repoDir, blobBytes, "hash-object", "-t", "blob", "-w", "--stdin")
		treeBytes, err := object.ReadAll(ctx, uTree)
		if err != nil {
			t.Fatal(err)
		}
		h.RunStdin(ctx, repoDir, treeBytes, "hash-object", "-t", "tree", "-w", "--stdin")
		_ = uTag

		for _, nf := range allSignerFixtures() {
			for _, withCert := range []bool{false, true} {
				allowedPath := filepath.Join(tmp, "allowed_"+objFmt.String()+"_"+nf.name+"_"+boolLabel(withCert))
				opts := SignOptions{
					Namespace:             DefaultNamespace,
					HashAlgorithm:         HashSHA512,
					RSASignatureAlgorithm: nf.rsaSigAlg,
				}
				if withCert {
					spec := DefaultUserCertificateSpec(nf.pub, "go-cert-"+nf.name, "alice@example.com")
					spec.Serial = 101
					cert, cErr := BuildUserCertificate(ctx, spec, fx.altEdPriv)
					if cErr != nil {
						t.Fatal(cErr)
					}
					opts.Certificate = cert

					// Verify `ssh-keygen -L` parses our BuildUserCertificate wire encoding cleanly!
					certWire, cErr := cert.WireBytes()
					if cErr != nil {
						t.Fatal(cErr)
					}
					certPubLine := formatAuthorizedKeyLine(cert.Algorithm(), base64.StdEncoding.EncodeToString(certWire)) + "\n"
					certFile := filepath.Join(tmp, "go_built_"+nf.name+"-cert.pub")
					if wErr := os.WriteFile(certFile, []byte(certPubLine), 0o644); wErr != nil {
						t.Fatal(wErr)
					}
					runSSHKeygen(t, ctx, sshKeygenBin, h.HomeDir(), nil, "-L", "-f", certFile)

					allowedLine := "alice@example.com cert-authority " + formatAuthorizedKeyLine(string(fx.altEdPub.Algorithm()), caPubB64) + "\n"
					if wErr := os.WriteFile(allowedPath, []byte(allowedLine), 0o644); wErr != nil {
						t.Fatal(wErr)
					}
				} else {
					pubB64 := base64.StdEncoding.EncodeToString(nf.pub.WireBytes())
					allowedLine := "alice@example.com " + formatAuthorizedKeyLine(string(nf.pub.Algorithm()), pubB64) + "\n"
					if wErr := os.WriteFile(allowedPath, []byte(allowedLine), 0o644); wErr != nil {
						t.Fatal(wErr)
					}
				}
				h.Run(ctx, repoDir, "config", "gpg.ssh.allowedSignersFile", allowedPath)

				signer, err := NewSigner(nf.signer, opts)
				if err != nil {
					t.Fatalf("%s/%s/cert=%v NewSigner: %v", objFmt, nf.name, withCert, err)
				}
				signedCommit, err := signature.SignCommit(ctx, uCommit, signer)
				if err != nil {
					t.Fatalf("%s/%s/cert=%v SignCommit: %v", objFmt, nf.name, withCert, err)
				}
				signedCommitRaw, err := object.ReadAll(ctx, signedCommit)
				if err != nil {
					t.Fatal(err)
				}
				writtenCommitHex := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, signedCommitRaw, "hash-object", "-t", "commit", "-w", "--stdin")))
				if writtenCommitHex != signedCommit.ID().String() {
					t.Fatalf("commit OID mismatch: git=%s go=%s", writtenCommitHex, signedCommit.ID())
				}

				_, vcStderr, vcErr := h.Execute(ctx, testoracle.RunRequest{
					Dir:  repoDir,
					Args: []string{"verify-commit", "--raw", writtenCommitHex},
				})
				if vcErr != nil {
					t.Fatalf("%s/%s/cert=%v git verify-commit failed: %v\n%s", objFmt, nf.name, withCert, vcErr, string(vcStderr))
				}
				vcOut := string(vcStderr)
				if !strings.Contains(vcOut, `Good "git" signature for alice@example.com`) || !strings.Contains(vcOut, nf.pub.Fingerprint()) {
					t.Fatalf("%s/%s/cert=%v git verify-commit stderr missing Good signature/%s:\n%s",
						objFmt, nf.name, withCert, nf.pub.Fingerprint(), vcOut)
				}
				fmtCheck := h.RunTrimmed(ctx, repoDir, "log", "-1", "--format=%G?|%GS|%GF", writtenCommitHex)
				wantFmt := "G|alice@example.com|" + nf.pub.Fingerprint()
				if fmtCheck != wantFmt {
					t.Fatalf("%s/%s/cert=%v git log %%G?|%%GS|%%GF = %q, want %q", objFmt, nf.name, withCert, fmtCheck, wantFmt)
				}

				// Sign a tag pointing to signedCommit and verify via `git verify-tag --raw`.
				ident := object.Identity{
					Name:  "Alice Signer",
					Email: "alice@example.com",
					When:  object.RecordedTime{Seconds: 1700000000},
				}
				unsignedTagForCommit, err := object.NewTag(ctx, objFmt, object.TagSpec{
					Target:  signedCommit,
					Name:    "v-" + nf.name + "-" + boolLabel(withCert),
					Tagger:  opt.Of(ident),
					Message: object.NewStringContent("Go-signed tag\n"),
				})
				if err != nil {
					t.Fatal(err)
				}
				signedTag, err := signature.SignTag(ctx, unsignedTagForCommit, signer)
				if err != nil {
					t.Fatalf("%s/%s/cert=%v SignTag: %v", objFmt, nf.name, withCert, err)
				}
				signedTagRaw, err := object.ReadAll(ctx, signedTag)
				if err != nil {
					t.Fatal(err)
				}
				writtenTagHex := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, signedTagRaw, "hash-object", "-t", "tag", "-w", "--stdin")))
				if writtenTagHex != signedTag.ID().String() {
					t.Fatalf("tag OID mismatch: git=%s go=%s", writtenTagHex, signedTag.ID())
				}

				_, vtStderr, vtErr := h.Execute(ctx, testoracle.RunRequest{
					Dir:  repoDir,
					Args: []string{"verify-tag", "--raw", writtenTagHex},
				})
				if vtErr != nil {
					t.Fatalf("%s/%s/cert=%v git verify-tag failed: %v\n%s", objFmt, nf.name, withCert, vtErr, string(vtStderr))
				}
				vtOut := string(vtStderr)
				if !strings.Contains(vtOut, `Good "git" signature for alice@example.com`) || !strings.Contains(vtOut, nf.pub.Fingerprint()) {
					t.Fatalf("%s/%s/cert=%v git verify-tag stderr missing Good signature/%s:\n%s",
						objFmt, nf.name, withCert, nf.pub.Fingerprint(), vtOut)
				}
			}
		}
	}
}

func boolLabel(b bool) string {
	if b {
		return "cert"
	}
	return "raw"
}
