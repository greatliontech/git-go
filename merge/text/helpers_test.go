package text_test

import (
	"strings"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/merge/text"
	"pgregory.net/rapid"
)

func rawLines(strs ...string) []lines.Line {
	out := make([]lines.Line, len(strs))
	for i, s := range strs {
		out[i] = lines.Line{Raw: s}
	}
	return out
}

func joinLines(ls []lines.Line) string {
	var b strings.Builder
	for _, l := range ls {
		b.WriteString(l.Raw)
	}
	return b.String()
}

type threeWaySample struct {
	Base   []byte
	Ours   []byte
	Theirs []byte
}

func genLineToken(eol string) *rapid.Generator[string] {
	vocab := []string{
		"alpha",
		"beta",
		"gamma",
		"delta",
		"  indented",
		"alpha  ",
		"alpha\t",
		"{",
		"}",
		"---",
		"",
	}
	return rapid.Custom(func(t *rapid.T) string {
		tok := rapid.SampledFrom(vocab).Draw(t, "tok")
		return tok + eol
	})
}

func mutateLines(t *rapid.T, label string, base []string, eol string) []byte {
	var out []string
	i := 0
	for i < len(base) {
		op := rapid.IntRange(0, 5).Draw(t, label+"_op")
		switch op {
		case 0, 1, 2:
			// Keep unchanged.
			out = append(out, base[i])
			i++
		case 3:
			// Replace line.
			out = append(out, genLineToken(eol).Draw(t, label+"_rep"))
			i++
		case 4:
			// Delete line.
			i++
		case 5:
			// Insert 1..2 lines before i.
			insCount := rapid.IntRange(1, 2).Draw(t, label+"_ins_n")
			for range insCount {
				out = append(out, genLineToken(eol).Draw(t, label+"_ins"))
			}
			out = append(out, base[i])
			i++
		}
	}
	if rapid.Bool().Draw(t, label+"_tail_ins") {
		out = append(out, genLineToken(eol).Draw(t, label+"_tail"))
	}
	joined := strings.Join(out, "")
	if len(joined) > 0 && rapid.IntRange(0, 4).Draw(t, label+"_strip_lf") == 0 {
		joined = strings.TrimSuffix(joined, "\n")
		joined = strings.TrimSuffix(joined, "\r")
	}
	return []byte(joined)
}

func genThreeWaySample() *rapid.Generator[threeWaySample] {
	return rapid.Custom(func(t *rapid.T) threeWaySample {
		eol := "\n"
		if rapid.IntRange(0, 3).Draw(t, "crlf") == 0 {
			eol = "\r\n"
		}
		nBase := rapid.IntRange(0, 12).Draw(t, "nBase")
		base := make([]string, nBase)
		for i := range nBase {
			base[i] = genLineToken(eol).Draw(t, "base_line")
		}
		baseStr := strings.Join(base, "")
		if len(baseStr) > 0 && rapid.IntRange(0, 5).Draw(t, "base_strip_lf") == 0 {
			baseStr = strings.TrimSuffix(baseStr, "\n")
			baseStr = strings.TrimSuffix(baseStr, "\r")
		}
		return threeWaySample{
			Base:   []byte(baseStr),
			Ours:   mutateLines(t, "ours", base, eol),
			Theirs: mutateLines(t, "theirs", base, eol),
		}
	})
}

func rangeWithin(r lines.Range, limit int) bool {
	return r.Start >= 0 && r.Count >= 0 && r.Start <= limit && r.Count <= limit-r.Start
}

type testFataller interface {
	Helper()
	Fatalf(format string, args ...any)
}

func assertValidResultInvariants(t testFataller, req text.Request, res text.Result) {
	t.Helper()
	if res.Content == nil {
		t.Fatalf("Result.Content is nil; want non-nil byte slice")
	}
	if res.ConflictCount != len(res.Conflicts) {
		t.Fatalf("ConflictCount = %d, len(Conflicts) = %d", res.ConflictCount, len(res.Conflicts))
	}
	if res.Clean != (res.ConflictCount == 0) {
		t.Fatalf("Clean = %v, ConflictCount = %d", res.Clean, res.ConflictCount)
	}
	if res.Driver == "" {
		t.Fatalf("Result.Driver is empty")
	}

	baseLen := len(lines.SplitLines(req.Base))
	oursLen := len(lines.SplitLines(req.Ours))
	theirsLen := len(lines.SplitLines(req.Theirs))
	resLen := len(lines.SplitLines(res.Content))

	for i, c := range res.Conflicts {
		if !rangeWithin(c.Base, baseLen) ||
			!rangeWithin(c.Ours, oursLen) ||
			!rangeWithin(c.Theirs, theirsLen) ||
			!rangeWithin(c.Result, resLen) {
			t.Fatalf("conflict[%d] out of bounds: %+v vs (%d, %d, %d, %d)",
				i, c, baseLen, oursLen, theirsLen, resLen)
		}
		if i > 0 {
			prev := res.Conflicts[i-1].Result
			if c.Result.Start < prev.End() {
				t.Fatalf("conflict[%d] result %+v overlaps prior %+v", i, c.Result, prev)
			}
		}
	}

	for i, s := range res.Settlements {
		if !s.Kind.Valid() {
			t.Fatalf("settlement[%d] invalid Kind %q", i, s.Kind)
		}
		if !rangeWithin(s.Base, baseLen) ||
			!rangeWithin(s.Ours, oursLen) ||
			!rangeWithin(s.Theirs, theirsLen) ||
			!rangeWithin(s.Result, resLen) {
			t.Fatalf("settlement[%d] out of bounds: %+v vs (%d, %d, %d, %d)",
				i, s, baseLen, oursLen, theirsLen, resLen)
		}
		if s.Mechanism == "" {
			t.Fatalf("settlement[%d] empty Mechanism", i)
		}
	}
}
