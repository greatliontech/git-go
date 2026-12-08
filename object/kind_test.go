package object

import (
	"errors"
	"fmt"
	"testing"
)

func TestKindValuesAndZeroInvariant(t *testing.T) {
	expectedValid := map[Kind]string{
		KindCommit: "commit",
		KindTree:   "tree",
		KindBlob:   "blob",
		KindTag:    "tag",
	}

	if KindCommit != 1 || KindTree != 2 || KindBlob != 3 || KindTag != 4 {
		t.Fatalf("unexpected Kind numeric constants: commit=%d tree=%d blob=%d tag=%d",
			KindCommit, KindTree, KindBlob, KindTag)
	}

	for v := 0; v <= 255; v++ {
		k := Kind(v)
		wantName, wantValid := expectedValid[k]
		if got := k.Valid(); got != wantValid {
			t.Fatalf("Kind(%d).Valid() = %v, want %v", v, got, wantValid)
		}
		err := ValidateKind(k)
		if wantValid {
			if err != nil {
				t.Fatalf("ValidateKind(%d) = %v, want nil", v, err)
			}
			if got := k.String(); got != wantName {
				t.Fatalf("Kind(%d).String() = %q, want %q", v, got, wantName)
			}
			parsed, parseErr := ParseKind(wantName)
			if parseErr != nil || parsed != k {
				t.Fatalf("ParseKind(%q) = (%v, %v), want (%v, nil)", wantName, parsed, parseErr, k)
			}
		} else {
			if !errors.Is(err, ErrInvalidKind) || errors.Is(err, ErrInvalidID) {
				t.Fatalf("ValidateKind(%d) = %v, want ErrInvalidKind", v, err)
			}
			var kindErr *InvalidKindError
			if !errors.As(err, &kindErr) || kindErr.Kind != k {
				t.Fatalf("ValidateKind(%d) error data = %+v, want Kind=%d", v, kindErr, v)
			}
			wantErrStr := fmt.Sprintf("invalid object kind: %d (unknown)", v)
			if got := kindErr.Error(); got != wantErrStr {
				t.Fatalf("InvalidKindError(%d).Error() = %q, want %q", v, got, wantErrStr)
			}
			if got := k.String(); got != "unknown" {
				t.Fatalf("Kind(%d).String() = %q, want \"unknown\"", v, got)
			}
		}
	}

	var zeroKind Kind
	if zeroKind != KindInvalid || zeroKind == KindBlob || zeroKind.Valid() {
		t.Fatalf("zero Kind = %d (%s), must be invalid zero kind", zeroKind, zeroKind)
	}
	if err := ValidateKind(zeroKind); !errors.Is(err, ErrInvalidKind) {
		t.Fatalf("ValidateKind(zeroKind) = %v, want ErrInvalidKind", err)
	}

	for _, invalidName := range []string{"", "COMMIT", "Tree", "blob ", "ofs-delta", "ref-delta", "unknown"} {
		k, err := ParseKind(invalidName)
		if k != KindInvalid || !errors.Is(err, ErrInvalidKind) {
			t.Fatalf("ParseKind(%q) = (%v, %v), want (KindInvalid, ErrInvalidKind)", invalidName, k, err)
		}
	}
}

func TestModeAndRecordedTime(t *testing.T) {
	modes := []struct {
		m    Mode
		text string
	}{
		{ModeDir, "40000"},
		{ModeRegular, "100644"},
		{ModeExecutable, "100755"},
		{ModeSymlink, "120000"},
		{ModeGitlink, "160000"},
	}
	for _, tc := range modes {
		if !tc.m.Valid() {
			t.Fatalf("%v should be valid", tc.m)
		}
		if got := tc.m.OctalText(); got != tc.text {
			t.Fatalf("%v.OctalText() = %q, want %q", tc.m, got, tc.text)
		}
		if got := tc.m.String(); got != tc.text {
			t.Fatalf("%v.String() = %q, want %q", tc.m, got, tc.text)
		}
	}
	for _, bad := range []Mode{0, 0o100664, 0o100744, 0o777} {
		if bad.Valid() || bad.OctalText() != "" || bad.String() != "unknown" {
			t.Fatalf("Mode(%o) unexpected valid=%v octal=%q str=%q", bad, bad.Valid(), bad.OctalText(), bad.String())
		}
	}

	timeCases := []struct {
		rt   RecordedTime
		want string
	}{
		{RecordedTime{Seconds: 0, OffsetMinutes: 0}, "0 +0000"},
		{RecordedTime{Seconds: 1700000000, OffsetMinutes: 150}, "1700000000 +0230"},
		{RecordedTime{Seconds: -86400, OffsetMinutes: -300}, "-86400 -0500"},
	}
	for _, tc := range timeCases {
		if got := tc.rt.FormatGit(); got != tc.want {
			t.Fatalf("%+v.FormatGit() = %q, want %q", tc.rt, got, tc.want)
		}
	}
}

func FuzzKindZeroAndValues(f *testing.F) {
	for _, raw := range []uint8{0, 1, 2, 3, 4, 5, 6, 7, 128, 255} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw uint8) {
		var zeroKind Kind
		if zeroKind.Valid() || zeroKind == KindBlob || ValidateKind(zeroKind) == nil {
			t.Fatalf("zero Kind treated as valid: %v", zeroKind)
		}

		k := Kind(raw)
		wantValid := raw >= 1 && raw <= 4
		if k.Valid() != wantValid {
			t.Fatalf("Kind(%d).Valid() = %v, want %v", raw, k.Valid(), wantValid)
		}
		err := ValidateKind(k)
		if wantValid && err != nil {
			t.Fatalf("ValidateKind(%d) = %v, want nil", raw, err)
		}
		if !wantValid && !errors.Is(err, ErrInvalidKind) {
			t.Fatalf("ValidateKind(%d) = %v, want ErrInvalidKind", raw, err)
		}
	})
}

func TestModeTargetKindAndParseTreeMode(t *testing.T) {
	targetCases := []struct {
		mode     Mode
		wantKind Kind
		wantOK   bool
	}{
		{ModeDir, KindTree, true},
		{ModeRegular, KindBlob, true},
		{ModeExecutable, KindBlob, true},
		{ModeSymlink, KindBlob, true},
		{ModeDeprecatedGroupWritable, KindBlob, true},
		{ModeGitlink, KindInvalid, false},
		{Mode(0), KindInvalid, false},
	}
	for _, tc := range targetCases {
		k, ok := tc.mode.TargetKind()
		if k != tc.wantKind || ok != tc.wantOK {
			t.Fatalf("%v.TargetKind() = (%v, %v), want (%v, %v)", tc.mode, k, ok, tc.wantKind, tc.wantOK)
		}
	}

	modeCases := []struct {
		raw      string
		wantMode Mode
	}{
		{"40000", ModeDir},
		{"040000", ModeDir},
		{"100644", ModeRegular},
		{"0100644", ModeRegular},
		{"100664", ModeRegular},
		{"0100664", ModeRegular},
		{"100755", ModeExecutable},
		{"120000", ModeSymlink},
		{"160000", ModeGitlink},
	}
	for _, tc := range modeCases {
		m, _, err := parseMode([]byte(tc.raw))
		if err != nil || m != tc.wantMode {
			t.Fatalf("parseMode(%q) = (%v, %v), want (%v, nil)", tc.raw, m, err, tc.wantMode)
		}
	}

	if norm, ok := normalizeMode(ModeDeprecatedGroupWritable); !ok || norm != ModeRegular {
		t.Fatalf("normalizeMode(100664) = (%v, %v), want (ModeRegular, true)", norm, ok)
	}
	if norm, ok := normalizeMode(Mode(0o100600)); ok || norm != 0 {
		t.Fatalf("normalizeMode(100600) = (%v, %v), want (0, false)", norm, ok)
	}

	badModes := []string{
		"",
		"0",
		"100600",
		"100744",
		"40000 ",
		"100648",
		"10064a",
		"777777",
		"1000000",
		"7777777",
		"40000100644",
	}
	for _, raw := range badModes {
		m, _, err := parseMode([]byte(raw))
		if !errors.Is(err, ErrMalformedObject) || m != 0 {
			t.Fatalf("parseMode(%q) = (%v, %v), want (0, ErrMalformedObject)", raw, m, err)
		}
		assertMalformedObject(t, err, "mode", 0)
	}
}
