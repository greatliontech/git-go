package credential_test

import (
	"crypto"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/stipulator/stipulate"
)

type stubCryptoSigner struct {
	secret string
}

func (stubCryptoSigner) Public() crypto.PublicKey { return []byte("pub") }
func (stubCryptoSigner) Sign(_ io.Reader, digest []byte, _ crypto.SignerOpts) ([]byte, error) {
	return append([]byte("sig:"), digest...), nil
}

type stubSSHSigner struct {
	alg string
	pub []byte
}

func (s stubSSHSigner) PublicKeyAlgorithm() string { return s.alg }
func (s stubSSHSigner) PublicKeyBytes() []byte     { return s.pub }
func (s stubSSHSigner) Sign(_ io.Reader, data []byte) ([]byte, error) {
	return append([]byte("sig:"), data...), nil
}

func TestCredentialTypesScopeCleartextAndRedaction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-send-scope",
		"REQ-credential-cleartext",
		"REQ-credential-expiry",
		"REQ-credential-helper-authorization",
		"REQ-credential-helper-capabilities",
		"REQ-credential-ssh-sources",
		"REQ-credential-tls-client",
		"REQ-credential-tls-client-types",
		"REQ-credential-redact",
	)

	httpsDest, _ := credential.NewDestination("https", "git.example.com", "team/repo.git")
	otherDest, _ := credential.NewDestination("https", "evil.example.com", "team/repo.git")
	httpDest, _ := credential.NewDestination("http", "git.example.com", "team/repo.git")

	exp := time.Unix(1_800_000_000, 0).UTC()
	bOpts := credential.BasicOptions{
		OAuthRefreshToken: "refresh-xyz",
		ExpiryUTC:         exp,
		State:             []string{"opaque-state-token"},
	}
	basic, err := credential.NewBasic(httpsDest, "alice", "ultra-secret-pass", bOpts)
	if err != nil {
		t.Fatal(err)
	}

	// Formatting with %s, %v, %+v, %#v on Credential and BasicOptions must NEVER leak secrets!
	formatted := fmt.Sprintf("%s | %v | %+v | %#v | %+v | %#v", basic, basic, basic, basic, bOpts, bOpts)
	for _, secret := range []string{"ultra-secret-pass", "refresh-xyz", "opaque-state-token"} {
		if strings.Contains(formatted, secret) {
			t.Fatalf("Credential/BasicOptions formatting leaked %q in %q", secret, formatted)
		}
	}

	// Expiry comparison matches Git (`expiry < now` is expired; `expiry == now` is still valid).
	if basic.ExpiredAt(exp) {
		t.Fatalf("credential at exact expiry second must not be considered expired yet")
	}
	if !basic.ExpiredAt(exp.Add(time.Second)) {
		t.Fatalf("credential after expiry second must be expired")
	}

	// Authorization header generation enforces exact origin and cleartext rules!
	hdr, err := basic.AuthorizationHeader(httpsDest, false)
	if err != nil || !strings.HasPrefix(hdr, "Basic ") {
		t.Fatalf("Basic AuthorizationHeader = (%q, %v)", hdr, err)
	}
	if _, err := basic.AuthorizationHeader(otherDest, true); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("sending credential to cross-origin host must fail with ErrInvalidCredential, got %v", err)
	}

	httpBasic, err := credential.NewBasic(httpDest, "alice", "pw", credential.BasicOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := httpBasic.AuthorizationHeader(httpDest, false); !errors.Is(err, credential.ErrCleartextRefused) {
		t.Fatalf("expected ErrCleartextRefused on HTTP without consent, got %v", err)
	}
	if _, err := httpBasic.AuthorizationHeader(httpDest, true); err != nil {
		t.Fatalf("expected HTTP with explicit consent to succeed, got %v", err)
	}

	// Explicit authtype + credential (`Bearer <tok>`) preserves NegotiatedAuthCap accurately!
	aOpts := credential.AuthOptions{
		OAuthRefreshToken: "auth-refresh-sec",
		State:             []string{"auth-state-sec"},
		Ephemeral:         true,
		NegotiatedAuthCap: false,
	}
	bearer, err := credential.NewAuthorization(httpsDest, "Bearer", "tok_live_12345", aOpts)
	if err != nil {
		t.Fatal(err)
	}
	if negAuth, _ := bearer.NegotiatedCapabilities(); negAuth {
		t.Fatalf("expected NegotiatedAuthCap=false on NewAuthorization when unset")
	}
	bHdr, err := bearer.AuthorizationHeader(httpsDest, false)
	if err != nil || bHdr != "Bearer tok_live_12345" {
		t.Fatalf("Bearer header = (%q, %v)", bHdr, err)
	}
	authFmt := fmt.Sprintf("%+v | %#v | %+v | %#v", bearer, bearer, aOpts, aOpts)
	for _, secret := range []string{"tok_live_12345", "auth-refresh-sec", "auth-state-sec"} {
		if strings.Contains(authFmt, secret) {
			t.Fatalf("Auth formatting leaked %q in %q", secret, authFmt)
		}
	}

	// Client certificate destination binding, cleartext refusal, & encoding validation!
	badCert := credential.ClientCertificate{
		CertificateChain: [][]byte{[]byte("der-cert")},
		PrivateKey:       stubCryptoSigner{secret: "priv-key-secret"},
		CertEncoding:     credential.CertEncoding("JKS"),
		KeyEncoding:      credential.KeyPEM,
	}
	if _, err := credential.NewClientCertificate(httpsDest, badCert); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("expected unsupported cert encoding to fail with ErrInvalidCredential, got %v", err)
	}
	goodCert := credential.ClientCertificate{
		CertificateChain: [][]byte{[]byte("der-cert")},
		PrivateKey:       stubCryptoSigner{secret: "priv-key-secret"},
		CertEncoding:     credential.CertPEM,
		KeyEncoding:      credential.KeyPEM,
	}
	if strings.Contains(fmt.Sprintf("%+v | %#v", goodCert, goodCert), "priv-key-secret") {
		t.Fatalf("ClientCertificate leaked PrivateKey internals")
	}
	certCred, err := credential.NewClientCertificate(httpsDest, goodCert)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := certCred.ClientCertificateFor(httpsDest); err != nil {
		t.Fatalf("ClientCertificateFor on matching origin failed: %v", err)
	}
	if _, err := certCred.ClientCertificateFor(otherDest); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("ClientCertificateFor on mismatched origin must fail, got %v", err)
	}
	httpCertCred, _ := credential.NewClientCertificate(httpDest, goodCert)
	if _, err := httpCertCred.ClientCertificateFor(httpDest); !errors.Is(err, credential.ErrCleartextRefused) {
		t.Fatalf("ClientCertificateFor on unencrypted HTTP must fail with ErrCleartextRefused, got %v", err)
	}

	// SSH signers destination binding & unencrypted refusal (`REQ-credential-ssh-sources`).
	sshDest, _ := credential.NewDestination("ssh", "git.example.com", "team/repo.git")
	sshOther, _ := credential.NewDestination("ssh", "git.example.com:2222", "team/repo.git")
	sshCred, err := credential.NewSSHSigners(sshDest, "git", stubSSHSigner{alg: "ssh-ed25519", pub: []byte("pub")})
	if err != nil {
		t.Fatal(err)
	}
	if signers, err := sshCred.SSHSignersFor(sshDest); err != nil || len(signers) != 1 {
		t.Fatalf("SSHSignersFor matching dest = (%v, %v)", signers, err)
	}
	if _, err := sshCred.SSHSignersFor(sshOther); !errors.Is(err, credential.ErrInvalidCredential) {
		t.Fatalf("SSHSignersFor different port must fail, got %v", err)
	}
	httpSSHCred, _ := credential.NewSSHSigners(httpDest, "git", stubSSHSigner{alg: "ssh-ed25519", pub: []byte("pub")})
	if _, err := httpSSHCred.SSHSignersFor(httpDest); !errors.Is(err, credential.ErrCleartextRefused) {
		t.Fatalf("SSHSignersFor unencrypted HTTP must fail with ErrCleartextRefused, got %v", err)
	}
}
