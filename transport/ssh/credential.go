package ssh

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/greatliontech/git-go/credential"
	gossh "golang.org/x/crypto/ssh"
)

type gosshCredentialSigner struct {
	inner gossh.Signer
}

func (s *gosshCredentialSigner) PublicKeyAlgorithm() string {
	return s.inner.PublicKey().Type()
}

func (s *gosshCredentialSigner) PublicKeyBytes() []byte {
	return slices.Clone(s.inner.PublicKey().Marshal())
}

func (s *gosshCredentialSigner) Sign(r io.Reader, data []byte) ([]byte, error) {
	if r == nil {
		r = rand.Reader
	}
	sig, err := s.inner.Sign(r, data)
	if err != nil {
		return nil, err
	}
	return gossh.Marshal(sig), nil
}

func (s *gosshCredentialSigner) SignWithAlgorithm(r io.Reader, data []byte, algorithm string) ([]byte, error) {
	if r == nil {
		r = rand.Reader
	}
	if as, ok := s.inner.(gossh.AlgorithmSigner); ok {
		sig, err := as.SignWithAlgorithm(r, data, algorithm)
		if err != nil {
			return nil, err
		}
		return gossh.Marshal(sig), nil
	}
	if algorithm == "" || algorithm == s.inner.PublicKey().Type() {
		return s.Sign(r, data)
	}
	return nil, fmt.Errorf("ssh: signer does not support algorithm %q", algorithm)
}

func (s *gosshCredentialSigner) gosshSigner() gossh.Signer {
	return s.inner
}

// NewCredentialSigner adapts a [gossh.Signer] into an opaque
// [credential.SSHSigner] suitable for [credential.NewSSHSigners] without
// exposing private key material. A nil signer returns nil.
func NewCredentialSigner(signer gossh.Signer) credential.SSHSigner {
	if signer == nil || signer.PublicKey() == nil {
		return nil
	}
	return &gosshCredentialSigner{inner: signer}
}

type adaptedCredentialSigner struct {
	pub gossh.PublicKey
	cs  credential.SSHSigner
}

func (s *adaptedCredentialSigner) PublicKey() gossh.PublicKey {
	return s.pub
}

func (s *adaptedCredentialSigner) Sign(r io.Reader, data []byte) (*gossh.Signature, error) {
	if r == nil {
		r = rand.Reader
	}
	rawSig, err := s.cs.Sign(r, data)
	if err != nil {
		return nil, err
	}
	var parsed gossh.Signature
	if uErr := gossh.Unmarshal(rawSig, &parsed); uErr == nil && parsed.Format != "" && len(parsed.Rest) == 0 {
		return &parsed, nil
	}
	return &gossh.Signature{
		Format: cmp.Or(s.cs.PublicKeyAlgorithm(), s.pub.Type()),
		Blob:   slices.Clone(rawSig),
	}, nil
}

func (s *adaptedCredentialSigner) SignWithAlgorithm(r io.Reader, data []byte, algorithm string) (*gossh.Signature, error) {
	if r == nil {
		r = rand.Reader
	}
	if as, ok := s.cs.(credential.SSHAlgorithmSigner); ok {
		rawSig, err := as.SignWithAlgorithm(r, data, algorithm)
		if err != nil {
			return nil, err
		}
		var parsed gossh.Signature
		if uErr := gossh.Unmarshal(rawSig, &parsed); uErr == nil && parsed.Format != "" && len(parsed.Rest) == 0 {
			return &parsed, nil
		}
		return &gossh.Signature{
			Format: cmp.Or(algorithm, s.cs.PublicKeyAlgorithm(), s.pub.Type()),
			Blob:   slices.Clone(rawSig),
		}, nil
	}
	if algorithm == "" || algorithm == s.pub.Type() || algorithm == s.cs.PublicKeyAlgorithm() {
		return s.Sign(r, data)
	}
	return nil, fmt.Errorf("ssh: signer does not support algorithm %q", algorithm)
}

func adaptCredentialSSHSigner(cs credential.SSHSigner, dest credential.Destination) (gossh.Signer, error) {
	if cs == nil {
		return nil, &credential.InvalidCredentialError{
			Destination: dest,
			Phase:       credential.PhaseSend,
			Field:       "signers",
			Reason:      "nil credential.SSHSigner",
		}
	}
	if native, ok := cs.(interface{ gosshSigner() gossh.Signer }); ok {
		if inner := native.gosshSigner(); inner != nil && inner.PublicKey() != nil {
			return inner, nil
		}
	}
	pub, err := gossh.ParsePublicKey(cs.PublicKeyBytes())
	if err != nil {
		return nil, &credential.InvalidCredentialError{
			Destination: dest,
			Phase:       credential.PhaseSend,
			Field:       "signers",
			Reason:      "invalid SSH public key bytes in credential.SSHSigner",
			Cause:       credential.RedactError(err),
		}
	}
	return &adaptedCredentialSigner{pub: pub, cs: cs}, nil
}

type allowedMethodFilterSource struct {
	inner   credential.Source
	allowed []string
}

func (s *allowedMethodFilterSource) Name() string { return s.inner.Name() }

func (s *allowedMethodFilterSource) Get(ctx context.Context, req credential.Request) (credential.Credential, bool, error) {
	cred, found, err := s.inner.Get(ctx, req)
	if err != nil || !found || len(s.allowed) == 0 {
		return cred, found, err
	}
	var wantMethod string
	switch cred.Kind() {
	case credential.KindSSHSigners:
		wantMethod = "publickey"
	case credential.KindBasic:
		wantMethod = "password"
	}
	if wantMethod != "" && !slices.Contains(s.allowed, wantMethod) {
		return credential.Credential{}, false, nil
	}
	return cred, true, nil
}

func (s *allowedMethodFilterSource) ReportOutcome(ctx context.Context, outcome credential.Outcome) error {
	return s.inner.ReportOutcome(ctx, outcome)
}

// CredentialAuthProvider returns an [AuthProvider] that selects SSH
// authentication material ([credential.KindSSHSigners] or
// [credential.KindBasic]) from `req.Credentials`, enforces exact `(scheme,
// host, port)` destination binding, and reports authentication approval or
// rejection back to the answering [credential.Source].
func CredentialAuthProvider(fallbackUser string) AuthProvider {
	return AuthProviderFunc(func(ctx context.Context, req AuthRequest) ([]gossh.AuthMethod, error) {
		port := req.Port
		if port <= 0 {
			if req.Address.HasPort() {
				port = req.Address.Port()
			} else {
				port = DefaultPort
			}
		}
		dest, err := credential.NewDestination("ssh", net.JoinHostPort(req.Host, strconv.Itoa(port)), req.Address.Path())
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		user := cmp.Or(req.User, req.Address.User(), fallbackUser, "git")
		now := time.Now().UTC()

		sources := req.Credentials
		if len(req.allowedMethods) > 0 && len(sources) > 0 {
			wrapped := make([]credential.Source, 0, len(sources))
			for _, src := range sources {
				if src == nil {
					continue
				}
				wrapped = append(wrapped, &allowedMethodFilterSource{
					inner:   src,
					allowed: req.allowedMethods,
				})
			}
			sources = wrapped
		}

		ans, _, sErr := credential.Select(ctx, credential.Request{
			Destination: dest,
			Username:    user,
			Now:         now,
		}, true, sources...)
		if sErr != nil {
			return nil, sErr
		}

		cred := ans.Credential()
		makeOutcomeHook := func(schemeName string) outcomeHookFunc {
			return func(oCtx context.Context, accepted bool, cause error) error {
				outcomeTime := time.Now().UTC()
				if accepted {
					return ans.ApproveOnce(oCtx, false, outcomeTime)
				}
				rErr := ans.Reject(oCtx, false, outcomeTime)
				refused := &credential.RefusedError{
					Destination:     dest,
					Phase:           credential.PhaseSend,
					Source:          ans.SourceName(),
					ChallengeScheme: schemeName,
					Cause:           credential.RedactError(cause, cred.Secrets()...),
				}
				if rErr != nil {
					return errors.Join(refused, rErr)
				}
				return refused
			}
		}

		switch cred.Kind() {
		case credential.KindSSHSigners:
			rawSigners, kErr := cred.SSHSignersFor(dest)
			if kErr != nil {
				return nil, kErr
			}
			signers := make([]gossh.Signer, 0, len(rawSigners))
			for _, cs := range rawSigners {
				sg, aErr := adaptCredentialSSHSigner(cs, dest)
				if aErr != nil {
					return nil, aErr
				}
				signers = append(signers, sg)
			}
			tm := newPublicKeysAuthMethod(signers, makeOutcomeHook("publickey"))
			if req.Address.User() == "" && cred.Username() != "" {
				tm.overrideUser = cred.Username()
			}
			return []gossh.AuthMethod{tm}, nil

		case credential.KindBasic:
			if err := cred.CheckSendScope(dest, false); err != nil {
				return nil, err
			}
			tm := newPasswordAuthMethod(cred.Password(), makeOutcomeHook("password"))
			if req.Address.User() == "" && cred.Username() != "" {
				tm.overrideUser = cred.Username()
			}
			return []gossh.AuthMethod{tm}, nil

		default:
			return nil, &credential.InvalidCredentialError{
				Destination: dest,
				Phase:       credential.PhaseSend,
				Source:      ans.SourceName(),
				Field:       "kind",
				Reason:      fmt.Sprintf("credential kind %s is not supported for SSH authentication", cred.Kind()),
			}
		}
	})
}

// CredentialHostKeyVerifier adapts a [credential.SSHHostKeyVerifier] into an
// [HostKeyVerifier], normalizing omitted or non-positive ports to [DefaultPort]
// and preserving structured [credential.ErrServerUnverified] rejection causes.
func CredentialHostKeyVerifier(verifier credential.SSHHostKeyVerifier) HostKeyVerifier {
	if verifier == nil {
		return HostKeyVerifierFunc(nil)
	}
	if fn, ok := verifier.(credential.SSHHostKeyVerifierFunc); ok && fn == nil {
		return HostKeyVerifierFunc(nil)
	}
	return HostKeyVerifierFunc(func(ctx context.Context, req HostKeyCheckRequest) error {
		if req.PublicKey == nil {
			return &HostKeyRejectedError{
				Host:   req.Host,
				Reason: "missing peer host public key",
			}
		}
		port := req.Port
		if port <= 0 {
			port = DefaultPort
		}
		dest, err := credential.NewDestination("ssh", net.JoinHostPort(req.Host, strconv.Itoa(port)), req.Address.Path())
		if err != nil {
			return &HostKeyRejectedError{
				Host:   req.Host,
				Reason: err.Error(),
				Cause:  err,
			}
		}
		if vErr := credential.VerifySSHHostKey(ctx, verifier, dest, req.PublicKey.Type(), req.PublicKey.Marshal()); vErr != nil {
			if ctx.Err() != nil && (errors.Is(vErr, context.Canceled) || errors.Is(vErr, context.DeadlineExceeded)) {
				return ctx.Err()
			}
			var hErr *HostKeyRejectedError
			if errors.As(vErr, &hErr) {
				return vErr
			}
			var remoteStr string
			if req.RemoteAddr != nil {
				remoteStr = req.RemoteAddr.String()
			}
			return &HostKeyRejectedError{
				Host:         req.Host,
				RemoteAddr:   remoteStr,
				KeyAlgorithm: req.PublicKey.Type(),
				Fingerprint:  gossh.FingerprintSHA256(req.PublicKey),
				Reason:       vErr.Error(),
				Cause:        vErr,
			}
		}
		return nil
	})
}
