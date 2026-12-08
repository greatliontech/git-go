package sshsig

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
)

const (
	// CertTypeUser is OpenSSH SSH2_CERT_TYPE_USER (1).
	CertTypeUser uint32 = 1
	// CertTypeHost is OpenSSH SSH2_CERT_TYPE_HOST (2), which is disallowed for
	// SSHSIG user signatures.
	CertTypeHost uint32 = 2
	// ValidBeforeForever is OpenSSH's unbounded valid_before sentinel
	// (0xffffffffffffffff).
	ValidBeforeForever uint64 = ^uint64(0)

	// CertEd25519 is the OpenSSH v01 Ed25519 certificate algorithm identifier.
	CertEd25519 = "ssh-ed25519-cert-v01@openssh.com"
	// CertECDSAP256 is the OpenSSH v01 NIST P-256 ECDSA certificate algorithm identifier.
	CertECDSAP256 = "ecdsa-sha2-nistp256-cert-v01@openssh.com"
	// CertECDSAP384 is the OpenSSH v01 NIST P-384 ECDSA certificate algorithm identifier.
	CertECDSAP384 = "ecdsa-sha2-nistp384-cert-v01@openssh.com"
	// CertECDSAP521 is the OpenSSH v01 NIST P-521 ECDSA certificate algorithm identifier.
	CertECDSAP521 = "ecdsa-sha2-nistp521-cert-v01@openssh.com"
	// CertRSA is the OpenSSH v01 RSA certificate algorithm identifier.
	CertRSA = "ssh-rsa-cert-v01@openssh.com"
)

func subjectAlgForCertAlg(certAlg string) (KeyAlgorithm, bool) {
	switch certAlg {
	case CertEd25519:
		return KeyEd25519, true
	case CertECDSAP256:
		return KeyECDSAP256, true
	case CertECDSAP384:
		return KeyECDSAP384, true
	case CertECDSAP521:
		return KeyECDSAP521, true
	case CertRSA:
		return KeyRSA, true
	default:
		return "", false
	}
}

func certAlgForSubjectAlg(alg KeyAlgorithm) (string, bool) {
	switch alg {
	case KeyEd25519:
		return CertEd25519, true
	case KeyECDSAP256:
		return CertECDSAP256, true
	case KeyECDSAP384:
		return CertECDSAP384, true
	case KeyECDSAP521:
		return CertECDSAP521, true
	case KeyRSA:
		return CertRSA, true
	default:
		return "", false
	}
}

func isCertAlgorithmName(alg string) bool {
	return strings.HasSuffix(alg, "-cert-v01@openssh.com") || strings.Contains(alg, "-cert-")
}

// CertificateOption represents a single critical option or extension tuple
// (Name, Data) in an OpenSSH v01 certificate.
type CertificateOption struct {
	Name string
	Data []byte
}

// Certificate represents a parsed or constructed OpenSSH v01 user certificate.
type Certificate struct {
	Nonce           []byte
	SubjectKey      PublicKey
	Serial          uint64
	Type            uint32
	KeyID           string
	Principals      []string
	ValidAfter      uint64
	ValidBefore     uint64
	CriticalOptions []CertificateOption
	Extensions      []CertificateOption
	Reserved        []byte
	SignatureKey    PublicKey
	SignatureBlob   []byte
}

// Algorithm returns the OpenSSH v01 certificate algorithm string for
// c.SubjectKey, or "" when c is nil or c.SubjectKey is zero.
func (c *Certificate) Algorithm() string {
	if c == nil {
		return ""
	}
	alg, _ := certAlgForSubjectAlg(c.SubjectKey.alg)
	return alg
}

func cloneCertificate(c *Certificate) *Certificate {
	if c == nil {
		return nil
	}
	crit := make([]CertificateOption, len(c.CriticalOptions))
	for i, opt := range c.CriticalOptions {
		crit[i] = CertificateOption{Name: opt.Name, Data: bytes.Clone(opt.Data)}
	}
	exts := make([]CertificateOption, len(c.Extensions))
	for i, opt := range c.Extensions {
		exts[i] = CertificateOption{Name: opt.Name, Data: bytes.Clone(opt.Data)}
	}
	var reserved []byte
	if len(c.Reserved) > 0 {
		reserved = bytes.Clone(c.Reserved)
	}
	return &Certificate{
		Nonce:           bytes.Clone(c.Nonce),
		SubjectKey:      c.SubjectKey,
		Serial:          c.Serial,
		Type:            c.Type,
		KeyID:           c.KeyID,
		Principals:      slices.Clone(c.Principals),
		ValidAfter:      c.ValidAfter,
		ValidBefore:     c.ValidBefore,
		CriticalOptions: crit,
		Extensions:      exts,
		Reserved:        reserved,
		SignatureKey:    c.SignatureKey,
		SignatureBlob:   bytes.Clone(c.SignatureBlob),
	}
}

func encodeCertOptions(opts []CertificateOption, field string) ([]byte, error) {
	var buf []byte
	for i, opt := range opts {
		if opt.Name == "" {
			return nil, &InvalidCertificateError{
				Field:  field,
				Reason: "certificate option name must not be empty",
			}
		}
		if i > 0 && opts[i-1].Name >= opt.Name {
			return nil, &InvalidCertificateError{
				Field:  field,
				Reason: "certificate options must have unique names in strictly ascending lexical order",
			}
		}
		var err error
		if buf, err = appendSSHString(buf, opt.Name, field+".name"); err != nil {
			return nil, &InvalidCertificateError{Field: field, Reason: err.Error()}
		}
		if buf, err = appendSSHBytes(buf, opt.Data, field+".data"); err != nil {
			return nil, &InvalidCertificateError{Field: field, Reason: err.Error()}
		}
	}
	return buf, nil
}

func decodeCertOptions(raw []byte, field string) ([]CertificateOption, error) {
	r := sshReader{rem: raw}
	var opts []CertificateOption
	for !r.empty() {
		name, err := r.readString(field + ".name")
		if err != nil {
			return nil, &InvalidCertificateError{Field: field, Reason: "malformed option name"}
		}
		if name == "" {
			return nil, &InvalidCertificateError{Field: field, Reason: "certificate option name must not be empty"}
		}
		if len(opts) > 0 && opts[len(opts)-1].Name >= name {
			return nil, &InvalidCertificateError{
				Field:  field,
				Reason: "certificate options must have unique names in strictly ascending lexical order",
			}
		}
		data, err := r.readBytes(field + ".data")
		if err != nil {
			return nil, &InvalidCertificateError{Field: field, Reason: "malformed option data"}
		}
		var clonedData []byte
		if len(data) > 0 {
			clonedData = bytes.Clone(data)
		}
		opts = append(opts, CertificateOption{
			Name: name,
			Data: clonedData,
		})
	}
	return opts, nil
}

func decodePrincipals(raw []byte) ([]string, error) {
	r := sshReader{rem: raw}
	var principals []string
	for !r.empty() {
		p, err := r.readString("valid_principals")
		if err != nil {
			return nil, &InvalidCertificateError{
				Field:  "valid_principals",
				Reason: "malformed principal list",
			}
		}
		if p == "" {
			return nil, &InvalidCertificateError{
				Field:  "valid_principals",
				Reason: "principal name must not be empty",
			}
		}
		principals = append(principals, p)
	}
	return principals, nil
}

func encodePrincipals(principals []string) ([]byte, error) {
	var buf []byte
	for _, p := range principals {
		if p == "" {
			return nil, &InvalidCertificateError{
				Field:  "valid_principals",
				Reason: "principal name must not be empty",
			}
		}
		var err error
		if buf, err = appendSSHString(buf, p, "valid_principals"); err != nil {
			return nil, &InvalidCertificateError{Field: "valid_principals", Reason: err.Error()}
		}
	}
	return buf, nil
}

// SignedPrefixBytes encodes the signed certificate prefix (from the leading
// certificate algorithm string through signature_key) after validating user
// certificate invariants.
func (c *Certificate) SignedPrefixBytes() ([]byte, error) {
	if c == nil {
		return nil, &InvalidCertificateError{
			Field:  "certificate",
			Reason: "certificate is nil",
		}
	}
	certAlg, ok := certAlgForSubjectAlg(c.SubjectKey.alg)
	if !ok || c.SubjectKey.IsZero() {
		return nil, &InvalidCertificateError{
			Field:  "subject_key",
			Reason: "certificate subject key is unset or unsupported",
		}
	}
	if len(c.Nonce) == 0 {
		return nil, &InvalidCertificateError{
			Field:  "nonce",
			Reason: "certificate nonce must not be empty",
		}
	}
	if c.Type != CertTypeUser {
		return nil, &InvalidCertificateError{
			Field:  "type",
			Reason: "certificate type must be SSH2_CERT_TYPE_USER (1)",
		}
	}
	if c.SignatureKey.IsZero() {
		return nil, &InvalidCertificateError{
			Field:  "signature_key",
			Reason: "certificate CA signature_key must not be zero",
		}
	}

	principalsBlob, err := encodePrincipals(c.Principals)
	if err != nil {
		return nil, err
	}
	critBlob, err := encodeCertOptions(c.CriticalOptions, "critical_options")
	if err != nil {
		return nil, err
	}
	extBlob, err := encodeCertOptions(c.Extensions, "extensions")
	if err != nil {
		return nil, err
	}

	var out []byte
	if out, err = appendSSHString(out, certAlg, "cert_algorithm"); err != nil {
		return nil, &InvalidCertificateError{Field: "cert_algorithm", Reason: err.Error()}
	}
	if out, err = appendSSHBytes(out, c.Nonce, "nonce"); err != nil {
		return nil, &InvalidCertificateError{Field: "nonce", Reason: err.Error()}
	}
	subjectBody, err := c.SubjectKey.wireBodyBytes()
	if err != nil {
		return nil, &InvalidCertificateError{Field: "subject_key", Reason: err.Error()}
	}
	out = append(out, subjectBody...)
	out = appendUint64(out, c.Serial)
	out = appendUint32(out, c.Type)
	if out, err = appendSSHString(out, c.KeyID, "key_id"); err != nil {
		return nil, &InvalidCertificateError{Field: "key_id", Reason: err.Error()}
	}
	if out, err = appendSSHBytes(out, principalsBlob, "valid_principals"); err != nil {
		return nil, &InvalidCertificateError{Field: "valid_principals", Reason: err.Error()}
	}
	out = appendUint64(out, c.ValidAfter)
	out = appendUint64(out, c.ValidBefore)
	if out, err = appendSSHBytes(out, critBlob, "critical_options"); err != nil {
		return nil, &InvalidCertificateError{Field: "critical_options", Reason: err.Error()}
	}
	if out, err = appendSSHBytes(out, extBlob, "extensions"); err != nil {
		return nil, &InvalidCertificateError{Field: "extensions", Reason: err.Error()}
	}
	if out, err = appendSSHBytes(out, c.Reserved, "reserved"); err != nil {
		return nil, &InvalidCertificateError{Field: "reserved", Reason: err.Error()}
	}
	if out, err = appendSSHBytes(out, c.SignatureKey.WireBytes(), "signature_key"); err != nil {
		return nil, &InvalidCertificateError{Field: "signature_key", Reason: err.Error()}
	}
	return out, nil
}

// WireBytes encodes c into its full OpenSSH v01 certificate wire blob.
func (c *Certificate) WireBytes() ([]byte, error) {
	prefix, err := c.SignedPrefixBytes()
	if err != nil {
		return nil, err
	}
	if len(c.SignatureBlob) == 0 {
		return nil, &InvalidCertificateError{
			Field:  "signature",
			Reason: "certificate CA signature blob must not be empty",
		}
	}
	out, err := appendSSHBytes(prefix, c.SignatureBlob, "signature")
	if err != nil {
		return nil, &InvalidCertificateError{Field: "signature", Reason: err.Error()}
	}
	return out, nil
}

// VerifyCA cryptographically verifies c's CA signature over c's signed prefix
// using c.SignatureKey, requiring user certificate type 1 and rejecting SHA-1
// ssh-rsa CA signatures.
func (c *Certificate) VerifyCA() error {
	prefix, err := c.SignedPrefixBytes()
	if err != nil {
		return err
	}
	if len(c.SignatureBlob) == 0 {
		return &InvalidCertificateError{
			Field:  "signature",
			Reason: "certificate CA signature blob must not be empty",
		}
	}
	if _, err := verifySignatureBlob(c.SignatureKey, prefix, c.SignatureBlob); err != nil {
		var unsup *UnsupportedKeyAlgorithmError
		if errors.As(err, &unsup) {
			return err
		}
		return &InvalidCertificateError{
			Field:  "signature",
			Reason: "CA signature verification failed: " + err.Error(),
		}
	}
	return nil
}

// ParseCertificate parses an OpenSSH v01 user certificate wire blob, requiring
// user certificate type 1, a supported raw CA signature_key (rejecting nested
// certificates), and zero trailing bytes.
//
// ParseCertificate parses structural wire fields without verifying the CA
// signature; call [Certificate.VerifyCA] (invoked automatically by
// [VerifyBinary], [VerifyArmored], [NewVerifier], and [NewSigner]) to verify
// the CA signature.
func ParseCertificate(wire []byte) (*Certificate, error) {
	r := sshReader{rem: wire}
	certAlg, err := r.readString("cert_algorithm")
	if err != nil {
		return nil, &InvalidCertificateError{
			Field:  "cert_algorithm",
			Reason: err.Error(),
		}
	}
	subjectAlg, ok := subjectAlgForCertAlg(certAlg)
	if !ok {
		if KeyAlgorithm(certAlg).Valid() {
			return nil, &InvalidCertificateError{
				Field:  "cert_algorithm",
				Reason: "expected OpenSSH v01 certificate algorithm, got raw public key",
			}
		}
		return nil, &UnsupportedKeyAlgorithmError{
			Algorithm: certAlg,
			Reason:    "unsupported OpenSSH certificate algorithm",
		}
	}

	nonce, err := r.readBytes("nonce")
	if err != nil || len(nonce) == 0 {
		return nil, &InvalidCertificateError{
			Field:  "nonce",
			Reason: "missing or empty certificate nonce",
		}
	}

	subjectKey, err := parseKeyBody(subjectAlg, &r)
	if err != nil {
		return nil, &InvalidCertificateError{
			Field:  "subject_key",
			Reason: err.Error(),
		}
	}

	serial, err := r.readUint64("serial")
	if err != nil {
		return nil, &InvalidCertificateError{Field: "serial", Reason: err.Error()}
	}

	certType, err := r.readUint32("type")
	if err != nil {
		return nil, &InvalidCertificateError{Field: "type", Reason: err.Error()}
	}
	if certType != CertTypeUser {
		return nil, &InvalidCertificateError{
			Field:  "type",
			Reason: "only OpenSSH user certificates (type 1) are permitted",
		}
	}

	keyID, err := r.readString("key_id")
	if err != nil {
		return nil, &InvalidCertificateError{Field: "key_id", Reason: err.Error()}
	}

	principalsRaw, err := r.readBytes("valid_principals")
	if err != nil {
		return nil, &InvalidCertificateError{Field: "valid_principals", Reason: err.Error()}
	}
	principals, err := decodePrincipals(principalsRaw)
	if err != nil {
		return nil, err
	}

	validAfter, err := r.readUint64("valid_after")
	if err != nil {
		return nil, &InvalidCertificateError{Field: "valid_after", Reason: err.Error()}
	}
	validBefore, err := r.readUint64("valid_before")
	if err != nil {
		return nil, &InvalidCertificateError{Field: "valid_before", Reason: err.Error()}
	}

	critRaw, err := r.readBytes("critical_options")
	if err != nil {
		return nil, &InvalidCertificateError{Field: "critical_options", Reason: err.Error()}
	}
	critOpts, err := decodeCertOptions(critRaw, "critical_options")
	if err != nil {
		return nil, err
	}

	extRaw, err := r.readBytes("extensions")
	if err != nil {
		return nil, &InvalidCertificateError{Field: "extensions", Reason: err.Error()}
	}
	exts, err := decodeCertOptions(extRaw, "extensions")
	if err != nil {
		return nil, err
	}

	reserved, err := r.readBytes("reserved")
	if err != nil {
		return nil, &InvalidCertificateError{Field: "reserved", Reason: err.Error()}
	}

	sigKeyRaw, err := r.readBytes("signature_key")
	if err != nil || len(sigKeyRaw) == 0 {
		return nil, &InvalidCertificateError{
			Field:  "signature_key",
			Reason: "missing or empty CA signature_key",
		}
	}
	sigKeyPeek := sshReader{rem: sigKeyRaw}
	sigKeyAlg, err := sigKeyPeek.readString("signature_key.algorithm")
	if err != nil {
		return nil, &InvalidCertificateError{
			Field:  "signature_key",
			Reason: err.Error(),
		}
	}
	if isCertAlgorithmName(sigKeyAlg) {
		return nil, &InvalidCertificateError{
			Field:  "signature_key",
			Reason: "nested certificate CA keys are not permitted",
		}
	}
	sigKey, err := ParsePublicKey(sigKeyRaw)
	if err != nil {
		var unsup *UnsupportedKeyAlgorithmError
		if errors.As(err, &unsup) {
			return nil, err
		}
		return nil, &InvalidCertificateError{
			Field:  "signature_key",
			Reason: err.Error(),
		}
	}

	sigBlob, err := r.readBytes("signature")
	if err != nil || len(sigBlob) == 0 {
		return nil, &InvalidCertificateError{
			Field:  "signature",
			Reason: "missing or empty CA signature",
		}
	}
	if !r.empty() {
		return nil, &InvalidCertificateError{
			Field:  "certificate",
			Reason: "trailing bytes after certificate CA signature",
		}
	}

	var clonedReserved []byte
	if len(reserved) > 0 {
		clonedReserved = bytes.Clone(reserved)
	}
	return &Certificate{
		Nonce:           bytes.Clone(nonce),
		SubjectKey:      subjectKey,
		Serial:          serial,
		Type:            certType,
		KeyID:           keyID,
		Principals:      principals,
		ValidAfter:      validAfter,
		ValidBefore:     validBefore,
		CriticalOptions: critOpts,
		Extensions:      exts,
		Reserved:        clonedReserved,
		SignatureKey:    sigKey,
		SignatureBlob:   bytes.Clone(sigBlob),
	}, nil
}

// UserCertificateSpec configures construction and CA signing of an OpenSSH v01
// user certificate via [BuildUserCertificate].
type UserCertificateSpec struct {
	Nonce                 []byte
	SubjectKey            PublicKey
	Serial                uint64
	KeyID                 string
	Principals            []string
	ValidAfter            uint64
	ValidBefore           uint64
	CriticalOptions       []CertificateOption
	Extensions            []CertificateOption
	Reserved              []byte
	RSASignatureAlgorithm SignatureAlgorithm
}

// DefaultUserCertificateSpec returns a [UserCertificateSpec] configured with
// [ValidBeforeForever] and [SigRSASHA512] for subjectKey, keyID, and principals.
func DefaultUserCertificateSpec(subjectKey PublicKey, keyID string, principals ...string) UserCertificateSpec {
	return UserCertificateSpec{
		SubjectKey:            subjectKey,
		KeyID:                 keyID,
		Principals:            slices.Clone(principals),
		ValidBefore:           ValidBeforeForever,
		RSASignatureAlgorithm: defaultRSASigAlg,
	}
}

// BuildUserCertificate constructs and signs an OpenSSH v01 user certificate
// using caSigner.
func BuildUserCertificate(ctx context.Context, spec UserCertificateSpec, caSigner crypto.Signer) (*Certificate, error) {
	if ctx == nil {
		panic(panicNilContext)
	}
	if spec.SubjectKey.IsZero() {
		return nil, &InvalidOptionsError{
			Option: "SubjectKey",
			Reason: "subject PublicKey must not be zero",
		}
	}
	if caSigner == nil {
		return nil, &InvalidOptionsError{
			Option: "CASigner",
			Reason: "CA crypto.Signer must not be nil",
		}
	}
	caPub, err := PublicKeyFromCrypto(caSigner.Public())
	if err != nil {
		return nil, err
	}
	rsaAlg := spec.RSASignatureAlgorithm
	if caPub.alg == KeyRSA {
		if rsaAlg != SigRSASHA256 && rsaAlg != SigRSASHA512 {
			return nil, &InvalidOptionsError{
				Option: "RSASignatureAlgorithm",
				Value:  string(rsaAlg),
				Reason: "RSA CA signature algorithm must be rsa-sha2-256 or rsa-sha2-512",
			}
		}
	} else if rsaAlg != "" && rsaAlg != SigRSASHA256 && rsaAlg != SigRSASHA512 {
		return nil, &InvalidOptionsError{
			Option: "RSASignatureAlgorithm",
			Value:  string(rsaAlg),
			Reason: "RSA CA signature algorithm must be empty, rsa-sha2-256, or rsa-sha2-512",
		}
	}

	sortedCrit := make([]CertificateOption, len(spec.CriticalOptions))
	for i, opt := range spec.CriticalOptions {
		sortedCrit[i] = CertificateOption{Name: opt.Name, Data: bytes.Clone(opt.Data)}
	}
	slices.SortFunc(sortedCrit, func(a, b CertificateOption) int {
		return cmp.Compare(a.Name, b.Name)
	})

	sortedExt := make([]CertificateOption, len(spec.Extensions))
	for i, opt := range spec.Extensions {
		sortedExt[i] = CertificateOption{Name: opt.Name, Data: bytes.Clone(opt.Data)}
	}
	slices.SortFunc(sortedExt, func(a, b CertificateOption) int {
		return cmp.Compare(a.Name, b.Name)
	})

	if _, err := encodePrincipals(spec.Principals); err != nil {
		return nil, err
	}
	if _, err := encodeCertOptions(sortedCrit, "critical_options"); err != nil {
		return nil, err
	}
	if _, err := encodeCertOptions(sortedExt, "extensions"); err != nil {
		return nil, err
	}

	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	nonce := bytes.Clone(spec.Nonce)
	if len(nonce) == 0 {
		nonce = make([]byte, defaultCertNonceBytes)
		if _, err := rand.Read(nonce); err != nil {
			return nil, err
		}
	}

	cert := &Certificate{
		Nonce:           nonce,
		SubjectKey:      spec.SubjectKey,
		Serial:          spec.Serial,
		Type:            CertTypeUser,
		KeyID:           spec.KeyID,
		Principals:      slices.Clone(spec.Principals),
		ValidAfter:      spec.ValidAfter,
		ValidBefore:     spec.ValidBefore,
		CriticalOptions: sortedCrit,
		Extensions:      sortedExt,
		Reserved:        bytes.Clone(spec.Reserved),
		SignatureKey:    caPub,
	}

	prefix, err := cert.SignedPrefixBytes()
	if err != nil {
		return nil, err
	}
	sigBlob, err := signDataBlob(caSigner, caPub, rsaAlg, prefix)
	if cancelErr := checkContext(ctx); cancelErr != nil {
		return nil, cancelErr
	}
	if err != nil {
		return nil, err
	}
	cert.SignatureBlob = sigBlob
	return cert, nil
}
