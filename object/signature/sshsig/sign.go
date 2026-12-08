package sshsig

import (
	"context"
	"crypto"

	"github.com/greatliontech/git-go/object/signature"
)

// SignOptions configures SSHSIG binary and armored signature generation.
// Zero values represent literal empty states; use [DefaultSignOptions] for
// standard Git signing defaults.
type SignOptions struct {
	Namespace             string
	HashAlgorithm         HashAlgorithm
	RSASignatureAlgorithm SignatureAlgorithm
	Certificate           *Certificate
}

// DefaultSignOptions returns [SignOptions] configured with Namespace: "git",
// HashAlgorithm: [HashSHA512], and RSASignatureAlgorithm: [SigRSASHA512].
func DefaultSignOptions() SignOptions {
	return SignOptions{
		Namespace:             DefaultNamespace,
		HashAlgorithm:         defaultHashAlgorithm,
		RSASignatureAlgorithm: defaultRSASigAlg,
	}
}

type resolvedSignerConfig struct {
	signer        crypto.Signer
	subjectKey    PublicKey
	publicKeyBlob []byte
	namespace     string
	hashAlg       HashAlgorithm
	rsaSigAlg     SignatureAlgorithm
}

func resolveSignerConfig(signer crypto.Signer, opts SignOptions) (resolvedSignerConfig, error) {
	if signer == nil {
		return resolvedSignerConfig{}, &InvalidOptionsError{
			Option: "Signer",
			Reason: "crypto.Signer must not be nil",
		}
	}
	subjectKey, err := PublicKeyFromCrypto(signer.Public())
	if err != nil {
		return resolvedSignerConfig{}, err
	}
	if opts.Namespace == "" {
		return resolvedSignerConfig{}, &InvalidOptionsError{
			Option: "Namespace",
			Reason: "namespace must not be empty",
		}
	}
	if !opts.HashAlgorithm.Valid() {
		return resolvedSignerConfig{}, &InvalidOptionsError{
			Option: "HashAlgorithm",
			Value:  string(opts.HashAlgorithm),
			Reason: "hash algorithm must be sha256 or sha512",
		}
	}
	if subjectKey.alg == KeyRSA {
		if opts.RSASignatureAlgorithm != SigRSASHA256 && opts.RSASignatureAlgorithm != SigRSASHA512 {
			return resolvedSignerConfig{}, &InvalidOptionsError{
				Option: "RSASignatureAlgorithm",
				Value:  string(opts.RSASignatureAlgorithm),
				Reason: "RSA signature algorithm must be rsa-sha2-256 or rsa-sha2-512",
			}
		}
	} else if opts.RSASignatureAlgorithm != "" &&
		opts.RSASignatureAlgorithm != SigRSASHA256 &&
		opts.RSASignatureAlgorithm != SigRSASHA512 {
		return resolvedSignerConfig{}, &InvalidOptionsError{
			Option: "RSASignatureAlgorithm",
			Value:  string(opts.RSASignatureAlgorithm),
			Reason: "RSA signature algorithm must be empty, rsa-sha2-256, or rsa-sha2-512",
		}
	}

	pubBlob := subjectKey.WireBytes()
	if opts.Certificate != nil {
		certCopy := cloneCertificate(opts.Certificate)
		if err := certCopy.VerifyCA(); err != nil {
			return resolvedSignerConfig{}, err
		}
		if !certCopy.SubjectKey.Equal(subjectKey) {
			return resolvedSignerConfig{}, &InvalidOptionsError{
				Option: "Certificate",
				Reason: "certificate subject key does not match crypto.Signer public key",
			}
		}
		certWire, err := certCopy.WireBytes()
		if err != nil {
			return resolvedSignerConfig{}, err
		}
		pubBlob = certWire
	}

	return resolvedSignerConfig{
		signer:        signer,
		subjectKey:    subjectKey,
		publicKeyBlob: pubBlob,
		namespace:     opts.Namespace,
		hashAlg:       opts.HashAlgorithm,
		rsaSigAlg:     opts.RSASignatureAlgorithm,
	}, nil
}

func signWithResolvedConfig(ctx context.Context, cfg resolvedSignerConfig, payload []byte) ([]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	preimage, err := Preimage(cfg.namespace, nil, cfg.hashAlg, payload)
	if err != nil {
		return nil, err
	}
	sigBlob, err := signDataBlob(cfg.signer, cfg.subjectKey, cfg.rsaSigAlg, preimage)
	if cancelErr := checkContext(ctx); cancelErr != nil {
		return nil, cancelErr
	}
	if err != nil {
		return nil, err
	}
	return EncodeBinary(Envelope{
		Version:       Version,
		PublicKeyBlob: cfg.publicKeyBlob,
		Namespace:     cfg.namespace,
		HashAlgorithm: cfg.hashAlg,
		SignatureBlob: sigBlob,
	})
}

// SignBinary signs payload using signer under opts and returns the binary
// SSHSIG version 1 envelope bytes.
func SignBinary(ctx context.Context, signer crypto.Signer, payload []byte, opts SignOptions) ([]byte, error) {
	if ctx == nil {
		panic(panicNilContext)
	}
	cfg, err := resolveSignerConfig(signer, opts)
	if err != nil {
		return nil, err
	}
	return signWithResolvedConfig(ctx, cfg, payload)
}

// SignArmored signs payload using signer under opts and returns the canonical
// 70-column PEM-armored SSHSIG signature ending with LF.
func SignArmored(ctx context.Context, signer crypto.Signer, payload []byte, opts SignOptions) ([]byte, error) {
	raw, err := SignBinary(ctx, signer, payload, opts)
	if err != nil {
		return nil, err
	}
	return Armor(raw), nil
}

type sshSigner struct {
	cfg resolvedSignerConfig
}

func (s *sshSigner) Sign(ctx context.Context, payload []byte) ([]byte, error) {
	if ctx == nil {
		panic(panicNilContext)
	}
	raw, err := signWithResolvedConfig(ctx, s.cfg, payload)
	if err != nil {
		return nil, err
	}
	return Armor(raw), nil
}

// NewSigner constructs a [signature.Signer] backed directly by a Go
// [crypto.Signer] (with either its raw public key or a CA-verified OpenSSH v01
// user certificate matching signer.Public()).
func NewSigner(signer crypto.Signer, opts SignOptions) (signature.Signer, error) {
	cfg, err := resolveSignerConfig(signer, opts)
	if err != nil {
		return nil, err
	}
	return &sshSigner{cfg: cfg}, nil
}
