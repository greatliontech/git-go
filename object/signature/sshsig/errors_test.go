package sshsig

import (
	"errors"
	"strings"
	"testing"
)

func TestErrorsAndSentinels(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		err       error
		nilPtrErr error
		sentinel  ErrorKind
		wantSub   string
	}{
		{
			name:      "MalformedArmorError",
			err:       &MalformedArmorError{Offset: 12, Reason: "bad line"},
			nilPtrErr: (*MalformedArmorError)(nil),
			sentinel:  ErrMalformedArmor,
			wantSub:   "byte 12",
		},
		{
			name:      "MalformedEnvelopeError",
			err:       &MalformedEnvelopeError{Field: "version", Reason: "unsupported"},
			nilPtrErr: (*MalformedEnvelopeError)(nil),
			sentinel:  ErrMalformedEnvelope,
			wantSub:   "(version)",
		},
		{
			name:      "UnsupportedKeyAlgorithmError",
			err:       &UnsupportedKeyAlgorithmError{Algorithm: "ssh-rsa", Reason: "sha1 disallowed"},
			nilPtrErr: (*UnsupportedKeyAlgorithmError)(nil),
			sentinel:  ErrUnsupportedKeyAlgorithm,
			wantSub:   "\"ssh-rsa\"",
		},
		{
			name:      "InvalidCertificateError",
			err:       &InvalidCertificateError{Field: "type", Reason: "host cert"},
			nilPtrErr: (*InvalidCertificateError)(nil),
			sentinel:  ErrInvalidCertificate,
			wantSub:   "(type)",
		},
		{
			name:      "NamespaceMismatchError",
			err:       &NamespaceMismatchError{Expected: "git", Actual: "file"},
			nilPtrErr: (*NamespaceMismatchError)(nil),
			sentinel:  ErrNamespaceMismatch,
			wantSub:   "got \"file\", want \"git\"",
		},
		{
			name:      "InvalidSignatureError",
			err:       &InvalidSignatureError{Reason: "bad ed25519 sig"},
			nilPtrErr: (*InvalidSignatureError)(nil),
			sentinel:  ErrInvalidSignature,
			wantSub:   "bad ed25519 sig",
		},
		{
			name:      "InvalidOptionsError",
			err:       &InvalidOptionsError{Option: "Namespace", Value: "", Reason: "empty"},
			nilPtrErr: (*InvalidOptionsError)(nil),
			sentinel:  ErrInvalidOptions,
			wantSub:   "Namespace",
		},
	}

	allSentinels := []ErrorKind{
		ErrMalformedArmor,
		ErrMalformedEnvelope,
		ErrUnsupportedKeyAlgorithm,
		ErrInvalidCertificate,
		ErrNamespaceMismatch,
		ErrInvalidSignature,
		ErrInvalidOptions,
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !errors.Is(tc.err, tc.sentinel) {
				t.Fatalf("errors.Is(%v, %v) = false, want true", tc.err, tc.sentinel)
			}
			if errors.Is(tc.nilPtrErr, tc.sentinel) {
				t.Fatalf("typed-nil %s matched %v", tc.name, tc.sentinel)
			}
			if got := tc.nilPtrErr.Error(); got != tc.sentinel.Error() {
				t.Fatalf("typed-nil Error() = %q, want %q", got, tc.sentinel.Error())
			}
			if got := tc.err.Error(); !strings.Contains(got, tc.wantSub) {
				t.Fatalf("Error() = %q, missing %q", got, tc.wantSub)
			}
			for _, other := range allSentinels {
				if other == tc.sentinel {
					continue
				}
				if errors.Is(tc.err, other) {
					t.Fatalf("%s unexpectedly matched %v", tc.name, other)
				}
			}
		})
	}

	// Also verify empty-field branches on Error() formatting.
	if got := (&MalformedEnvelopeError{Reason: "trunc"}).Error(); !strings.Contains(got, "trunc") {
		t.Fatalf("empty-field MalformedEnvelopeError = %q", got)
	}
	if got := (&UnsupportedKeyAlgorithmError{Reason: "unknown"}).Error(); !strings.Contains(got, "unknown") {
		t.Fatalf("empty-field UnsupportedKeyAlgorithmError = %q", got)
	}
	if got := (&InvalidCertificateError{Reason: "bad"}).Error(); !strings.Contains(got, "bad") {
		t.Fatalf("empty-field InvalidCertificateError = %q", got)
	}
	if got := (&InvalidOptionsError{Option: "HashAlgorithm", Value: "md5", Reason: "unsupported"}).Error(); !strings.Contains(got, "\"md5\"") {
		t.Fatalf("valued InvalidOptionsError = %q", got)
	}
}
