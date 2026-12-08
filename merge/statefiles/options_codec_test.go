package statefiles_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func encodeCmdline(args []string) []byte {
	var sb strings.Builder
	for i, arg := range args {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteByte('"')
		for j := 0; j < len(arg); j++ {
			c := arg[j]
			if c == '"' || c == '\\' {
				sb.WriteByte('\\')
			}
			sb.WriteByte(c)
		}
		sb.WriteByte('"')
	}
	sb.WriteByte('\n')
	return []byte(sb.String())
}

func encodeSQArgv(args []string, alwaysLF bool) []byte {
	if len(args) == 0 {
		if alwaysLF {
			return []byte("\n")
		}
		return nil
	}
	var sb strings.Builder
	for _, arg := range args {
		sb.WriteByte(' ')
		sb.WriteString(quote.SQQuote(arg))
	}
	sb.WriteByte('\n')
	return []byte(sb.String())
}

func encodeINIGitString(s string) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			sb.WriteString(`\\`)
		case '"':
			sb.WriteString(`\"`)
		case '\n':
			sb.WriteString(`\n`)
		case '\t':
			sb.WriteString(`\t`)
		case '\b':
			sb.WriteString(`\b`)
		default:
			sb.WriteByte(s[i])
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

func TestParseStrategyOptsAndSingleQuotedArgv(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-strategy",
		"REQ-merge-state-am-apply-opt",
		"REQ-merge-state-bisect-names",
	)

	gotSO, err := statefiles.ParseStrategyOpts([]byte("\"patience\" \"find-renames=50%\" \"a\\\"b\\\\c\"\n"))
	if err != nil {
		t.Fatalf("ParseStrategyOpts: %v", err)
	}
	wantSO := []string{"patience", "find-renames=50%", `a"b\c`}
	if !slices.Equal(gotSO, wantSO) {
		t.Fatalf("ParseStrategyOpts = %v, want %v", gotSO, wantSO)
	}

	for _, bad := range [][]byte{
		nil,
		[]byte("\n"),
		[]byte(`"patience"`),
		[]byte("patience\n"),
		[]byte(`"unclosed` + "\n"),
		[]byte(`"bad\nescape"` + "\n"),
		[]byte(`"trailing\"` + "\n"),
		[]byte(`"a"  "b"` + "\n"),
		[]byte(`"a" ` + "\n"),
		[]byte("\"a\x00b\"\n"),
	} {
		if _, err := statefiles.ParseStrategyOpts(bad); !errors.Is(err, statefiles.ErrCorrupt) {
			t.Fatalf("ParseStrategyOpts(%q) = %v, want ErrCorrupt", bad, err)
		}
	}

	// apply-opt (requireTrailingLF == false) vs BISECT_NAMES (requireTrailingLF == true).
	if got, err := statefiles.ParseSingleQuotedArgv(nil, false); err != nil || got != nil {
		t.Fatalf("ParseSingleQuotedArgv(empty, false) = (%v, %v), want (nil, nil)", got, err)
	}
	if _, err := statefiles.ParseSingleQuotedArgv([]byte("\n"), false); !errors.Is(err, statefiles.ErrCorrupt) {
		t.Fatalf("ParseSingleQuotedArgv(LF, false) = %v, want ErrCorrupt", err)
	}
	if _, err := statefiles.ParseSingleQuotedArgv(nil, true); !errors.Is(err, statefiles.ErrCorrupt) {
		t.Fatalf("ParseSingleQuotedArgv(empty, true) = %v, want ErrCorrupt", err)
	}
	if got, err := statefiles.ParseSingleQuotedArgv([]byte("\n"), true); err != nil || got != nil {
		t.Fatalf("ParseSingleQuotedArgv(LF, true) = (%v, %v), want (nil, nil)", got, err)
	}

	gotArgv, err := statefiles.ParseSingleQuotedArgv([]byte(" '--whitespace=fix' 'dir/a'\\''b'\\!'c'\n"), false)
	if err != nil {
		t.Fatalf("ParseSingleQuotedArgv: %v", err)
	}
	if !slices.Equal(gotArgv, []string{"--whitespace=fix", "dir/a'b!c"}) {
		t.Fatalf("ParseSingleQuotedArgv = %v", gotArgv)
	}

	for _, bad := range [][]byte{
		[]byte("'missing-leading-space'\n"),
		[]byte(" 'unclosed\n"),
		[]byte(" 'a'  'b'\n"),
		[]byte(" 'a' \n"),
		[]byte(" 'a'\x00\n"),
		[]byte(" notquoted\n"),
	} {
		if _, err := statefiles.ParseSingleQuotedArgv(bad, true); !errors.Is(err, statefiles.ErrCorrupt) {
			t.Fatalf("ParseSingleQuotedArgv(%q) = %v, want ErrCorrupt", bad, err)
		}
	}
}

func TestParseSequencerOptsKnownUnknownAndCorrupt(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-state-unknown",
	)

	valid := "\xef\xbb\xbf# header comment\n" +
		"[options] ; inline section comment\r\n" +
		"\tno-commit = true\n" +
		"\tedit = false\n" +
		"\tallow-empty = true\n" +
		"\tallow-empty-message = true\n" +
		"\tdrop-redundant-commits = false\n" +
		"\tkeep-redundant-commits = true\n" +
		"\tsignoff = true\n" +
		"\trecord-origin = true\n" +
		"\tallow-ff = false\n" +
		"\tallow-rerere-auto = false\n" +
		"\tmainline = 2\n" +
		"\tstrategy = \"ort\"\n" +
		"\tgpg-sign = \"\"\n" +
		"\tstrategy-option = \"ours\"\n" +
		"\tstrategy-option = \"diff-algorithm=histogram\" # trailing comment\n" +
		"\tdefault-msg-cleanup = scissors\n"

	got, err := statefiles.ParseSequencerOpts([]byte(valid))
	if err != nil {
		t.Fatalf("ParseSequencerOpts: %v", err)
	}
	if !got.NoCommit || got.Edit || !got.AllowEmpty || !got.AllowEmptyMessage ||
		got.DropRedundantCommits || !got.KeepRedundantCommits || !got.Signoff ||
		!got.RecordOrigin || got.AllowFF || !got.HasAllowRerereAuto || got.AllowRerereAuto ||
		got.Mainline != 2 || got.Strategy != "ort" || !got.HasGPGSign || got.GPGSign != "" ||
		!slices.Equal(got.StrategyOptions, []string{"ours", "diff-algorithm=histogram"}) ||
		got.DefaultMsgCleanup != "scissors" {
		t.Fatalf("unexpected decoded SequencerOptions: %+v", got)
	}

	// Unknown options or unknown sections fail with ErrUnknownOperation.
	unknownCases := []struct {
		name        string
		raw         string
		wantFeature string
	}{
		{
			name:        "unknown key with value",
			raw:         "[options]\n\tfuture-opt = true\n",
			wantFeature: "options.future-opt",
		},
		{
			name:        "unknown valueless key",
			raw:         "[options]\n\tfuture-flag\n",
			wantFeature: "options.future-flag",
		},
		{
			name:        "unknown section",
			raw:         "[core]\n\trepositoryformatversion = 0\n",
			wantFeature: "core",
		},
		{
			name:        "options subsection",
			raw:         "[options \"sub\"]\n\tno-commit = true\n",
			wantFeature: "options.sub",
		},
		{
			name:        "legacy dot subsection",
			raw:         "[options.sub]\n\tno-commit = true\n",
			wantFeature: "options.sub",
		},
	}
	for _, tc := range unknownCases {
		_, err := statefiles.ParseSequencerOpts([]byte(tc.raw))
		if !errors.Is(err, statefiles.ErrUnknownOperation) {
			t.Fatalf("%s: got %v, want ErrUnknownOperation", tc.name, err)
		}
		var uo *statefiles.UnknownOperationError
		if !errors.As(err, &uo) || uo.Feature != tc.wantFeature {
			t.Fatalf("%s: UnknownOperationError = %+v, want Feature=%q", tc.name, uo, tc.wantFeature)
		}
	}

	// Syntax and value errors fail with ErrCorrupt.
	corruptCases := []string{
		"\xef\xbb",
		"no-commit = true\n",
		"[options\n",
		"[]\n",
		"[.bad]\n",
		"[options.a \"b\"]\n",
		"[options \"unterminated\n",
		"[options]\n\t1bad = true\n",
		"[options]\n\tno-commit\n",
		"[options]\n\tno-commit = yes\n",
		"[options]\n\tno-commit = 1\n",
		"[options]\n\tmainline = 0\n",
		"[options]\n\tmainline = -1\n",
		"[options]\n\tmainline = abc\n",
		"[options]\n\tstrategy = \"\"\n",
		"[options]\n\tdefault-msg-cleanup = invalid\n",
		"[options]\n\tstrategy = \"unclosed\n",
		"[options]\n\tstrategy = \"bad\\xescape\"\n",
		"[options]\n\tstrategy = trailing\\",
		"[options]\n\tstrategy = \"nul\x00byte\"\n",
		"[options]\n\tno-commit\r= true\n",
		"[options]\n\tfuture-key # inline comment after valueless key is INI syntax error\n",
		"[options]\n\tfuture-key ; semicolon comment after valueless key is INI syntax error\n",
	}
	for _, raw := range corruptCases {
		if _, err := statefiles.ParseSequencerOpts([]byte(raw)); !errors.Is(err, statefiles.ErrCorrupt) {
			t.Fatalf("ParseSequencerOpts(%q) = %v, want ErrCorrupt", raw, err)
		}
	}
}

func TestOptionsCodecsRoundTripRapid(t *testing.T) {
	t.Parallel()
	noNulStr := rapid.StringOf(rapid.Rune().Filter(func(r rune) bool { return r != 0 }))

	rapid.Check(t, func(rt *rapid.T) {
		// 1. StrategyOpts round-trip (via FormatStrategyOpts & ParseStrategyOpts).
		sopts := rapid.SliceOfN(noNulStr, 1, 6).Draw(rt, "strategyOpts")
		encSO, err := statefiles.FormatStrategyOpts(sopts)
		if err != nil {
			rt.Fatalf("FormatStrategyOpts: %v", err)
		}
		decodedSO, err := statefiles.ParseStrategyOpts(encSO)
		if err != nil || !slices.Equal(decodedSO, sopts) {
			rt.Fatalf("ParseStrategyOpts round-trip = (%v, %v), want %v", decodedSO, err, sopts)
		}

		// 2. Single-quoted argv round-trip (via FormatSingleQuotedArgv & ParseSingleQuotedArgv).
		sqArgs := rapid.SliceOfN(noNulStr, 0, 6).Draw(rt, "sqArgs")
		alwaysLF := rapid.Bool().Draw(rt, "alwaysLF")
		encSQ, err := statefiles.FormatSingleQuotedArgv(sqArgs, alwaysLF)
		if err != nil {
			rt.Fatalf("FormatSingleQuotedArgv: %v", err)
		}
		decodedSQ, err := statefiles.ParseSingleQuotedArgv(encSQ, alwaysLF)
		if err != nil || !slices.Equal(decodedSQ, sqArgs) {
			rt.Fatalf("ParseSingleQuotedArgv round-trip = (%v, %v), want %v", decodedSQ, err, sqArgs)
		}

		// 3. SequencerOpts round-trip.
		noCommit := rapid.Bool().Draw(rt, "noCommit")
		edit := rapid.Bool().Draw(rt, "edit")
		allowEmpty := rapid.Bool().Draw(rt, "allowEmpty")
		signoff := rapid.Bool().Draw(rt, "signoff")
		hasRerere := rapid.Bool().Draw(rt, "hasRerere")
		rerere := rapid.Bool().Draw(rt, "rerere")
		mainline := rapid.IntRange(0, 5).Draw(rt, "mainline")
		strategy := rapid.SampledFrom([]string{"", "ort", "recursive", "ours"}).Draw(rt, "strategy")
		hasGPG := rapid.Bool().Draw(rt, "hasGPG")
		gpgKey := noNulStr.Draw(rt, "gpgKey")
		xopts := rapid.SliceOfN(noNulStr, 0, 4).Draw(rt, "xopts")
		cleanup := rapid.SampledFrom([]string{"", "verbatim", "whitespace", "strip", "scissors"}).Draw(rt, "cleanup")

		var sb strings.Builder
		sb.WriteString("[options]\n")
		fmt.Fprintf(&sb, "\tno-commit = %v\n", noCommit)
		fmt.Fprintf(&sb, "\tedit = %v\n", edit)
		fmt.Fprintf(&sb, "\tallow-empty = %v\n", allowEmpty)
		fmt.Fprintf(&sb, "\tsignoff = %v\n", signoff)
		if hasRerere {
			fmt.Fprintf(&sb, "\tallow-rerere-auto = %v\n", rerere)
		}
		if mainline > 0 {
			fmt.Fprintf(&sb, "\tmainline = %d\n", mainline)
		}
		if strategy != "" {
			fmt.Fprintf(&sb, "\tstrategy = %s\n", encodeINIGitString(strategy))
		}
		if hasGPG {
			fmt.Fprintf(&sb, "\tgpg-sign = %s\n", encodeINIGitString(gpgKey))
		}
		for _, xo := range xopts {
			fmt.Fprintf(&sb, "\tstrategy-option = %s\n", encodeINIGitString(xo))
		}
		if cleanup != "" {
			fmt.Fprintf(&sb, "\tdefault-msg-cleanup = %s\n", cleanup)
		}

		got, err := statefiles.ParseSequencerOpts([]byte(sb.String()))
		if err != nil {
			rt.Fatalf("ParseSequencerOpts failed on %q: %v", sb.String(), err)
		}
		if got.NoCommit != noCommit || got.Edit != edit || got.AllowEmpty != allowEmpty ||
			got.Signoff != signoff || got.HasAllowRerereAuto != hasRerere ||
			(hasRerere && got.AllowRerereAuto != rerere) ||
			got.Mainline != mainline || got.Strategy != strategy ||
			got.HasGPGSign != hasGPG || (hasGPG && got.GPGSign != gpgKey) ||
			!slices.Equal(got.StrategyOptions, xopts) || got.DefaultMsgCleanup != cleanup {
			rt.Fatalf("ParseSequencerOpts mismatch: got %+v", got)
		}
	})
}
