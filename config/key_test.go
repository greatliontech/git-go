package config_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestKeyAndSectionConstructionAndParsing(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-key-value",
		"REQ-config-key",
		"REQ-config-key-case",
		"REQ-config-section-input",
	)

	// Direct construction with dots in subsection without dotted-key parsing.
	k, err := config.NewKey("Remote", "https://example.com:8443/a.b", "URL")
	if err != nil {
		t.Fatalf("NewKey failed: %v", err)
	}
	if k.Section() != "remote" || k.Subsection() != "https://example.com:8443/a.b" || !k.HasSubsection() || k.Name() != "url" {
		t.Fatalf("unexpected Key components: %+v", k)
	}
	if got := k.String(); got != "remote.https://example.com:8443/a.b.url" {
		t.Fatalf("k.String() = %q", got)
	}

	// ParseKey round-trip on multi-dot subsection.
	parsed, err := config.ParseKey("Remote.https://example.com:8443/a.b.URL")
	if err != nil {
		t.Fatalf("ParseKey failed: %v", err)
	}
	if parsed != k || !parsed.Equal(k) {
		t.Fatalf("ParseKey(%q) = %+v, want %+v", k.String(), parsed, k)
	}

	// Empty subsection ("section..name") vs no subsection ("section.name").
	emptySub, err := config.ParseKey("Section..VarName")
	if err != nil {
		t.Fatalf("ParseKey(Section..VarName): %v", err)
	}
	if !emptySub.HasSubsection() || emptySub.Subsection() != "" || emptySub.String() != "section..varname" {
		t.Fatalf("unexpected emptySub: %+v (%q)", emptySub, emptySub.String())
	}
	directEmptySub, err := config.NewKeyWithEmptySubsection("SECTION", "VARNAME")
	if err != nil {
		t.Fatalf("NewKeyWithEmptySubsection: %v", err)
	}
	if directEmptySub != emptySub {
		t.Fatalf("directEmptySub = %+v, want %+v", directEmptySub, emptySub)
	}
	noSub := config.MustParseKey("section.varname")
	if noSub.HasSubsection() || noSub.Equal(emptySub) {
		t.Fatalf("noSub (%+v) must not equal emptySub (%+v)", noSub, emptySub)
	}

	// Subsection case sensitivity vs section/name case folding.
	kSubUpper := config.MustParseKey("branch.Main.remote")
	kSubLower := config.MustParseKey("BRANCH.main.REMOTE")
	kSubSame := config.MustParseKey("BRANCH.Main.REMOTE")
	if kSubUpper.Equal(kSubLower) {
		t.Fatal("subsection comparison must be case-sensitive")
	}
	if !kSubUpper.Equal(kSubSame) || kSubUpper != kSubSame {
		t.Fatal("section and variable name comparison must fold ASCII case")
	}

	// SectionKey parsing and construction.
	sec1, err := config.ParseSection("Branch.Main")
	if err != nil {
		t.Fatalf("ParseSection: %v", err)
	}
	if sec1.Section() != "branch" || sec1.Subsection() != "Main" || !sec1.HasSubsection() || sec1.String() != "branch.Main" {
		t.Fatalf("unexpected sec1: %+v", sec1)
	}
	if sec1 != kSubUpper.SectionKey() || !sec1.Equal(kSubUpper.SectionKey()) {
		t.Fatalf("SectionKey mismatch: %+v vs %+v", sec1, kSubUpper.SectionKey())
	}
	secEmptySub, err := config.NewSectionWithEmptySubsection("Branch")
	if err != nil {
		t.Fatalf("NewSectionWithEmptySubsection: %v", err)
	}
	secParsedEmptySub, err := config.ParseSection("branch.")
	if err != nil {
		t.Fatalf("ParseSection(branch.): %v", err)
	}
	if secEmptySub != secParsedEmptySub || secEmptySub.String() != "branch." {
		t.Fatalf("unexpected empty-subsection SectionKey: %+v vs %+v", secEmptySub, secParsedEmptySub)
	}
	secPlain, err := config.ParseSection("Branch")
	if err != nil {
		t.Fatalf("ParseSection(Branch): %v", err)
	}
	if secPlain.HasSubsection() || secPlain.Equal(secEmptySub) || secPlain.String() != "branch" {
		t.Fatalf("unexpected plain SectionKey: %+v", secPlain)
	}

	// Invalid keys.
	invalidKeys := []string{
		"",
		"nodot",
		".var",
		"sec.",
		"sec..1leadingdigit",
		"sec.1leadingdigit",
		"sec_underscore.var",
		"sec.var_underscore",
		"sec.sub\nline.var",
		"sec.sub\x00nul.var",
		"sec..var!",
	}
	for _, bad := range invalidKeys {
		if _, err := config.ParseKey(bad); !errors.Is(err, config.ErrInvalidKey) {
			t.Fatalf("ParseKey(%q) = %v, want ErrInvalidKey", bad, err)
		}
	}
	if _, err := config.NewKey("bad_sec", "", "var"); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("NewKey(bad_sec) = %v, want ErrInvalidKey", err)
	}
	if _, err := config.NewKey("sec", "bad\nsub", "var"); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("NewKey(bad\\nsub) = %v, want ErrInvalidKey", err)
	}
	if _, err := config.NewKey("sec", "", "1bad"); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("NewKey(1bad) = %v, want ErrInvalidKey", err)
	}

	// Invalid sections.
	invalidSections := []string{
		"",
		".sub",
		"bad_sec",
		"sec.sub\nnewline",
		"sec.sub\x00nul",
	}
	for _, bad := range invalidSections {
		if _, err := config.ParseSection(bad); !errors.Is(err, config.ErrInvalidKey) {
			t.Fatalf("ParseSection(%q) = %v, want ErrInvalidKey", bad, err)
		}
	}

	// Zero checks and Validate.
	var zeroKey config.Key
	if !zeroKey.IsZero() {
		t.Fatal("zero Key must report IsZero")
	}
	if _, err := zeroKey.Validate(); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("zeroKey.Validate() = %v, want ErrInvalidKey", err)
	}
	var zeroSec config.SectionKey
	if !zeroSec.IsZero() {
		t.Fatal("zero SectionKey must report IsZero")
	}
	if _, err := zeroSec.Validate(); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("zeroSec.Validate() = %v, want ErrInvalidKey", err)
	}
}

func TestKeyRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-key-value",
		"REQ-config-key",
		"REQ-config-key-case",
		"REQ-config-section-input",
	)

	secGen := rapid.StringMatching(`[A-Za-z0-9-]{1,12}`)
	varGen := rapid.StringMatching(`[A-Za-z][A-Za-z0-9-]{0,12}`)
	subGen := rapid.SliceOfN(rapid.ByteRange(1, 255).Filter(func(b byte) bool {
		return b != '\n'
	}), 0, 16)

	rapid.Check(t, func(rt *rapid.T) {
		sec := secGen.Draw(rt, "sec")
		subBytes := subGen.Draw(rt, "sub")
		sub := string(subBytes)
		name := varGen.Draw(rt, "name")

		k, err := config.NewKey(sec, sub, name)
		if err != nil {
			rt.Fatalf("NewKey(%q, %q, %q) failed: %v", sec, sub, name, err)
		}
		reparsed, err := config.ParseKey(k.String())
		if err != nil {
			rt.Fatalf("ParseKey(%q) failed: %v", k.String(), err)
		}
		if reparsed != k || !reparsed.Equal(k) {
			rt.Fatalf("round-trip mismatch: %+v vs %+v", k, reparsed)
		}

		// Flipping ASCII case in section and variable name must produce an identical Key.
		upperKey, err := config.NewKey(flipASCIICase(sec), sub, flipASCIICase(name))
		if err != nil {
			rt.Fatalf("NewKey flipped case failed: %v", err)
		}
		if upperKey != k || !upperKey.Equal(k) {
			rt.Fatalf("case-folded Key mismatch: %+v vs %+v", upperKey, k)
		}
	})
}

func flipASCIICase(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z':
			b[i] = c - ('a' - 'A')
		case c >= 'A' && c <= 'Z':
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func TestIsProtectedKeyAndLexicalCanonicalization(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-protected",
		"REQ-config-ssh",
		"REQ-config-key",
		"REQ-config-key-case",
	)

	// Exhaustive 256-byte check for IsASCIILetter and IsKeyChar.
	for i := range 256 {
		b := byte(i)
		wantLetter := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		wantDigit := b >= '0' && b <= '9'
		wantKeyChar := wantLetter || wantDigit || b == '-'
		if got := config.IsASCIILetter(b); got != wantLetter {
			t.Fatalf("IsASCIILetter(0x%02x) = %v, want %v", b, got, wantLetter)
		}
		if got := config.IsKeyChar(b); got != wantKeyChar {
			t.Fatalf("IsKeyChar(0x%02x) = %v, want %v", b, got, wantKeyChar)
		}
	}

	// CanonicalizeSectionName: allows leading digit or '-', folds ASCII case, rejects empty/dots/underscores/non-ASCII.
	validSecs := []struct {
		in   string
		want string
	}{
		{"core", "core"},
		{"Core", "core"},
		{"UPLOAD-PACK", "upload-pack"},
		{"123-sec", "123-sec"},
		{"-dash", "-dash"},
	}
	for _, tc := range validSecs {
		got, ok := config.CanonicalizeSectionName(tc.in)
		if !ok || got != tc.want {
			t.Fatalf("CanonicalizeSectionName(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
	}
	for _, bad := range []string{"", "a.b", "a_b", "sec\x00", "sec\n", "s\xc3\xa9c"} {
		if got, ok := config.CanonicalizeSectionName(bad); ok {
			t.Fatalf("CanonicalizeSectionName(%q) = (%q, true), want false", bad, got)
		}
	}

	// CanonicalizeVariableName: requires leading ASCII letter, folds ASCII case.
	validVars := []struct {
		in   string
		want string
	}{
		{"bare", "bare"},
		{"BareRepository", "barerepository"},
		{"pack-objects-hook2", "pack-objects-hook2"},
		{"A", "a"},
	}
	for _, tc := range validVars {
		got, ok := config.CanonicalizeVariableName(tc.in)
		if !ok || got != tc.want {
			t.Fatalf("CanonicalizeVariableName(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
	}
	for _, bad := range []string{"", "1var", "-var", "a_b", "a.b", "var\x00", "v\xc3\xa9r"} {
		if got, ok := config.CanonicalizeVariableName(bad); ok {
			t.Fatalf("CanonicalizeVariableName(%q) = (%q, true), want false", bad, got)
		}
	}

	// IsProtectedKey: exact four settings without subsections; core.sshCommand and subsections are false.
	protectedKeys := []string{
		"safe.directory",
		"SAFE.Directory",
		"safe.bareRepository",
		"Safe.BAREREPOSITORY",
		"uploadpack.packObjectsHook",
		"UploadPack.PackObjectsHook",
		"init.templateDir",
		"INIT.templatedir",
	}
	for _, kStr := range protectedKeys {
		if !config.IsProtectedKey(config.MustParseKey(kStr)) {
			t.Errorf("IsProtectedKey(%q) = false, want true", kStr)
		}
	}
	unprotectedKeys := []config.Key{
		{},
		config.MustParseKey("safe.other"),
		config.MustParseKey("safe.sub.directory"),
		config.MustParseKey("safe..directory"),
		config.MustParseKey("safe..bareRepository"),
		config.MustParseKey("uploadpack.origin.packObjectsHook"),
		config.MustParseKey("init.sub.templateDir"),
		config.MustParseKey("core.sshCommand"),
		config.MustParseKey("core.bare"),
	}
	for _, k := range unprotectedKeys {
		if config.IsProtectedKey(k) {
			t.Errorf("IsProtectedKey(%q) = true, want false", k.String())
		}
	}
}

func TestIsProtectedKeyAndCanonicalizationRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-protected",
		"REQ-config-ssh",
		"REQ-config-key",
		"REQ-config-key-case",
	)

	rawGen := rapid.SliceOfN(rapid.Byte(), 0, 20)
	rapid.Check(t, func(rt *rapid.T) {
		raw := string(rawGen.Draw(rt, "raw"))
		canonSec, secOK := config.CanonicalizeSectionName(raw)
		_, newSecErr := config.NewSection(raw, "")
		if secOK != (newSecErr == nil) {
			rt.Fatalf("CanonicalizeSectionName(%q) ok=%v disagrees with NewSection err=%v", raw, secOK, newSecErr)
		}
		if secOK {
			again, ok2 := config.CanonicalizeSectionName(canonSec)
			if !ok2 || again != canonSec {
				rt.Fatalf("CanonicalizeSectionName not idempotent on %q -> %q", raw, canonSec)
			}
		}

		canonVar, varOK := config.CanonicalizeVariableName(raw)
		_, newKeyErr := config.NewKey("core", "", raw)
		if varOK != (newKeyErr == nil) {
			rt.Fatalf("CanonicalizeVariableName(%q) ok=%v disagrees with NewKey err=%v", raw, varOK, newKeyErr)
		}
		if varOK {
			again, ok2 := config.CanonicalizeVariableName(canonVar)
			if !ok2 || again != canonVar {
				rt.Fatalf("CanonicalizeVariableName not idempotent on %q -> %q", raw, canonVar)
			}
		}
	})

	secSample := rapid.SampledFrom([]string{"safe", "uploadpack", "init", "core", "remote"})
	nameSample := rapid.SampledFrom([]string{"directory", "bareRepository", "packObjectsHook", "templateDir", "sshCommand", "other"})
	rapid.Check(t, func(rt *rapid.T) {
		sec := secSample.Draw(rt, "sec")
		name := nameSample.Draw(rt, "name")
		if rapid.Bool().Draw(rt, "flipCase") {
			sec = flipASCIICase(sec)
			name = flipASCIICase(name)
		}
		hasSub := rapid.Bool().Draw(rt, "hasSub")
		var k config.Key
		var err error
		if hasSub {
			if rapid.Bool().Draw(rt, "emptySub") {
				k, err = config.NewKeyWithEmptySubsection(sec, name)
			} else {
				k, err = config.NewKey(sec, "sub", name)
			}
		} else {
			k, err = config.NewKey(sec, "", name)
		}
		if err != nil {
			rt.Fatalf("NewKey: %v", err)
		}
		got := config.IsProtectedKey(k)
		canon := k.String()
		want := !hasSub && (canon == "safe.directory" ||
			canon == "safe.barerepository" ||
			canon == "uploadpack.packobjectshook" ||
			canon == "init.templatedir")
		if got != want {
			rt.Fatalf("IsProtectedKey(%q, hasSub=%v) = %v, want %v", canon, hasSub, got, want)
		}
	})
}
