package credential

import (
	"crypto"
	"encoding/base64"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// Kind identifies the authentication mechanism carried by a [Credential].
type Kind uint8

const (
	// KindBasic represents a username + password/token pair (HTTP `Basic` or
	// SSH password/username authentication).
	KindBasic Kind = 1
	// KindAuthorization represents an explicit HTTP authorization `AuthType` +
	// `Credential` value (`<authtype> <credential>`).
	KindAuthorization Kind = 2
	// KindClientCertificate represents a destination-bound TLS client certificate +
	// private signer.
	KindClientCertificate Kind = 3
	// KindSSHSigners represents destination-bound SSH public-key signers.
	KindSSHSigners Kind = 4
)

// Valid reports whether k is a defined [Kind].
func (k Kind) Valid() bool {
	return k >= KindBasic && k <= KindSSHSigners
}

// String returns the human-readable name of k.
func (k Kind) String() string {
	switch k {
	case KindBasic:
		return "basic"
	case KindAuthorization:
		return "authorization"
	case KindClientCertificate:
		return "client-certificate"
	case KindSSHSigners:
		return "ssh-signers"
	default:
		return fmt.Sprintf("Kind(%d)", k)
	}
}

// CertEncoding classifies TLS client certificate encodings.
type CertEncoding string

const (
	// CertPEM denotes PEM-encoded client certificate material.
	CertPEM CertEncoding = "PEM"
	// CertDER denotes DER-encoded client certificate material.
	CertDER CertEncoding = "DER"
	// CertP12 denotes PKCS#12-encoded client certificate material.
	CertP12 CertEncoding = "P12"
)

// Valid reports whether e is an admitted [CertEncoding] (or empty unset).
func (e CertEncoding) Valid() bool {
	switch e {
	case "", CertPEM, CertDER, CertP12:
		return true
	default:
		return false
	}
}

// KeyEncoding classifies TLS client private-key encodings.
type KeyEncoding string

const (
	// KeyPEM denotes PEM-encoded private key material.
	KeyPEM KeyEncoding = "PEM"
	// KeyDER denotes DER-encoded private key material.
	KeyDER KeyEncoding = "DER"
	// KeyENG denotes engine-resident private key material.
	KeyENG KeyEncoding = "ENG"
)

// Valid reports whether e is an admitted [KeyEncoding] (or empty unset).
func (e KeyEncoding) Valid() bool {
	switch e {
	case "", KeyPEM, KeyDER, KeyENG:
		return true
	default:
		return false
	}
}

// SSHSigner represents an opaque SSH public-key signing capability without
// exposing raw private-key bytes.
type SSHSigner interface {
	PublicKeyAlgorithm() string
	PublicKeyBytes() []byte
	Sign(rand io.Reader, data []byte) ([]byte, error)
}

// SSHAlgorithmSigner is an optional capability implemented by [SSHSigner]
// values that support signing with an explicit SSH signature algorithm (such as
// `"rsa-sha2-512"` or `"rsa-sha2-256"` over an `"ssh-rsa"` public key).
type SSHAlgorithmSigner interface {
	SignWithAlgorithm(rand io.Reader, data []byte, algorithm string) ([]byte, error)
}

// ClientCertificate holds a DER-encoded X.509 certificate chain and opaque
// private [crypto.Signer] without exposing raw private-key bytes.
type ClientCertificate struct {
	CertificateChain [][]byte
	PrivateKey       crypto.Signer
	CertEncoding     CertEncoding
	KeyEncoding      KeyEncoding
}

// String returns a diagnostic summary of c without private key material.
func (c ClientCertificate) String() string {
	return fmt.Sprintf("ClientCertificate{certs=%d, certEncoding=%q, keyEncoding=%q}", len(c.CertificateChain), c.CertEncoding, c.KeyEncoding)
}

// GoString returns [ClientCertificate.String].
func (c ClientCertificate) GoString() string { return c.String() }

// Format implements [fmt.Formatter] without printing private key internals.
func (c ClientCertificate) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, c.String())
}

// Credential holds secret-bearing authentication material bound to an exact
// [Destination].
//
// Secret fields are unexported and accessed via explicit methods (`Password`,
// `SecretValue`, `OAuthRefreshToken`, `StateHeaders`) while
// [Credential.String], [Credential.GoString], and [Credential.Format]
// unconditionally redact all secrets across `%s`, `%v`, `%+v`, and `%#v`.
type Credential struct {
	kind              Kind
	destination       Destination
	username          string
	password          string
	authType          string
	secretValue       string
	oauthRefreshToken string
	expiryUTC         time.Time
	ephemeral         bool
	continueAuth      bool
	stateHeaders      []string
	capAuthType       bool
	capState          bool
	clientCert        *ClientCertificate
	sshSigners        []SSHSigner
}

// BasicOptions configures optional metadata on [NewBasic].
// A non-zero `ExpiryUTC` sets the credential expiration timestamp.
type BasicOptions struct {
	OAuthRefreshToken string
	ExpiryUTC         time.Time
	Ephemeral         bool
	Continue          bool
	State             []string
	NegotiatedAuthCap bool
	NegotiatedState   bool
}

// DefaultBasicOptions returns standard [BasicOptions].
func DefaultBasicOptions() BasicOptions {
	return BasicOptions{}
}

// String redacts secret fields (`OAuthRefreshToken` and `State`).
func (o BasicOptions) String() string {
	return fmt.Sprintf("BasicOptions{ephemeral=%v, continue=%v, hasExpiry=%v}", o.Ephemeral, o.Continue, !o.ExpiryUTC.IsZero())
}

// GoString redacts secret fields in `%#v` output.
func (o BasicOptions) GoString() string { return o.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` redact secrets.
func (o BasicOptions) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, o.String()) }

// AuthOptions configures optional metadata on [NewAuthorization].
// A non-zero `ExpiryUTC` sets the credential expiration timestamp.
type AuthOptions struct {
	Username          string
	OAuthRefreshToken string
	ExpiryUTC         time.Time
	Ephemeral         bool
	Continue          bool
	State             []string
	NegotiatedAuthCap bool
	NegotiatedState   bool
}

// String redacts secret fields (`OAuthRefreshToken` and `State`).
func (o AuthOptions) String() string {
	return fmt.Sprintf("AuthOptions{username=%q, ephemeral=%v, continue=%v, hasExpiry=%v}", o.Username, o.Ephemeral, o.Continue, !o.ExpiryUTC.IsZero())
}

// GoString redacts secret fields in `%#v` output.
func (o AuthOptions) GoString() string { return o.String() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, and `%#v` redact secrets.
func (o AuthOptions) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, o.String()) }

// DefaultAuthOptions returns standard [AuthOptions].
func DefaultAuthOptions() AuthOptions {
	return AuthOptions{}
}

// NewBasic constructs a destination-bound username/password [Credential].
func NewBasic(dest Destination, username, password string, opts BasicOptions) (Credential, error) {
	if dest.IsZero() {
		return Credential{}, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "destination",
			Reason: "credential destination is required",
		}
	}
	if hasForbiddenControl(username) || hasForbiddenControl(password) || hasForbiddenControl(opts.OAuthRefreshToken) {
		return Credential{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "basic",
			Reason:      "username, password, or refresh token contains NUL, CR, or LF",
		}
	}
	for _, st := range opts.State {
		if hasForbiddenControl(st) {
			return Credential{}, &InvalidCredentialError{
				Destination: dest,
				Phase:       PhaseValidate,
				Field:       "state[]",
				Reason:      "state[] value contains NUL, CR, or LF",
			}
		}
	}
	var exp time.Time
	if !opts.ExpiryUTC.IsZero() {
		exp = opts.ExpiryUTC.UTC()
	}
	return Credential{
		kind:              KindBasic,
		destination:       dest,
		username:          username,
		password:          password,
		oauthRefreshToken: opts.OAuthRefreshToken,
		expiryUTC:         exp,
		ephemeral:         opts.Ephemeral,
		continueAuth:      opts.Continue,
		stateHeaders:      slices.Clone(opts.State),
		capAuthType:       opts.NegotiatedAuthCap,
		capState:          opts.NegotiatedState,
	}, nil
}

// NewAuthorization constructs a destination-bound `<authtype> <credential>`
// [Credential].
func NewAuthorization(dest Destination, authType, value string, opts AuthOptions) (Credential, error) {
	if dest.IsZero() {
		return Credential{}, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "destination",
			Reason: "credential destination is required",
		}
	}
	authType = strings.TrimSpace(authType)
	if authType == "" || strings.ContainsAny(authType, " \t\r\n\x00") || !isHTTPHeaderToken(authType) {
		return Credential{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "authtype",
			Reason:      "authtype must be a non-empty HTTP token",
		}
	}
	if value == "" || hasForbiddenControl(value) || !isValidHTTPHeaderValue(value) {
		return Credential{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "credential",
			Reason:      "authorization value must be non-empty and free of control characters",
		}
	}
	if hasForbiddenControl(opts.Username) || hasForbiddenControl(opts.OAuthRefreshToken) {
		return Credential{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "username",
			Reason:      "username or refresh token contains NUL, CR, or LF",
		}
	}
	for _, st := range opts.State {
		if hasForbiddenControl(st) {
			return Credential{}, &InvalidCredentialError{
				Destination: dest,
				Phase:       PhaseValidate,
				Field:       "state[]",
				Reason:      "state[] value contains NUL, CR, or LF",
			}
		}
	}
	var exp time.Time
	if !opts.ExpiryUTC.IsZero() {
		exp = opts.ExpiryUTC.UTC()
	}
	return Credential{
		kind:              KindAuthorization,
		destination:       dest,
		username:          opts.Username,
		authType:          authType,
		secretValue:       value,
		oauthRefreshToken: opts.OAuthRefreshToken,
		expiryUTC:         exp,
		ephemeral:         opts.Ephemeral,
		continueAuth:      opts.Continue,
		stateHeaders:      slices.Clone(opts.State),
		capAuthType:       opts.NegotiatedAuthCap,
		capState:          opts.NegotiatedState,
	}, nil
}

// NewClientCertificate constructs a destination-bound TLS client-certificate
// [Credential].
func NewClientCertificate(dest Destination, cert ClientCertificate) (Credential, error) {
	if dest.IsZero() {
		return Credential{}, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "destination",
			Reason: "credential destination is required",
		}
	}
	if !cert.CertEncoding.Valid() {
		return Credential{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "certEncoding",
			Reason:      "unsupported certificate encoding",
		}
	}
	if !cert.KeyEncoding.Valid() {
		return Credential{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "keyEncoding",
			Reason:      "unsupported key encoding",
		}
	}
	if len(cert.CertificateChain) == 0 {
		return Credential{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "certificate",
			Reason:      "TLS client certificate chain is empty",
		}
	}
	if cert.PrivateKey == nil {
		return Credential{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "privateKey",
			Reason:      "TLS client certificate lacks private key",
		}
	}
	chainCopy := make([][]byte, len(cert.CertificateChain))
	for i, der := range cert.CertificateChain {
		chainCopy[i] = slices.Clone(der)
	}
	return Credential{
		kind:        KindClientCertificate,
		destination: dest,
		clientCert: &ClientCertificate{
			CertificateChain: chainCopy,
			PrivateKey:       cert.PrivateKey,
			CertEncoding:     cert.CertEncoding,
			KeyEncoding:      cert.KeyEncoding,
		},
	}, nil
}

// NewSSHSigners constructs a destination-bound SSH public-key [Credential].
func NewSSHSigners(dest Destination, username string, signers ...SSHSigner) (Credential, error) {
	if dest.IsZero() {
		return Credential{}, &InvalidCredentialError{
			Phase:  PhaseValidate,
			Field:  "destination",
			Reason: "credential destination is required",
		}
	}
	if hasForbiddenControl(username) {
		return Credential{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "username",
			Reason:      "SSH username contains NUL, CR, or LF",
		}
	}
	var nonNil []SSHSigner
	for _, s := range signers {
		if s != nil {
			nonNil = append(nonNil, s)
		}
	}
	if len(nonNil) == 0 {
		return Credential{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseValidate,
			Field:       "signers",
			Reason:      "at least one SSHSigner is required",
		}
	}
	return Credential{
		kind:        KindSSHSigners,
		destination: dest,
		username:    username,
		sshSigners:  nonNil,
	}, nil
}

// IsZero reports whether c is the zero [Credential].
func (c Credential) IsZero() bool { return c.kind == 0 }

// Kind returns c's [Kind].
func (c Credential) Kind() Kind { return c.kind }

// Destination returns c's bound [Destination].
func (c Credential) Destination() Destination { return c.destination }

// Username returns c's username (if any).
func (c Credential) Username() string { return c.username }

// Password returns c's secret password (for [KindBasic]).
func (c Credential) Password() string { return c.password }

// AuthType returns c's explicit authorization scheme (for [KindAuthorization]).
func (c Credential) AuthType() string { return c.authType }

// SecretValue returns c's explicit authorization credential value (for [KindAuthorization]).
func (c Credential) SecretValue() string { return c.secretValue }

// OAuthRefreshToken returns c's opaque OAuth refresh token (if any).
func (c Credential) OAuthRefreshToken() string { return c.oauthRefreshToken }

// Expiry returns `(expiryUTC, true)` when c has a finite expiration timestamp,
// or `(time.Time{}, false)` otherwise.
func (c Credential) Expiry() (time.Time, bool) {
	if c.expiryUTC.IsZero() {
		return time.Time{}, false
	}
	return c.expiryUTC, true
}

// ExpiredAt reports whether c is expired at now (expiryUTC.Unix() < now.Unix()).
func (c Credential) ExpiredAt(now time.Time) bool {
	if c.expiryUTC.IsZero() || now.IsZero() {
		return false
	}
	return c.expiryUTC.Unix() < now.Unix()
}

// Ephemeral reports whether c carries the `ephemeral` flag instructing caches
// and persistent stores not to retain the secret.
func (c Credential) Ephemeral() bool { return c.ephemeral }

// Continue reports whether c represents an intermediate multistage challenge
// round (`continue=1`).
func (c Credential) Continue() bool { return c.continueAuth }

// StateHeaders returns a defensive copy of c's multistage helper `state[]` values.
func (c Credential) StateHeaders() []string { return slices.Clone(c.stateHeaders) }

// NegotiatedCapabilities returns whether `authtype` and `state` helper
// capabilities were negotiated on c.
func (c Credential) NegotiatedCapabilities() (authType bool, state bool) {
	return c.capAuthType, c.capState
}

// ClientCertificateFor returns a defensive copy of c's TLS [ClientCertificate]
// for `dest` only when `dest` is encrypted and matches c's bound `(scheme,
// host, effectivePort)`.
func (c Credential) ClientCertificateFor(dest Destination) (ClientCertificate, error) {
	if err := c.CheckSendScope(dest, false); err != nil {
		return ClientCertificate{}, err
	}
	if c.kind != KindClientCertificate || c.clientCert == nil {
		return ClientCertificate{}, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseSend,
			Field:       "certificate",
			Reason:      "credential does not hold a TLS client certificate",
		}
	}
	chain := make([][]byte, len(c.clientCert.CertificateChain))
	for i, der := range c.clientCert.CertificateChain {
		chain[i] = slices.Clone(der)
	}
	return ClientCertificate{
		CertificateChain: chain,
		PrivateKey:       c.clientCert.PrivateKey,
		CertEncoding:     c.clientCert.CertEncoding,
		KeyEncoding:      c.clientCert.KeyEncoding,
	}, nil
}

// SSHSignersFor returns c's SSH signers for `dest` only when `dest` is
// encrypted and matches c's bound `(scheme, host, effectivePort)`.
func (c Credential) SSHSignersFor(dest Destination) ([]SSHSigner, error) {
	if err := c.CheckSendScope(dest, false); err != nil {
		return nil, err
	}
	if c.kind != KindSSHSigners {
		return nil, &InvalidCredentialError{
			Destination: dest,
			Phase:       PhaseSend,
			Field:       "signers",
			Reason:      "credential does not hold SSH signers",
		}
	}
	return slices.Clone(c.sshSigners), nil
}

// CheckSendScope verifies that c is non-zero, matches target's normalized
// origin, covers target's path, and satisfies cleartext transmission rules
// before any secret-bearing header, certificate, or signer is used on target.
func (c Credential) CheckSendScope(target Destination, allowCleartext bool) error {
	if c.IsZero() {
		return &InvalidCredentialError{
			Destination: target,
			Phase:       PhaseSend,
			Field:       "credential",
			Reason:      "credential is empty",
		}
	}
	if !c.destination.SameOrigin(target) {
		return &InvalidCredentialError{
			Destination: target,
			Phase:       PhaseSend,
			Field:       "destination",
			Reason:      fmt.Sprintf("credential bound to %s cannot be sent to %s", c.destination.DisplayString(), target.DisplayString()),
		}
	}
	if !PathCovers(c.destination.Path(), target.Path()) {
		return &InvalidCredentialError{
			Destination: target,
			Phase:       PhaseSend,
			Field:       "path",
			Reason:      fmt.Sprintf("credential path %q does not cover target path %q", c.destination.Path(), target.Path()),
		}
	}
	return target.CheckCleartext(allowCleartext)
}

// AuthorizationHeader formats the HTTP `Authorization` header value for
// `target` after verifying exact origin/path scope and cleartext consent.
func (c Credential) AuthorizationHeader(target Destination, allowCleartext bool) (string, error) {
	if err := c.CheckSendScope(target, allowCleartext); err != nil {
		return "", err
	}
	switch c.kind {
	case KindAuthorization:
		hdr := c.authType + " " + c.secretValue
		if !isValidHTTPHeaderValue(hdr) {
			return "", &InvalidCredentialError{
				Destination: target,
				Phase:       PhaseSend,
				Field:       "Authorization",
				Reason:      "authorization header contains invalid bytes",
			}
		}
		return hdr, nil
	case KindBasic:
		raw := c.username + ":" + c.password
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(raw)), nil
	default:
		return "", &InvalidCredentialError{
			Destination: target,
			Phase:       PhaseSend,
			Field:       "kind",
			Reason:      fmt.Sprintf("credential kind %s cannot form an HTTP Authorization header", c.kind),
		}
	}
}

// Secrets returns all non-empty secret strings held by c for diagnostic
// scrubbing via [RedactText] / [RedactError].
func (c Credential) Secrets() []string {
	var out []string
	for _, s := range []string{c.password, c.secretValue, c.oauthRefreshToken} {
		if s != "" {
			out = append(out, s)
		}
	}
	for _, st := range c.stateHeaders {
		if st != "" {
			out = append(out, st)
		}
	}
	return out
}

// RedactedSummary returns a safe diagnostic string describing c without
// exposing any secret material.
func (c Credential) RedactedSummary() string {
	if c.IsZero() {
		return "Credential{<empty>}"
	}
	var parts []string
	parts = append(parts, "kind="+c.kind.String())
	parts = append(parts, "dest="+c.destination.DisplayString())
	if c.username != "" {
		parts = append(parts, fmt.Sprintf("user=%q", c.username))
	}
	if c.authType != "" {
		parts = append(parts, "authtype="+c.authType)
	}
	if c.password != "" || c.secretValue != "" {
		parts = append(parts, "secret="+redactedPlaceholder)
	}
	if c.oauthRefreshToken != "" {
		parts = append(parts, "refresh="+redactedPlaceholder)
	}
	if len(c.stateHeaders) > 0 {
		parts = append(parts, "state="+redactedPlaceholder)
	}
	if c.ephemeral {
		parts = append(parts, "ephemeral=true")
	}
	return "Credential{" + strings.Join(parts, ", ") + "}"
}

// String returns [Credential.RedactedSummary].
func (c Credential) String() string { return c.RedactedSummary() }

// GoString returns [Credential.RedactedSummary] so `%#v` never prints secrets.
func (c Credential) GoString() string { return c.RedactedSummary() }

// Format implements [fmt.Formatter] so `%v`, `%+v`, `%#v`, and `%s` all emit
// only [Credential.RedactedSummary].
func (c Credential) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, c.RedactedSummary())
}

func isHTTPHeaderToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func isValidHTTPHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == 0 || c == '\r' || c == '\n' || (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}
