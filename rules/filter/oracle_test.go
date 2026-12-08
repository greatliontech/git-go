//go:build gitgo_oracle

package filter_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func initOracleRepo(tb testing.TB, ctx context.Context, h *testoracle.Harness, format object.Format) string {
	tb.Helper()
	repoDir := filepath.Join(tb.TempDir(), "repo-"+format.String())
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		tb.Fatal(err)
	}
	h.Run(ctx, repoDir, "init", "-q", "--object-format="+format.String())
	return repoDir
}

func writeRepoFile(tb testing.TB, repoDir, rel string, content []byte) {
	tb.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		tb.Fatal(err)
	}
}

func readRepoFile(tb testing.TB, repoDir, rel string) []byte {
	tb.Helper()
	data, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
	if err != nil {
		tb.Fatal(err)
	}
	return data
}

func ruleSetFromGitattributes(tb testing.TB, ctx context.Context, gitattributes []byte) *attr.RuleSet {
	tb.Helper()
	rs, err := attr.NewRuleSet(ctx, attr.Options{
		Tree: attr.BytesTreeSource(map[string]attr.ByteTreeEntry{
			".gitattributes": {Data: gitattributes},
		}),
	})
	if err != nil {
		tb.Fatalf("NewRuleSet: %v", err)
	}
	return rs
}

func parseOracleCheckAttrZ(tb testing.TB, raw []byte) map[string]map[string]attr.State {
	tb.Helper()
	out := make(map[string]map[string]attr.State)
	if len(raw) == 0 {
		return out
	}
	parts := bytes.Split(raw, []byte{0})
	if len(parts) == 0 || len(parts[len(parts)-1]) != 0 {
		tb.Fatalf("check-attr -z missing trailing NUL: %q", raw)
	}
	parts = parts[:len(parts)-1]
	if len(parts)%3 != 0 {
		tb.Fatalf("check-attr -z field count %d not divisible by 3", len(parts))
	}
	for i := 0; i < len(parts); i += 3 {
		p := string(parts[i])
		name := string(parts[i+1])
		val := string(parts[i+2])
		if out[p] == nil {
			out[p] = make(map[string]attr.State)
		}
		switch val {
		case "unspecified":
			out[p][name] = attr.UnspecifiedState()
		case "set":
			out[p][name] = attr.SetState()
		case "unset":
			out[p][name] = attr.UnsetState()
		default:
			out[p][name] = attr.ValueState(val)
		}
	}
	return out
}

func classifyLsFilesEOLStats(data []byte) string {
	if len(data) == 0 {
		return "none"
	}
	st := filter.ScanTextStats(data)
	if st.IsBinary() {
		return "-text"
	}
	switch {
	case st.LoneLF > 0 && st.CRLF == 0:
		return "lf"
	case st.CRLF > 0 && st.LoneLF == 0:
		return "crlf"
	case st.LoneLF > 0 && st.CRLF > 0:
		return "mixed"
	default:
		return "none"
	}
}

func TestOracleEOLRecordedCRLFSafeCRLFAndLsFiles(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-native",
		"REQ-content-filter-native-eol",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		repoDir := initOracleRepo(t, ctx, h, format)

		gitattributes := []byte(strings.Join([]string{
			"forced-lf.txt text eol=lf",
			"forced-crlf.txt text eol=crlf",
			"auto-text.txt text=auto",
			"auto-bin-nul.dat text=auto",
			"auto-bin-cr.dat text=auto",
			"auto-sub.txt text=auto",
			"negated.txt -text eol=crlf",
			"legacy-input.txt text=input",
			"legacy-crlf.txt crlf=auto",
			"",
		}, "\n"))
		writeRepoFile(t, repoDir, ".gitattributes", gitattributes)

		files := map[string][]byte{
			"forced-lf.txt":    []byte("one\r\ntwo\n"),
			"forced-crlf.txt":  []byte("alpha\nbeta\r\n"),
			"auto-text.txt":    []byte("hello\r\nworld\r\n"),
			"auto-bin-nul.dat": append(bytes.Repeat([]byte("a"), 8500), 0x00, '\r', '\n'),
			"auto-bin-cr.dat":  []byte("bare\rcr\r\n"),
			"auto-sub.txt":     []byte("dos-eof\r\n\x1a"),
			"negated.txt":      []byte("keep\r\ncrlf\n"),
			"legacy-input.txt": []byte("in1\r\nin2\r\n"),
			"legacy-crlf.txt":  []byte("leg1\r\nleg2\r\n"),
		}
		var paths []string
		for p, data := range files {
			writeRepoFile(t, repoDir, p, data)
			paths = append(paths, p)
		}

		// 1. Verify check-attr parity for conversion attributes.
		rs := ruleSetFromGitattributes(t, ctx, gitattributes)
		attrNames := []string{"text", "crlf", "eol", "working-tree-encoding", "ident", "filter"}
		checkArgs := append([]string{"check-attr", "-z"}, attrNames...)
		checkArgs = append(checkArgs, "--")
		checkArgs = append(checkArgs, paths...)
		oracleAttrs := parseOracleCheckAttrZ(t, h.Run(ctx, repoDir, checkArgs...))
		for _, p := range paths {
			gotStates, err := attr.Check(ctx, rs, p, attrNames...)
			if err != nil {
				t.Fatalf("[%s] attr.Check(%s): %v", format, p, err)
			}
			for i, name := range attrNames {
				if gotStates[i] != oracleAttrs[p][name] {
					t.Fatalf("[%s] %s attr %s = %v, oracle = %v", format, p, name, gotStates[i], oracleAttrs[p][name])
				}
			}
		}

		// 2. Verify inbound `git add` + `cat-file blob :<path>`, `ls-files --eol`,
		//    and outbound `checkout -f -- <path>` parity!
		addArgs := append([]string{"add", "--"}, paths...)
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:     repoDir,
			Args:    addArgs,
			Configs: map[string]string{"core.autocrlf": "false", "core.eol": "lf", "core.safecrlf": "false"},
		})

		conv := filter.NewConverter(filter.Options{
			Attrs:    rs,
			Format:   format,
			EOL:      filter.EOLOptions{AutoCRLF: filter.AutoCRLFFalse, Output: filter.EOLLF, Safety: filter.SafetyOff},
			Encoding: filter.DefaultUnicodeConverter(),
		})

		// Verify `ls-files --eol` index and worktree classifications match ScanTextStats/IsBinary.
		lsEOL := h.RunTrimmed(ctx, repoDir, "ls-files", "--eol", "--")
		for _, line := range strings.Split(lsEOL, "\n") {
			if line == "" {
				continue
			}
			tabIdx := strings.IndexByte(line, '\t')
			if tabIdx < 0 {
				t.Fatalf("[%s] unexpected ls-files --eol line %q", format, line)
			}
			p := line[tabIdx+1:]
			if _, tracked := files[p]; !tracked {
				continue
			}
			fields := strings.Fields(line[:tabIdx])
			if len(fields) < 2 {
				t.Fatalf("[%s] unexpected ls-files --eol fields %q", format, line)
			}
			oracleIdxEOL := strings.TrimPrefix(fields[0], "i/")
			oracleWtEOL := strings.TrimPrefix(fields[1], "w/")

			oracleStored := h.Run(ctx, repoDir, "cat-file", "blob", ":"+p)
			if gotIdx := classifyLsFilesEOLStats(oracleStored); gotIdx != oracleIdxEOL {
				t.Fatalf("[%s] %s index eol = %q, oracle = %q", format, p, gotIdx, oracleIdxEOL)
			}
			if gotWt := classifyLsFilesEOLStats(files[p]); gotWt != oracleWtEOL {
				t.Fatalf("[%s] %s worktree eol = %q, oracle = %q", format, p, gotWt, oracleWtEOL)
			}

			gotClean, _ := mustConvertBytes(t, conv, filter.Request{
				Path:      p,
				Direction: worktree.FilterClean,
			}, files[p])
			if !bytes.Equal(gotClean, oracleStored) {
				t.Fatalf("[%s] %s clean mismatch:\ngot:    %q\noracle: %q", format, p, gotClean, oracleStored)
			}
		}

		// Verify outbound `checkout -f -- <path>` parity.
		for _, p := range paths {
			oracleStored := h.Run(ctx, repoDir, "cat-file", "blob", ":"+p)
			if err := os.Remove(filepath.Join(repoDir, p)); err != nil {
				t.Fatal(err)
			}
			h.RunWith(ctx, testoracle.RunRequest{
				Dir:     repoDir,
				Args:    []string{"checkout", "-f", "--", p},
				Configs: map[string]string{"core.autocrlf": "false", "core.eol": "lf"},
			})
			oracleCheckedOut := readRepoFile(t, repoDir, p)
			gotSmudge, _ := mustConvertBytes(t, conv, filter.Request{
				Path:      p,
				Direction: worktree.FilterSmudge,
			}, oracleStored)
			if !bytes.Equal(gotSmudge, oracleCheckedOut) {
				t.Fatalf("[%s] %s smudge mismatch:\ngot:    %q\noracle: %q", format, p, gotSmudge, oracleCheckedOut)
			}
		}

		// 3. Verify safecrlf reject vs warn parity.
		writeRepoFile(t, repoDir, "forced-lf.txt", []byte("crlf-in-lf-repo\r\n"))
		if _, _, sErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:     repoDir,
			Args:    []string{"add", "--", "forced-lf.txt"},
			Configs: map[string]string{"core.safecrlf": "true"},
		}); sErr == nil {
			t.Fatalf("[%s] expected oracle git add with core.safecrlf=true to fail", format)
		}
		rejectConv := filter.NewConverter(filter.Options{
			Attrs:  rs,
			Format: format,
			EOL:    filter.EOLOptions{Output: filter.EOLLF, Safety: filter.SafetyReject},
		})
		if _, rErr := rejectConv.ConvertStream(ctx, filter.Request{
			Path:      "forced-lf.txt",
			Direction: worktree.FilterClean,
		}, strings.NewReader("crlf-in-lf-repo\r\n")); !errors.Is(rErr, filter.ErrIrreversibleEOL) {
			t.Fatalf("[%s] expected ErrIrreversibleEOL, got %v", format, rErr)
		}

		// 4. Verify recorded-CRLF preservation under text=auto vs `add --renormalize`.
		rawCRLF := []byte("recorded-line1\r\nrecorded-line2\r\n")
		crlfOID := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, rawCRLF, "hash-object", "-w", "--stdin")))
		h.Run(ctx, repoDir, "update-index", "--add", "--cacheinfo", "100644,"+crlfOID+",auto-text.txt")

		updatedCRLF := []byte("recorded-line1\r\nrecorded-line2\r\nrecorded-line3\r\n")
		writeRepoFile(t, repoDir, "auto-text.txt", updatedCRLF)
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:     repoDir,
			Args:    []string{"add", "--", "auto-text.txt"},
			Configs: map[string]string{"core.safecrlf": "false"},
		})
		oraclePreserved := h.Run(ctx, repoDir, "cat-file", "blob", ":auto-text.txt")
		gotPreserved, _ := mustConvertBytes(t, conv, filter.Request{
			Path:            "auto-text.txt",
			Direction:       worktree.FilterClean,
			RecordedContent: rawCRLF,
			Renormalize:     false,
		}, updatedCRLF)
		if !bytes.Equal(gotPreserved, oraclePreserved) || !bytes.Equal(gotPreserved, updatedCRLF) {
			t.Fatalf("[%s] recorded-CRLF preservation mismatch: got=%q oracle=%q", format, gotPreserved, oraclePreserved)
		}

		h.RunWith(ctx, testoracle.RunRequest{
			Dir:     repoDir,
			Args:    []string{"add", "--renormalize", "--", "auto-text.txt"},
			Configs: map[string]string{"core.safecrlf": "false"},
		})
		oracleRenorm := h.Run(ctx, repoDir, "cat-file", "blob", ":auto-text.txt")
		gotRenorm, _ := mustConvertBytes(t, conv, filter.Request{
			Path:            "auto-text.txt",
			Direction:       worktree.FilterClean,
			RecordedContent: rawCRLF,
			Renormalize:     true,
		}, updatedCRLF)
		if !bytes.Equal(gotRenorm, oracleRenorm) || bytes.Contains(gotRenorm, []byte("\r")) {
			t.Fatalf("[%s] renormalize mismatch: got=%q oracle=%q", format, gotRenorm, oracleRenorm)
		}
	}
}

func TestOracleWorkingTreeEncodingsAndRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-native",
		"REQ-content-filter-codecs",
		"REQ-content-filter-roundtrip",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	uConv := filter.DefaultUnicodeConverter()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		repoDir := initOracleRepo(t, ctx, h, format)

		gitattributes := []byte(strings.Join([]string{
			"u8.txt working-tree-encoding=UTF-8",
			"u16-le-in.txt working-tree-encoding=UTF-16",
			"u16-be-in.txt working-tree-encoding=UTF-16",
			"u16le.txt working-tree-encoding=UTF-16LE",
			"u16be.txt working-tree-encoding=utf16be",
			"u16le-bom-with.txt working-tree-encoding=UTF-16LE-BOM",
			"u16le-bom-without.txt working-tree-encoding=UTF-16LE-BOM",
			"u16be-bom-out.txt working-tree-encoding=UTF-16BE-BOM",
			"u32.txt working-tree-encoding=UTF-32",
			"u32le.txt working-tree-encoding=UTF-32LE",
			"u32be.txt working-tree-encoding=utf-32be",
			"empty-u16.txt working-tree-encoding=UTF-16",
			"empty-u32.txt working-tree-encoding=UTF-32",
			"",
		}, "\n"))
		writeRepoFile(t, repoDir, ".gitattributes", gitattributes)
		rs := ruleSetFromGitattributes(t, ctx, gitattributes)
		conv := filter.NewConverter(filter.Options{
			Attrs:    rs,
			Format:   format,
			Encoding: uConv,
		})

		sampleUTF8 := "Hello Ω 🚀 \ufffd\nLine 2\n"
		mustEnc := func(c *filter.UnicodeConverter, codec string) []byte {
			rc, err := c.ConvertEncoding(ctx, codec, filter.EncodeFromUTF8, strings.NewReader(sampleUTF8))
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		beConv, err := filter.NewUnicodeConverter(filter.ByteOrderBig)
		if err != nil {
			t.Fatal(err)
		}

		inboundFiles := map[string][]byte{
			"u8.txt":                []byte(sampleUTF8),
			"u16-le-in.txt":         mustEnc(uConv, "UTF-16"),
			"u16-be-in.txt":         mustEnc(beConv, "UTF-16"),
			"u16le.txt":             mustEnc(uConv, "UTF-16LE"),
			"u16be.txt":             mustEnc(uConv, "UTF-16BE"),
			"u16le-bom-with.txt":    mustEnc(uConv, "UTF-16LE-BOM"),
			"u16le-bom-without.txt": mustEnc(uConv, "UTF-16LE"),
			"u32.txt":               mustEnc(uConv, "UTF-32"),
			"u32le.txt":             mustEnc(uConv, "UTF-32LE"),
			"u32be.txt":             mustEnc(uConv, "UTF-32BE"),
			"empty-u16.txt":         nil,
			"empty-u32.txt":         nil,
		}
		for p, raw := range inboundFiles {
			writeRepoFile(t, repoDir, p, raw)
			h.Run(ctx, repoDir, "add", "--", p)
			oracleStored := h.Run(ctx, repoDir, "cat-file", "blob", ":"+p)

			gotClean, _ := mustConvertBytes(t, conv, filter.Request{
				Path:      p,
				Direction: worktree.FilterClean,
			}, raw)
			if !bytes.Equal(gotClean, oracleStored) {
				t.Fatalf("[%s] %s inbound mismatch:\ngot:    %x\noracle: %x", format, p, gotClean, oracleStored)
			}

			if err := os.Remove(filepath.Join(repoDir, p)); err != nil {
				t.Fatal(err)
			}
			h.Run(ctx, repoDir, "checkout", "-f", "--", p)
			oracleCheckedOut := readRepoFile(t, repoDir, p)

			gotSmudge, _ := mustConvertBytes(t, conv, filter.Request{
				Path:      p,
				Direction: worktree.FilterSmudge,
			}, oracleStored)
			if !bytes.Equal(gotSmudge, oracleCheckedOut) {
				t.Fatalf("[%s] %s outbound mismatch:\ngot:    %x\noracle: %x", format, p, gotSmudge, oracleCheckedOut)
			}
		}

		// Outbound-only UTF-16BE-BOM: stage canonical UTF-8 directly into index and checkout!
		utf8BlobOID := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, []byte(sampleUTF8), "hash-object", "-w", "--stdin")))
		h.Run(ctx, repoDir, "update-index", "--add", "--cacheinfo", "100644,"+utf8BlobOID+",u16be-bom-out.txt")
		h.Run(ctx, repoDir, "checkout", "-f", "--", "u16be-bom-out.txt")
		oracleBEBOM := readRepoFile(t, repoDir, "u16be-bom-out.txt")
		gotBEBOM, _ := mustConvertBytes(t, conv, filter.Request{
			Path:      "u16be-bom-out.txt",
			Direction: worktree.FilterSmudge,
		}, []byte(sampleUTF8))
		if !bytes.Equal(gotBEBOM, oracleBEBOM) {
			t.Fatalf("[%s] UTF-16BE-BOM outbound mismatch:\ngot:    %x\noracle: %x", format, gotBEBOM, oracleBEBOM)
		}

		// BOM failures & round-trip mismatch against oracle!
		bomFailCases := []struct {
			file string
			data []byte
			cfgs map[string]string
		}{
			{"u16-le-in.txt", []byte{0x41, 0x00}, nil},                                                                    // missing required UTF-16 BOM
			{"u32.txt", []byte{0x41, 0x00, 0x00, 0x00}, nil},                                                              // missing required UTF-32 BOM
			{"u16le.txt", []byte{0xff, 0xfe, 0x41, 0x00}, nil},                                                            // prohibited UTF-16LE BOM
			{"u16be.txt", []byte{0xfe, 0xff, 0x00, 0x41}, nil},                                                            // prohibited UTF-16BE BOM
			{"u32le.txt", []byte{0xff, 0xfe, 0x00, 0x00, 0x41, 0, 0, 0}, nil},                                             // prohibited UTF-32LE BOM
			{"u16-be-in.txt", []byte{0xfe, 0xff, 0x00, 0x41}, map[string]string{"core.checkRoundtripEncoding": "UTF-16"}}, // BE->LE roundtrip mismatch
		}
		rtConv := filter.NewConverter(filter.Options{
			Attrs:    rs,
			Format:   format,
			Encoding: uConv,
			RoundTrip: filter.RoundTripCheckerFunc(func(codec string) bool {
				return strings.EqualFold(codec, "UTF-16")
			}),
		})
		for _, tc := range bomFailCases {
			writeRepoFile(t, repoDir, tc.file, tc.data)
			if _, _, oErr := h.Execute(ctx, testoracle.RunRequest{
				Dir:     repoDir,
				Args:    []string{"add", "--", tc.file},
				Configs: tc.cfgs,
			}); oErr == nil {
				t.Fatalf("[%s] expected oracle git add %s to fail", format, tc.file)
			}
			activeConv := conv
			if tc.cfgs != nil {
				activeConv = rtConv
			}
			if _, cErr := activeConv.ConvertStream(ctx, filter.Request{
				Path:      tc.file,
				Direction: worktree.FilterClean,
			}, bytes.NewReader(tc.data)); !errors.Is(cErr, filter.ErrEncodingFailure) {
				t.Fatalf("[%s] %s: got %v, want ErrEncodingFailure", format, tc.file, cErr)
			}
		}
	}
}

func TestOracleIdentAndFilterDrivers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-content-filter-native")

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	uConv := filter.DefaultUnicodeConverter()

	// Create helper executables in a temporary bin directory without extensions.
	toolDir := t.TempDir()
	prefixTool := filepath.Join(toolDir, "prefix-filter-tool")
	if err := os.WriteFile(prefixTool, []byte("#!/bin/sh\nif [ \"$1\" = \"clean\" ]; then\n  tail -c +5\nelse\n  printf 'HDR:'\n  cat\nfi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	failPartialTool := filepath.Join(toolDir, "fail-partial-tool")
	if err := os.WriteFile(failPartialTool, []byte("#!/bin/sh\nprintf 'PARTIAL'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		repoDir := initOracleRepo(t, ctx, h, format)

		gitattributes := []byte(strings.Join([]string{
			"ident.txt ident text=auto",
			"combo.txt filter=hdr working-tree-encoding=UTF-16LE text eol=crlf ident",
			"opt-missing.txt filter=unconfigured text eol=lf",
			"opt-fail.txt filter=optfail text eol=lf",
			"req-fail.txt filter=reqfail",
			"",
		}, "\n"))
		writeRepoFile(t, repoDir, ".gitattributes", gitattributes)
		rs := ruleSetFromGitattributes(t, ctx, gitattributes)

		// 1. Rich $Id$ marker conformance (spaces, empty, nested $, multiline, foreign VCS spaces).
		identSrc := []byte(strings.Join([]string{
			"$Id$",
			"$Id:$",
			"$Id:  $",
			"$Id:abc$",
			"$Id: abc $",
			"$Id: a b $",
			"$Id: abc  $",
			"$$Id: nested$$",
			"$Id: multiline",
			"$Id: next$",
			"$id: lowercase$",
			"",
		}, "\n"))
		writeRepoFile(t, repoDir, "ident.txt", identSrc)
		h.Run(ctx, repoDir, "add", "--", "ident.txt")
		oracleIdentStored := h.Run(ctx, repoDir, "cat-file", "blob", ":ident.txt")

		baseConv := filter.NewConverter(filter.Options{
			Attrs:    rs,
			Format:   format,
			Encoding: uConv,
		})
		gotIdentClean, _ := mustConvertBytes(t, baseConv, filter.Request{
			Path:      "ident.txt",
			Direction: worktree.FilterClean,
		}, identSrc)
		if !bytes.Equal(gotIdentClean, oracleIdentStored) {
			t.Fatalf("[%s] ident clean mismatch:\ngot:    %q\noracle: %q", format, gotIdentClean, oracleIdentStored)
		}

		// Also inject a pre-existing foreign "$Id: a b $" and "$Id: abc  $" directly in stored blob
		// to verify outbound eligibility parity against `checkout -f -- ident.txt`!
		storedWithForeign := []byte("$Id$\n$Id:$\n$Id:  $\n$Id:abc$\n$Id: abc $\n$Id: a\tb $\n$Id: a b $\n$Id:a b$\n$Id: abc  $\n$$Id$$\n$Id: unclosed\n$Id$\n")
		foreignOID := strings.TrimSpace(string(h.RunStdin(ctx, repoDir, storedWithForeign, "hash-object", "-w", "--stdin")))
		h.Run(ctx, repoDir, "update-index", "--add", "--cacheinfo", "100644,"+foreignOID+",ident.txt")
		if err := os.Remove(filepath.Join(repoDir, "ident.txt")); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repoDir, "checkout", "-f", "--", "ident.txt")
		oracleIdentOut := readRepoFile(t, repoDir, "ident.txt")
		gotIdentOut, _ := mustConvertBytes(t, baseConv, filter.Request{
			Path:      "ident.txt",
			Direction: worktree.FilterSmudge,
		}, storedWithForeign)
		if !bytes.Equal(gotIdentOut, oracleIdentOut) {
			t.Fatalf("[%s] ident smudge mismatch:\ngot:    %q\noracle: %q", format, gotIdentOut, oracleIdentOut)
		}

		// 2. Full 4-stage pipeline parity (Driver + UTF-16LE + CRLF + Ident).
		hdrDriver := filter.Driver{
			Required: true,
			Clean: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
				b, err := io.ReadAll(src)
				if err != nil {
					return nil, false, err
				}
				return io.NopCloser(bytes.NewReader(bytes.TrimPrefix(b, []byte("HDR:")))), true, nil
			}),
			Smudge: filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
				b, err := io.ReadAll(src)
				if err != nil {
					return nil, false, err
				}
				return io.NopCloser(bytes.NewReader(append([]byte("HDR:"), b...))), true, nil
			}),
		}
		failStream := filter.DriverStreamFunc(func(_ context.Context, _ filter.DriverRequest, _ io.Reader) (io.ReadCloser, bool, error) {
			r := newChunkedReader([]byte("PARTIAL"), 4)
			r.terminal = errors.New("exit status 1")
			return r, true, nil
		})
		drivers := filter.MapDriverRegistry(map[string]filter.Driver{
			"hdr":     hdrDriver,
			"optfail": {Required: false, Clean: failStream, Smudge: failStream},
			"reqfail": {Required: true, Clean: failStream, Smudge: failStream},
		})

		encRC, err := uConv.ConvertEncoding(ctx, "UTF-16LE", filter.EncodeFromUTF8, strings.NewReader("line1\r\n$Id: old $\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		u16Payload, _ := io.ReadAll(encRC)
		_ = encRC.Close()
		comboWorktree := append([]byte("HDR:"), u16Payload...)

		cfgs := map[string]string{
			"filter.hdr.clean":        prefixTool + " clean",
			"filter.hdr.smudge":       prefixTool + " smudge",
			"filter.hdr.required":     "true",
			"filter.optfail.clean":    failPartialTool,
			"filter.optfail.smudge":   failPartialTool,
			"filter.reqfail.clean":    failPartialTool,
			"filter.reqfail.required": "true",
			"core.safecrlf":           "false",
		}

		writeRepoFile(t, repoDir, "combo.txt", comboWorktree)
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:     repoDir,
			Args:    []string{"add", "--", "combo.txt"},
			Configs: cfgs,
		})
		oracleComboStored := h.Run(ctx, repoDir, "cat-file", "blob", ":combo.txt")

		compatConv := filter.NewConverter(filter.Options{
			Attrs:              rs,
			Format:             format,
			Encoding:           uConv,
			Drivers:            drivers,
			AllowMissingDriver: true,
			AllowFailedDriver:  true,
		})
		gotComboClean, _ := mustConvertBytes(t, compatConv, filter.Request{
			Path:      "combo.txt",
			Direction: worktree.FilterClean,
		}, comboWorktree)
		if !bytes.Equal(gotComboClean, oracleComboStored) {
			t.Fatalf("[%s] 4-stage combo clean mismatch:\ngot:    %q\noracle: %q", format, gotComboClean, oracleComboStored)
		}

		if err := os.Remove(filepath.Join(repoDir, "combo.txt")); err != nil {
			t.Fatal(err)
		}
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:     repoDir,
			Args:    []string{"checkout", "-f", "--", "combo.txt"},
			Configs: cfgs,
		})
		oracleComboSmudge := readRepoFile(t, repoDir, "combo.txt")
		gotComboSmudge, _ := mustConvertBytes(t, compatConv, filter.Request{
			Path:      "combo.txt",
			Direction: worktree.FilterSmudge,
		}, oracleComboStored)
		if !bytes.Equal(gotComboSmudge, oracleComboSmudge) {
			t.Fatalf("[%s] 4-stage combo smudge mismatch:\ngot:    %x\noracle: %x", format, gotComboSmudge, oracleComboSmudge)
		}

		// 3. Optional missing & optional failed drivers: verify both strict divergence and compatibility passthrough!
		strictConv := filter.NewConverter(filter.Options{
			Attrs:    rs,
			Format:   format,
			Encoding: uConv,
			Drivers:  drivers,
		})

		writeRepoFile(t, repoDir, "opt-missing.txt", []byte("pass\r\n"))
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:     repoDir,
			Args:    []string{"add", "--", "opt-missing.txt"},
			Configs: cfgs,
		})
		oracleOptMissing := h.Run(ctx, repoDir, "cat-file", "blob", ":opt-missing.txt")
		if _, err := strictConv.ConvertStream(ctx, filter.Request{
			Path:      "opt-missing.txt",
			Direction: worktree.FilterClean,
		}, strings.NewReader("pass\r\n")); !errors.Is(err, filter.ErrFilterMissing) {
			t.Fatalf("[%s] strict missing driver: got %v, want ErrFilterMissing", format, err)
		}
		gotOptMissing, resMissing := mustConvertBytes(t, compatConv, filter.Request{
			Path:      "opt-missing.txt",
			Direction: worktree.FilterClean,
		}, []byte("pass\r\n"))
		if !bytes.Equal(gotOptMissing, oracleOptMissing) || len(resMissing.Fallbacks) != 1 {
			t.Fatalf("[%s] compat missing driver = (%q, %+v), oracle=%q", format, gotOptMissing, resMissing, oracleOptMissing)
		}

		writeRepoFile(t, repoDir, "opt-fail.txt", []byte("fallback\r\n"))
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:     repoDir,
			Args:    []string{"add", "--", "opt-fail.txt"},
			Configs: cfgs,
		})
		oracleOptFail := h.Run(ctx, repoDir, "cat-file", "blob", ":opt-fail.txt")
		stStrictFail, err := strictConv.ConvertStream(ctx, filter.Request{
			Path:      "opt-fail.txt",
			Direction: worktree.FilterClean,
		}, strings.NewReader("fallback\r\n"))
		if err == nil {
			_, err = io.ReadAll(stStrictFail)
			_ = stStrictFail.Close()
		}
		if !errors.Is(err, filter.ErrFilterFailed) {
			t.Fatalf("[%s] strict failed driver: got %v, want ErrFilterFailed", format, err)
		}
		gotOptFail, resFail := mustConvertBytes(t, compatConv, filter.Request{
			Path:      "opt-fail.txt",
			Direction: worktree.FilterClean,
		}, []byte("fallback\r\n"))
		if !bytes.Equal(gotOptFail, oracleOptFail) || len(resFail.Fallbacks) != 1 {
			t.Fatalf("[%s] compat failed driver = (%q, %+v), oracle=%q", format, gotOptFail, resFail, oracleOptFail)
		}

		// Required failing driver fails in both oracle and Converter!
		writeRepoFile(t, repoDir, "req-fail.txt", []byte("must-fail\n"))
		if _, _, rErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:     repoDir,
			Args:    []string{"add", "--", "req-fail.txt"},
			Configs: cfgs,
		}); rErr == nil {
			t.Fatalf("[%s] expected oracle required failing filter to fail", format)
		}
		stReqFail, err := compatConv.ConvertStream(ctx, filter.Request{
			Path:      "req-fail.txt",
			Direction: worktree.FilterClean,
		}, strings.NewReader("must-fail\n"))
		if err == nil {
			_, err = io.ReadAll(stReqFail)
			_ = stReqFail.Close()
		}
		if !errors.Is(err, filter.ErrFilterFailed) {
			t.Fatalf("[%s] required failing driver: got %v, want ErrFilterFailed", format, err)
		}
	}
}
