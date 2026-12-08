package repo_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestEOLTypesAndDefaults(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-like-git-options",
		"REQ-content-filter-like-git-safety",
		"REQ-content-filter-roundtrip-option",
	)

	for _, tc := range []struct {
		s     repo.SafeCRLFSetting
		valid bool
		str   string
	}{
		{repo.SafeCRLFFalse, true, "false"},
		{repo.SafeCRLFWarn, true, "warn"},
		{repo.SafeCRLFTrue, true, "true"},
		{repo.SafeCRLFSetting(99), false, "SafeCRLFSetting(99)"},
	} {
		if tc.s.Valid() != tc.valid || tc.s.String() != tc.str {
			t.Fatalf("SafeCRLFSetting(%d) = (valid=%v, str=%q), want (%v, %q)", uint8(tc.s), tc.s.Valid(), tc.s.String(), tc.valid, tc.str)
		}
	}

	for _, tc := range []struct {
		sc    repo.SafetyContext
		valid bool
		str   string
	}{
		{repo.SafetyContextReadOnly, true, "read-only"},
		{repo.SafetyContextDiff, true, "diff"},
		{repo.SafetyContextWrite, true, "write"},
		{repo.SafetyContext(77), false, "SafetyContext(77)"},
	} {
		if tc.sc.Valid() != tc.valid || tc.sc.String() != tc.str {
			t.Fatalf("SafetyContext(%d) = (valid=%v, str=%q), want (%v, %q)", uint8(tc.sc), tc.sc.Valid(), tc.sc.String(), tc.valid, tc.str)
		}
	}

	def := repo.DefaultEOLConfig()
	if def.AutoCRLF != filter.AutoCRLFFalse ||
		def.EOL != filter.EOLNative ||
		def.SafeCRLF != repo.SafeCRLFWarn ||
		def.CheckRoundTrip != "SHIFT-JIS" ||
		def.IgnoreCase {
		t.Fatalf("DefaultEOLConfig() = %+v", def)
	}

	nilCfg, err := repo.TranslateEOLConfig(nil)
	if err != nil || nilCfg != def {
		t.Fatalf("TranslateEOLConfig(nil) = (%+v, %v), want (%+v, nil)", nilCfg, err, def)
	}
}

func TestTranslateEOLConfigAndSafetyMatrix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-like-git-options",
		"REQ-content-filter-like-git-safety",
		"REQ-content-filter-like-git-invalid-eol",
		"REQ-content-filter-roundtrip-option",
	)

	// Case-insensitive valid settings and last-wins scope precedence.
	view := mustMultiScopeView(t,
		struct {
			scope config.Scope
			name  string
			raw   string
		}{
			scope: config.ScopeGlobal,
			name:  "global.cfg",
			raw: `
[core]
	autocrlf = true
	eol = crlf
	safecrlf = false
	checkRoundtripEncoding = UTF-16
	ignoreCase = false
`,
		},
		struct {
			scope config.Scope
			name  string
			raw   string
		}{
			scope: config.ScopeLocal,
			name:  "local.cfg",
			raw: `
[core]
	autocrlf = InPuT
	eol = LF
	safecrlf = WaRn
	checkRoundtripEncoding = UTF-16BE, SHIFT-JIS
	ignoreCase = true
`,
		},
	)
	got, err := repo.TranslateEOLConfig(view)
	if err != nil {
		t.Fatalf("TranslateEOLConfig: %v", err)
	}
	want := repo.EOLConfig{
		AutoCRLF:       filter.AutoCRLFInput,
		EOL:            filter.EOLLF,
		SafeCRLF:       repo.SafeCRLFWarn,
		CheckRoundTrip: "UTF-16BE, SHIFT-JIS",
		IgnoreCase:     true,
	}
	if got != want {
		t.Fatalf("TranslateEOLConfig = %+v, want %+v", got, want)
	}

	// Unrecognised core.eol values select EOLNative rather than failing.
	for _, rawEOL := range []string{"crlf", "lf", "native", "bogus", "", "auto"} {
		v := mustParseINIView(t, config.ScopeLocal, "eol.cfg", "[core]\n\teol = "+rawEOL+"\n")
		c, tErr := repo.TranslateEOLConfig(v)
		if tErr != nil {
			t.Fatalf("TranslateEOLConfig(eol=%q) unexpected error: %v", rawEOL, tErr)
		}
		var wantEOL filter.EOLStyle
		switch strings.ToLower(rawEOL) {
		case "lf":
			wantEOL = filter.EOLLF
		case "crlf":
			wantEOL = filter.EOLCRLF
		default:
			wantEOL = filter.EOLNative
		}
		if c.EOL != wantEOL {
			t.Fatalf("TranslateEOLConfig(eol=%q).EOL = %v, want %v", rawEOL, c.EOL, wantEOL)
		}
	}

	// Invalid boolean/non-bool values fail with config.ErrInvalidConfig.
	for _, badINI := range []string{
		"[core]\n\tautocrlf = maybe\n",
		"[core]\n\teol\n",
		"[core]\n\tsafecrlf = sometimes\n",
		"[core]\n\tcheckRoundtripEncoding\n",
		"[core]\n\tignoreCase = notabool\n",
	} {
		v := mustParseINIView(t, config.ScopeLocal, "bad.cfg", badINI)
		if _, bErr := repo.TranslateEOLConfig(v); !errors.Is(bErr, config.ErrInvalidConfig) {
			t.Fatalf("TranslateEOLConfig(%q) err = %v, want ErrInvalidConfig", badINI, bErr)
		}
	}

	// Exhaustive SafetyModeFor / EOLOptionsFor matrix across all SafeCRLFSetting x SafetyContext x renormalize.
	type safetyKey struct {
		safe  repo.SafeCRLFSetting
		op    repo.SafetyContext
		renrm bool
	}
	expected := map[safetyKey]filter.SafetyMode{
		{repo.SafeCRLFFalse, repo.SafetyContextReadOnly, false}: filter.SafetyOff,
		{repo.SafeCRLFFalse, repo.SafetyContextDiff, false}:     filter.SafetyOff,
		{repo.SafeCRLFFalse, repo.SafetyContextWrite, false}:    filter.SafetyOff,
		{repo.SafeCRLFWarn, repo.SafetyContextReadOnly, false}:  filter.SafetyOff,
		{repo.SafeCRLFWarn, repo.SafetyContextDiff, false}:      filter.SafetyReport,
		{repo.SafeCRLFWarn, repo.SafetyContextWrite, false}:     filter.SafetyReport,
		{repo.SafeCRLFTrue, repo.SafetyContextReadOnly, false}:  filter.SafetyOff,
		{repo.SafeCRLFTrue, repo.SafetyContextDiff, false}:      filter.SafetyReport,
		{repo.SafeCRLFTrue, repo.SafetyContextWrite, false}:     filter.SafetyReject,
	}
	for _, safe := range []repo.SafeCRLFSetting{repo.SafeCRLFFalse, repo.SafeCRLFWarn, repo.SafeCRLFTrue} {
		for _, op := range []repo.SafetyContext{repo.SafetyContextReadOnly, repo.SafetyContextDiff, repo.SafetyContextWrite} {
			c := repo.EOLConfig{
				AutoCRLF: filter.AutoCRLFTrue,
				EOL:      filter.EOLNative,
				SafeCRLF: safe,
			}
			wantNoRenorm := expected[safetyKey{safe, op, false}]
			if gotMode := c.SafetyModeFor(op, false); gotMode != wantNoRenorm {
				t.Fatalf("SafetyModeFor(%v, %v, renorm=false) = %v, want %v", safe, op, gotMode, wantNoRenorm)
			}
			if gotRenorm := c.SafetyModeFor(op, true); gotRenorm != filter.SafetyOff {
				t.Fatalf("SafetyModeFor(%v, %v, renorm=true) = %v, want SafetyOff", safe, op, gotRenorm)
			}
			eolOpts := c.EOLOptionsFor(op, filter.EOLLF, false)
			if eolOpts.AutoCRLF != filter.AutoCRLFTrue ||
				eolOpts.Output != filter.EOLNative ||
				eolOpts.Native != filter.EOLLF ||
				eolOpts.Safety != wantNoRenorm {
				t.Fatalf("EOLOptionsFor(%v, %v) = %+v", safe, op, eolOpts)
			}
		}
	}
}

func TestMatchRoundTripEncodingAndProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-content-filter-roundtrip-option")

	cases := []struct {
		list  string
		codec string
		want  bool
	}{
		{"SHIFT-JIS", "shift-jis", true},
		{"SHIFT-JIS", "SHIFT_JIS", false},
		{"SHIFT-JIS", "", false},
		{"", "SHIFT-JIS", false},
		{"UTF-16, ASCII, CP1125", "utf-16", true},
		{"UTF-16, ASCII, CP1125", "ascii", true},
		{"UTF-16, ASCII, CP1125", "cp1125", true},
		{"UTF-16\t \r\nSHIFT-JIS", "shift-jis", true},
		// C-locale Git whitespace excludes \v (0x0b) and \f (0x0c).
		{"UTF-16\vSHIFT-JIS", "UTF-16", false},
		{"UTF-16\vSHIFT-JIS", "SHIFT-JIS", false},
		{"UTF-16\fSHIFT-JIS", "UTF-16", false},
		{"UTF-16\fSHIFT-JIS", "SHIFT-JIS", false},
		// First substring match governs: if the first occurrence lacks a valid
		// boundary, later standalone occurrences do not override it.
		{"X-UTF-16, UTF-16", "UTF-16", false},
		{"UTF-16LE, UTF-16", "UTF-16", false},
		{"UTF-16;SHIFT-JIS", "UTF-16", false},
	}
	for _, tc := range cases {
		if got := repo.MatchRoundTripEncoding(tc.list, tc.codec); got != tc.want {
			t.Fatalf("MatchRoundTripEncoding(%q, %q) = %v, want %v", tc.list, tc.codec, got, tc.want)
		}
		checker := (repo.EOLConfig{CheckRoundTrip: tc.list}).RoundTripChecker()
		if got := checker.CheckRoundTrip(tc.codec); got != tc.want {
			t.Fatalf("RoundTripChecker(%q).CheckRoundTrip(%q) = %v, want %v", tc.list, tc.codec, got, tc.want)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		list := rapid.StringOf(rapid.SampledFrom([]rune{'u', 'U', 't', 'T', 'f', 'F', '-', '1', '6', '8', ',', ' ', '\t', '\n', '\v', '\f', 'x', ';'})).Draw(rt, "list")
		codec := rapid.SampledFrom([]string{"", "utf-8", "UTF-16", "utf", "16"}).Draw(rt, "codec")

		want := referenceRoundTripMatch(list, codec)
		if got := repo.MatchRoundTripEncoding(list, codec); got != want {
			rt.Fatalf("MatchRoundTripEncoding(%q, %q) = %v, want %v", list, codec, got, want)
		}
	})
}

func referenceRoundTripMatch(list, codec string) bool {
	if codec == "" {
		return false
	}
	idx := strings.Index(strings.ToLower(list), strings.ToLower(codec))
	if idx < 0 {
		return false
	}
	isSep := func(b byte) bool {
		return b == ',' || b == ' ' || b == '\t' || b == '\n' || b == '\r'
	}
	if idx > 0 && !isSep(list[idx-1]) {
		return false
	}
	end := idx + len(codec)
	if end < len(list) && !isSep(list[end]) {
		return false
	}
	return true
}
