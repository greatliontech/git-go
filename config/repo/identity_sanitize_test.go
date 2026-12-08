package repo_test

import (
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func isEdgeTrimmedByteForTest(c byte) bool {
	if c <= 0x20 {
		return true
	}
	switch c {
	case ',', ':', ';', '<', '>', '"', '\\', '\'':
		return true
	default:
		return false
	}
}

func TestSanitizeIdentityField(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-identity")

	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{" \t\r\n\x00,;:<>\"\\' ", ""},
		{"Ada Lovelace", "Ada Lovelace"},
		{"Pat Doe Jr.", "Pat Doe Jr."},
		{" ,;:\"Alice <In> Chains\"'\\ ", "Alice In Chains"},
		{" <alice@example.com> ", "alice@example.com"},
		{"\x00\n<lead>mid\x00\n<dle>tail,\":;", "leadmiddletail"},
		{"keep,interior:punct;and\"quotes'\\slash", "keep,interior:punct;and\"quotes'\\slash"},
		{"  Nikolas \t\r Mid  ", "Nikolas \t\r Mid"},
		{"  <λ@example.com>  ", "λ@example.com"},
	}

	for _, tc := range cases {
		got := repo.SanitizeIdentityField(tc.in)
		if got != tc.want {
			t.Fatalf("SanitizeIdentityField(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSanitizeIdentityFieldRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-identity")

	rapid.Check(t, func(rt *rapid.T) {
		rawBytes := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "raw")
		s := string(rawBytes)
		got := repo.SanitizeIdentityField(s)

		// 1. Idempotence: sanitizing an already-sanitized string is a no-op.
		if twice := repo.SanitizeIdentityField(got); twice != got {
			rt.Fatalf("SanitizeIdentityField not idempotent on %q: first=%q second=%q", s, got, twice)
		}

		// 2. Forbidden delimiter bytes '<', '>', '\n', '\x00' never appear in output.
		if strings.ContainsAny(got, "<>\n\x00") {
			rt.Fatalf("SanitizeIdentityField(%q) = %q retained forbidden delimiter bytes", s, got)
		}

		// 3. Non-empty output never starts or ends with a disallowed edge byte.
		if got != "" {
			if isEdgeTrimmedByteForTest(got[0]) || isEdgeTrimmedByteForTest(got[len(got)-1]) {
				rt.Fatalf("SanitizeIdentityField(%q) = %q retained leading/trailing disallowed edge byte", s, got)
			}
		}
	})
}
