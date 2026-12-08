package filter_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestEOLEnumsAndValidateOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-content-filter-options")

	if def := filter.DefaultEOLOptions(); def.AutoCRLF != filter.AutoCRLFFalse || def.Output != filter.EOLLF || def.Safety != filter.SafetyOff {
		t.Fatalf("DefaultEOLOptions() = %+v", def)
	}

	if filter.EOLUnset.Valid() {
		t.Fatal("EOLUnset.Valid() must be false")
	}
	for _, s := range []filter.EOLStyle{filter.EOLLF, filter.EOLCRLF, filter.EOLNative} {
		if !s.Valid() {
			t.Fatalf("expected %v (%q) to be Valid()", s, s.String())
		}
	}
	if filter.EOLStyle(99).Valid() || filter.EOLStyle(99).String() == "" {
		t.Fatal("out-of-domain EOLStyle should be invalid")
	}

	for _, m := range []filter.AutoCRLFMode{filter.AutoCRLFFalse, filter.AutoCRLFTrue, filter.AutoCRLFInput} {
		if !m.Valid() || m.String() == "" {
			t.Fatalf("expected AutoCRLFMode %v to be valid", m)
		}
	}
	if filter.AutoCRLFMode(9).Valid() {
		t.Fatal("AutoCRLFMode(9) must be invalid")
	}

	for _, sm := range []filter.SafetyMode{filter.SafetyOff, filter.SafetyReport, filter.SafetyReject} {
		if !sm.Valid() || sm.String() == "" {
			t.Fatalf("expected SafetyMode %v to be valid", sm)
		}
	}
	if filter.SafetyMode(9).Valid() {
		t.Fatal("SafetyMode(9) must be invalid")
	}

	for _, tm := range []filter.TextMode{filter.TextUnresolved, filter.TextDisabled, filter.TextForced, filter.TextAuto} {
		if !tm.Valid() || tm.String() == "" {
			t.Fatalf("expected TextMode %v to be valid", tm)
		}
	}
	if filter.TextMode(9).Valid() {
		t.Fatal("TextMode(9) must be invalid")
	}

	for _, lk := range []filter.LossKind{filter.LossNone, filter.LossCRLF, filter.LossLoneLF} {
		if !lk.Valid() || lk.String() == "" {
			t.Fatalf("expected LossKind %v to be valid", lk)
		}
	}
	if filter.LossKind(9).Valid() {
		t.Fatal("LossKind(9) must be invalid")
	}

	// Zero EOLOptions defaults Output to EOLLF.
	resolved, err := filter.ValidateEOLOptions(filter.EOLOptions{}, "a.txt", worktree.FilterClean)
	if err != nil || resolved != filter.EOLLF {
		t.Fatalf("ValidateEOLOptions(zero) = (%v, %v), want (EOLLF, nil)", resolved, err)
	}

	// Native output resolves Native when Native is EOLLF or EOLCRLF.
	for _, nat := range []filter.EOLStyle{filter.EOLLF, filter.EOLCRLF} {
		got, err := filter.ValidateEOLOptions(filter.EOLOptions{Output: filter.EOLNative, Native: nat}, "a.txt", worktree.FilterSmudge)
		if err != nil || got != nat {
			t.Fatalf("ValidateEOLOptions(native=%v) = (%v, %v), want (%v, nil)", nat, got, err, nat)
		}
	}

	// Invalid option cases.
	badCases := []struct {
		name       string
		opts       filter.EOLOptions
		wantOption string
	}{
		{
			name:       "invalid AutoCRLF",
			opts:       filter.EOLOptions{AutoCRLF: filter.AutoCRLFMode(7)},
			wantOption: "AutoCRLF",
		},
		{
			name:       "invalid Output",
			opts:       filter.EOLOptions{Output: filter.EOLStyle(7)},
			wantOption: "Output",
		},
		{
			name:       "Native set to EOLNative",
			opts:       filter.EOLOptions{Output: filter.EOLNative, Native: filter.EOLNative},
			wantOption: "Native",
		},
		{
			name:       "Native unset when Output is EOLNative",
			opts:       filter.EOLOptions{Output: filter.EOLNative, Native: filter.EOLUnset},
			wantOption: "Native",
		},
		{
			name:       "invalid Native even when Output is EOLLF",
			opts:       filter.EOLOptions{Output: filter.EOLLF, Native: filter.EOLStyle(9)},
			wantOption: "Native",
		},
		{
			name:       "invalid Safety",
			opts:       filter.EOLOptions{Safety: filter.SafetyMode(9)},
			wantOption: "Safety",
		},
	}
	for _, tc := range badCases {
		_, err := filter.ValidateEOLOptions(tc.opts, "sub/file.txt", worktree.FilterClean)
		if !errors.Is(err, filter.ErrInvalidOptions) {
			t.Fatalf("%s: got %v, want ErrInvalidOptions", tc.name, err)
		}
		var invErr *filter.InvalidOptionsError
		if !errors.As(err, &invErr) || invErr.Option != tc.wantOption || invErr.Path != "sub/file.txt" {
			t.Fatalf("%s: InvalidOptionsError = %+v, want Option=%q", tc.name, invErr, tc.wantOption)
		}
	}
}

func TestSelectEOLPrecedenceMatrix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-text-selection",
		"REQ-content-filter-legacy-crlf",
		"REQ-content-filter-eol-selection",
		"REQ-content-filter-eol-other",
		"REQ-content-filter-autocrlf",
		"REQ-content-filter-output-default",
	)

	unspec := attr.UnspecifiedState()
	set := attr.SetState()
	unset := attr.UnsetState()

	cases := []struct {
		name     string
		text     attr.State
		crlf     attr.State
		eol      attr.State
		opts     filter.EOLOptions
		wantMode filter.TextMode
		wantOut  filter.EOLStyle
	}{
		{
			name:     "all unspecified autocrlf=false output=crlf stays disabled",
			text:     unspec,
			crlf:     unspec,
			eol:      unspec,
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFFalse, Output: filter.EOLCRLF},
			wantMode: filter.TextDisabled,
			wantOut:  filter.EOLUnset,
		},
		{
			name:     "all unspecified autocrlf=true becomes auto crlf",
			text:     unspec,
			crlf:     unspec,
			eol:      unspec,
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFTrue, Output: filter.EOLLF},
			wantMode: filter.TextAuto,
			wantOut:  filter.EOLCRLF,
		},
		{
			name:     "all unspecified autocrlf=input becomes auto lf",
			text:     unspec,
			crlf:     unspec,
			eol:      unspec,
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFInput, Output: filter.EOLCRLF},
			wantMode: filter.TextAuto,
			wantOut:  filter.EOLLF,
		},
		{
			name:     "-text defeats eol=crlf and crlf=set and autocrlf=true",
			text:     unset,
			crlf:     set,
			eol:      attr.ValueState("crlf"),
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFTrue, Output: filter.EOLCRLF},
			wantMode: filter.TextDisabled,
			wantOut:  filter.EOLUnset,
		},
		{
			name:     "unknown text value falls back to -crlf which defeats eol=crlf",
			text:     attr.ValueState("custom"),
			crlf:     unset,
			eol:      attr.ValueState("crlf"),
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFTrue},
			wantMode: filter.TextDisabled,
			wantOut:  filter.EOLUnset,
		},
		{
			name:     "crlf=auto fallback with eol=crlf preserves auto mode",
			text:     unspec,
			crlf:     attr.ValueState("auto"),
			eol:      attr.ValueState("crlf"),
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFFalse, Output: filter.EOLLF},
			wantMode: filter.TextAuto,
			wantOut:  filter.EOLCRLF,
		},
		{
			name:     "text=auto with eol=lf preserves auto mode even under autocrlf=true",
			text:     attr.ValueState("auto"),
			crlf:     set,
			eol:      attr.ValueState("lf"),
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFTrue, Output: filter.EOLCRLF},
			wantMode: filter.TextAuto,
			wantOut:  filter.EOLLF,
		},
		{
			name:     "text=input defaults to forced lf even under autocrlf=true",
			text:     attr.ValueState("input"),
			crlf:     unspec,
			eol:      unspec,
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFTrue, Output: filter.EOLCRLF},
			wantMode: filter.TextForced,
			wantOut:  filter.EOLLF,
		},
		{
			name:     "text=input overridden by eol=crlf becomes forced crlf",
			text:     attr.ValueState("input"),
			crlf:     unspec,
			eol:      attr.ValueState("crlf"),
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFFalse, Output: filter.EOLLF},
			wantMode: filter.TextForced,
			wantOut:  filter.EOLCRLF,
		},
		{
			name:     "eol=crlf alone activates forced crlf",
			text:     unspec,
			crlf:     unspec,
			eol:      attr.ValueState("crlf"),
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFFalse, Output: filter.EOLLF},
			wantMode: filter.TextForced,
			wantOut:  filter.EOLCRLF,
		},
		{
			name:     "text set with autocrlf=true uses crlf",
			text:     set,
			crlf:     unspec,
			eol:      unspec,
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFTrue, Output: filter.EOLLF},
			wantMode: filter.TextForced,
			wantOut:  filter.EOLCRLF,
		},
		{
			name:     "text set with autocrlf=input uses lf despite Output=crlf",
			text:     set,
			crlf:     unspec,
			eol:      unspec,
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFInput, Output: filter.EOLCRLF},
			wantMode: filter.TextForced,
			wantOut:  filter.EOLLF,
		},
		{
			name:     "text set with autocrlf=false uses resolved native output",
			text:     set,
			crlf:     unspec,
			eol:      attr.ValueState("native"),
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFFalse, Output: filter.EOLNative, Native: filter.EOLCRLF},
			wantMode: filter.TextForced,
			wantOut:  filter.EOLCRLF,
		},
		{
			name:     "unrecognized eol states leave selection unchanged",
			text:     attr.ValueState("auto"),
			crlf:     unspec,
			eol:      set,
			opts:     filter.EOLOptions{AutoCRLF: filter.AutoCRLFFalse, Output: filter.EOLCRLF},
			wantMode: filter.TextAuto,
			wantOut:  filter.EOLCRLF,
		},
	}

	for _, tc := range cases {
		got, err := filter.SelectEOL(tc.text, tc.crlf, tc.eol, tc.opts, "file.txt", worktree.FilterClean)
		if err != nil {
			t.Fatalf("%s: SelectEOL error: %v", tc.name, err)
		}
		if got.Text != tc.wantMode || got.Output != tc.wantOut {
			t.Fatalf("%s: got (%v, %v), want (%v, %v)", tc.name, got.Text, got.Output, tc.wantMode, tc.wantOut)
		}
	}
}

func TestScanTextStatsAndBinaryClassification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-statistics",
		"REQ-content-filter-binary",
	)

	// Empty data is non-binary with all zero counts.
	empty := filter.ScanTextStats(nil)
	if empty != (filter.TextStats{}) || empty.IsBinary() {
		t.Fatalf("empty stats = %+v, binary=%v", empty, empty.IsBinary())
	}

	// BS, HT, ESC, FF count as printable; CR/LF count only as line endings;
	// trailing 0x1a (SUB) is subtracted from NonPrintable, while an earlier 0x1a stays NonPrintable.
	sample := []byte{'a', '\b', '\t', 0x1b, '\f', '\r', '\n', '\n', '\r', 0x7f, 0x01, 0x1a, 'z', 0x1a}
	st := filter.ScanTextStats(sample)
	// Printable: 'a', '\b', '\t', 0x1b, '\f', 'z' = 6
	// CRLF: 1, LoneLF: 1, LoneCR: 1
	// NonPrintable before SUB adjustment: 0x7f, 0x01, first 0x1a, trailing 0x1a = 4 -> minus 1 = 3
	want := filter.TextStats{
		CRLF:         1,
		LoneCR:       1,
		LoneLF:       1,
		NUL:          0,
		Printable:    6,
		NonPrintable: 3,
	}
	if st != want {
		t.Fatalf("ScanTextStats = %+v, want %+v", st, want)
	}
	if !st.IsBinary() {
		t.Fatal("LoneCR > 0 must be classified binary")
	}

	// Single trailing 0x1a alone has 0 nonprintable and is not binary.
	onlySub := filter.ScanTextStats([]byte{0x1a})
	if onlySub.NonPrintable != 0 || onlySub.IsBinary() {
		t.Fatalf("trailing SUB stats = %+v, binary=%v", onlySub, onlySub.IsBinary())
	}

	// NUL after byte 8000 still classifies content as binary (not diff's 8000-byte rule).
	lateNUL := append(bytes.Repeat([]byte("a"), 9000), 0x00)
	lateStats := filter.ScanTextStats(lateNUL)
	if lateStats.NUL != 1 || lateStats.NonPrintable != 1 || !lateStats.IsBinary() {
		t.Fatalf("late NUL stats = %+v, binary=%v", lateStats, lateStats.IsBinary())
	}

	// Exact 1/128 nonprintable threshold: 127 printable + 1 nonprintable is binary;
	// 128 printable + 1 nonprintable is non-binary.
	bin127 := append(bytes.Repeat([]byte("x"), 127), 0x01)
	if !filter.ScanTextStats(bin127).IsBinary() {
		t.Fatal("127 printable + 1 nonprintable should be binary (1 > 127/128)")
	}
	nonBin128 := append(bytes.Repeat([]byte("x"), 128), 0x01)
	if filter.ScanTextStats(nonBin128).IsBinary() {
		t.Fatal("128 printable + 1 nonprintable should be non-binary (1 <= 128/128)")
	}
}

func TestInboundAndOutboundEOLAndSafetyChecks(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-inbound-eol",
		"REQ-content-filter-recorded-crlf",
		"REQ-content-filter-renormalise",
		"REQ-content-filter-outbound-eol",
		"REQ-content-filter-outbound-lf",
		"REQ-content-filter-safety-check",
		"REQ-content-filter-safety-skips",
		"REQ-content-filter-safety-data",
		"REQ-content-filter-safety-reject",
		"REQ-content-filter-safety-report",
	)

	// Forced text normalizes CRLF -> LF even when LoneCR or NUL is present,
	// preserving lone CR and other bytes.
	forcedLF := filter.EOLAction{Text: filter.TextForced, Output: filter.EOLLF}
	out, finding, err := filter.NormalizeInboundEOL(
		[]byte("a\r\nb\rc\x00\r\n"),
		forcedLF,
		filter.SafetyReport,
		false,
		[]byte("old\r\n"),
		"forced.bin",
	)
	if err != nil {
		t.Fatalf("forced NormalizeInboundEOL: %v", err)
	}
	if string(out) != "a\nb\rc\x00\n" {
		t.Fatalf("forced normalized = %q, want %q", out, "a\nb\rc\x00\n")
	}
	if finding.Loss != filter.LossCRLF || finding.Before.CRLF != 2 || finding.After.CRLF != 0 {
		t.Fatalf("forced finding = %+v, want LossCRLF", finding)
	}

	// Reject mode fails with IrreversibleEOLError carrying full SafetyFinding.
	_, rejFinding, err := filter.NormalizeInboundEOL(
		[]byte("line1\r\nline2\r\n"),
		forcedLF,
		filter.SafetyReject,
		false,
		nil,
		"reject.txt",
	)
	if !errors.Is(err, filter.ErrIrreversibleEOL) {
		t.Fatalf("expected ErrIrreversibleEOL, got %v", err)
	}
	var irrErr *filter.IrreversibleEOLError
	if !errors.As(err, &irrErr) || irrErr.Finding != rejFinding || irrErr.Finding.Loss != filter.LossCRLF {
		t.Fatalf("IrreversibleEOLError = %+v", irrErr)
	}

	// Lone LF with CRLF output triggers LossLoneLF in report/reject modes.
	forcedCRLF := filter.EOLAction{Text: filter.TextForced, Output: filter.EOLCRLF}
	_, lfFinding, err := filter.NormalizeInboundEOL(
		[]byte("unix\n"),
		forcedCRLF,
		filter.SafetyReject,
		false,
		nil,
		"unix.txt",
	)
	if !errors.Is(err, filter.ErrIrreversibleEOL) || lfFinding.Loss != filter.LossLoneLF {
		t.Fatalf("expected LossLoneLF ErrIrreversibleEOL, got (%+v, %v)", lfFinding, err)
	}

	// Automatic inbound normalization preserves CRLF when recorded content is
	// non-binary and contains CRLF, unless renormalize=true; binary recorded
	// content with CRLF does NOT trigger recorded-CRLF preservation.
	autoLF := filter.EOLAction{Text: filter.TextAuto, Output: filter.EOLLF}
	preserved, presFinding, err := filter.NormalizeInboundEOL(
		[]byte("keep\r\n"),
		autoLF,
		filter.SafetyReject,
		false,
		[]byte("recorded\r\n"),
		"keep.txt",
	)
	if err != nil || string(preserved) != "keep\r\n" || presFinding.Loss != filter.LossNone {
		t.Fatalf("recorded CRLF preservation = (%q, %+v, %v)", preserved, presFinding, err)
	}

	// When recorded CRLF suppresses inbound CRLF->LF on mixed CRLF+LF input under
	// autoLF, neither CRLF nor LoneLF is lost; under autoCRLF, auto outbound skips
	// expansion because CRLF is already present, so mixed CRLF+LF also has LossNone!
	autoCRLF := filter.EOLAction{Text: filter.TextAuto, Output: filter.EOLCRLF}
	mixedKeep, mixedFinding, err := filter.NormalizeInboundEOL(
		[]byte("one\r\ntwo\n"),
		autoCRLF,
		filter.SafetyReject,
		false,
		[]byte("recorded\r\n"),
		"mixed.txt",
	)
	if err != nil || string(mixedKeep) != "one\r\ntwo\n" || mixedFinding.Loss != filter.LossNone {
		t.Fatalf("recorded CRLF mixed autoCRLF = (%q, %+v, %v)", mixedKeep, mixedFinding, err)
	}

	// Renormalize disables only recorded-CRLF preservation while retaining binary detection.
	renormOut, _, err := filter.NormalizeInboundEOL(
		[]byte("keep\r\n"),
		autoLF,
		filter.SafetyOff,
		true,
		[]byte("recorded\r\n"),
		"keep.txt",
	)
	if err != nil || string(renormOut) != "keep\n" {
		t.Fatalf("renormalize = (%q, %v), want keep\\n", renormOut, err)
	}
	renormBin, binFinding, err := filter.NormalizeInboundEOL(
		[]byte("bin\x00\r\n"),
		autoLF,
		filter.SafetyReject,
		true,
		[]byte("recorded\r\n"),
		"bin.dat",
	)
	if err != nil || string(renormBin) != "bin\x00\r\n" || binFinding.Loss != filter.LossNone {
		t.Fatalf("renormalize binary must stay untouched and skip safety loss: (%q, %+v, %v)", renormBin, binFinding, err)
	}

	// Binary recorded content (has NUL + CRLF) does NOT suppress normalization.
	normFromBinIdx, _, err := filter.NormalizeInboundEOL(
		[]byte("text\r\n"),
		autoLF,
		filter.SafetyOff,
		false,
		[]byte("bin\x00\r\n"),
		"text.txt",
	)
	if err != nil || string(normFromBinIdx) != "text\n" {
		t.Fatalf("binary recorded content must not preserve CRLF: (%q, %v)", normFromBinIdx, err)
	}

	// Outbound expansion:
	// - EOLLF leaves historical stored CRLF untouched.
	outLF, err := filter.ExpandOutboundEOL([]byte("stored\r\nlf\n"), forcedLF, "a.txt")
	if err != nil || string(outLF) != "stored\r\nlf\n" {
		t.Fatalf("ExpandOutboundEOL(EOLLF) = (%q, %v)", outLF, err)
	}
	// - Forced CRLF expands lone LF while preserving existing CRLF and lone CR.
	outForcedCRLF, err := filter.ExpandOutboundEOL([]byte("a\r\nb\nc\rd\n"), forcedCRLF, "a.txt")
	if err != nil || string(outForcedCRLF) != "a\r\nb\r\nc\rd\r\n" {
		t.Fatalf("ExpandOutboundEOL(forced CRLF) = (%q, %v)", outForcedCRLF, err)
	}
	// - Auto CRLF leaves content untouched if it already contains any CRLF or is binary.
	outAutoExistingCRLF, err := filter.ExpandOutboundEOL([]byte("a\r\nb\n"), autoCRLF, "a.txt")
	if err != nil || string(outAutoExistingCRLF) != "a\r\nb\n" {
		t.Fatalf("ExpandOutboundEOL(auto existing CRLF) = (%q, %v)", outAutoExistingCRLF, err)
	}
	outAutoBin, err := filter.ExpandOutboundEOL([]byte("a\x00b\n"), autoCRLF, "a.txt")
	if err != nil || string(outAutoBin) != "a\x00b\n" {
		t.Fatalf("ExpandOutboundEOL(auto binary) = (%q, %v)", outAutoBin, err)
	}
}

func TestEOLRapidProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		data := rapid.SliceOfN(
			rapid.SampledFrom([]byte{'a', 'b', '\r', '\n', '\t', '\b', 0x00, 0x01, 0x1a, 0x1b, 0x7f, 0x80}),
			0,
			96,
		).Draw(rt, "data")

		stats := filter.ScanTextStats(data)
		subAdjust := int64(0)
		if len(data) > 0 && data[len(data)-1] == 0x1a {
			subAdjust = 1
		}
		totalAccounted := stats.CRLF*2 + stats.LoneCR + stats.LoneLF + stats.Printable + stats.NonPrintable + subAdjust
		if totalAccounted != int64(len(data)) {
			rt.Fatalf("byte conservation violated: stats=%+v subAdjust=%d len=%d", stats, subAdjust, len(data))
		}

		// Forced normalization followed by forced CRLF expansion must match
		// Simulated safety loss on pure CRLF vs mixed endings.
		action := filter.EOLAction{
			Text:   rapid.SampledFrom([]filter.TextMode{filter.TextDisabled, filter.TextForced, filter.TextAuto}).Draw(rt, "mode"),
			Output: rapid.SampledFrom([]filter.EOLStyle{filter.EOLLF, filter.EOLCRLF}).Draw(rt, "out"),
		}
		if action.Text == filter.TextDisabled {
			action.Output = filter.EOLUnset
		}
		norm, finding, err := filter.NormalizeInboundEOL(data, action, filter.SafetyReport, false, nil, "p.txt")
		if err != nil {
			rt.Fatalf("NormalizeInboundEOL unexpected error: %v", err)
		}
		roundOut, err := filter.ExpandOutboundEOL(norm, action, "p.txt")
		if err != nil {
			rt.Fatalf("ExpandOutboundEOL unexpected error: %v", err)
		}
		afterActual := filter.ScanTextStats(roundOut)
		if action.Text != filter.TextDisabled && len(data) > 0 && !(action.Text == filter.TextAuto && stats.IsBinary()) && stats.LoneCR == 0 {
			if afterActual != finding.After {
				rt.Fatalf("simulated After=%+v != actual roundtrip stats=%+v for data=%q action=%+v", finding.After, afterActual, data, action)
			}
			if finding.Loss == filter.LossNone && !bytes.Equal(data, roundOut) {
				rt.Fatalf("SafetyReport reported LossNone yet roundtrip mutated bytes: in=%q out=%q action=%+v", data, roundOut, action)
			}
		}
	})
}
