package lines_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"pgregory.net/rapid"
)

func assertPanics(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic, got none")
		}
	}()
	fn()
}

type zeroHashCaseFoldRule struct{}

func (zeroHashCaseFoldRule) Hash(string) uint64 { return 0 }

func (zeroHashCaseFoldRule) Equal(a, b string) bool {
	return strings.EqualFold(a, b)
}

func formatUnifiedHunks(res lines.Result) string {
	var b strings.Builder
	for _, h := range res.Hunks {
		os, oc := h.OldHeaderRange()
		ns, nc := h.NewHeaderRange()
		b.WriteString("@@ -")
		b.WriteString(formatHeaderRange(os, oc))
		b.WriteString(" +")
		b.WriteString(formatHeaderRange(ns, nc))
		b.WriteString(" @@")
		if h.FunctionHeading != "" {
			b.WriteByte(' ')
			b.WriteString(h.FunctionHeading)
		}
		b.WriteByte('\n')
		for _, hl := range h.Lines {
			switch hl.Kind {
			case lines.HunkLineContext:
				b.WriteByte(' ')
			case lines.HunkLineRemoved:
				b.WriteByte('-')
			case lines.HunkLineAdded:
				b.WriteByte('+')
			}
			b.WriteString(hl.Line.Raw)
			if !hl.Line.HasFinalLF() {
				b.WriteString("\n\\ No newline at end of file\n")
			}
		}
	}
	return b.String()
}

func formatHeaderRange(start, count int) string {
	if count == 1 {
		return fmt.Sprintf("%d", start)
	}
	return fmt.Sprintf("%d,%d", start, count)
}

func genDiffText() *rapid.Generator[[]byte] {
	lineVocab := []string{
		"alpha\n",
		"beta\n",
		"gamma\n",
		"delta\n",
		"  indented(1);\n",
		"\tindented(2);\n",
		"\n",
		"   \n",
		"func example() {\n",
		"}\n",
		"alpha  \n",
		"alpha\r\n",
	}
	return rapid.Custom(func(t *rapid.T) []byte {
		n := rapid.IntRange(0, 25).Draw(t, "numLines")
		var sb strings.Builder
		for i := 0; i < n; i++ {
			sb.WriteString(rapid.SampledFrom(lineVocab).Draw(t, "line"))
		}
		if rapid.Bool().Draw(t, "incompleteTail") {
			sb.WriteString(rapid.SampledFrom([]string{"tail", "tail\r"}).Draw(t, "tail"))
		}
		return []byte(sb.String())
	})
}

func buildDiffBenchInputs() ([]byte, []byte) {
	var oldBuf, newBuf bytes.Buffer
	for i := range 800 {
		if i%40 == 0 {
			fmt.Fprintf(&oldBuf, "\nfunc section%d(x int) int {\n", i/40)
			fmt.Fprintf(&newBuf, "\nfunc section%d(x int) int {\n", i/40)
		}
		switch {
		case i%53 == 0:
			fmt.Fprintf(&oldBuf, "\treturn x + %d // legacy path\n", i)
			fmt.Fprintf(&newBuf, "\tval := x + %d\n\treturn val * 2 // updated path\n", i)
		case i%89 == 0:
			fmt.Fprintf(&oldBuf, "\t_ = %d // removed line\n", i)
		default:
			fmt.Fprintf(&oldBuf, "\tx += %d\n", i%17)
			fmt.Fprintf(&newBuf, "\tx += %d\n", i%17)
		}
	}
	return oldBuf.Bytes(), newBuf.Bytes()
}
