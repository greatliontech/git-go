package grep_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/porcelain/grep"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestSplitLinesContextMergingShowFunctionAndWholeFunction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-grep-lines",
		"REQ-grep-context",
		"REQ-grep-function",
		"REQ-grep-function-context",
		"REQ-grep-file-result",
	)

	// 1. SplitLines: empty -> nil; trailing LF creates NO extra line; CR retained; unterminated final line has HasFinalLF=false.
	if got := grep.SplitLines(nil); len(got) != 0 {
		t.Fatalf("SplitLines(nil) = %+v, want empty", got)
	}
	lines := grep.SplitLines([]byte("a\r\nb\nc"))
	if len(lines) != 3 ||
		lines[0].Text != "a\r" || !lines[0].HasFinalLF ||
		lines[1].Text != "b" || !lines[1].HasFinalLF ||
		lines[2].Text != "c" || lines[2].HasFinalLF {
		t.Fatalf("unexpected SplitLines: %+v", lines)
	}
	linesTerm := grep.SplitLines([]byte("a\nb\n"))
	if len(linesTerm) != 2 {
		t.Fatalf("SplitLines('a\\nb\\n') created phantom line: %+v", linesTerm)
	}

	// 2. Before/After context merges touching ranges, emits each line once, and tracks Group/GroupStart.
	src := "1\n2\nhitA\n4\nhitB\n6\n7\n8\nhitC\n10\n"
	res, err := searchSingleBlob(t, src, func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Expr = grep.Atom{Pattern: "hit"}
		o.BeforeContext = 1
		o.AfterContext = 1
	})
	if err != nil || len(res.Files) != 1 {
		t.Fatalf("Search(context): (%+v, %v)", res, err)
	}
	got := res.Files[0].Lines
	// Group 0: 2(ctx), 3(match), 4(ctx), 5(match), 6(ctx); Group 1: 8(ctx), 9(match), 10(ctx).
	wantLines := []int{2, 3, 4, 5, 6, 8, 9, 10}
	wantGroups := []int{0, 0, 0, 0, 0, 1, 1, 1}
	if len(got) != len(wantLines) {
		t.Fatalf("got %d records %+v, want %v", len(got), got, wantLines)
	}
	for i := range wantLines {
		if got[i].Line != wantLines[i] || got[i].Group != wantGroups[i] {
			t.Fatalf("record %d = (line=%d, group=%d), want (line=%d, group=%d)", i, got[i].Line, got[i].Group, wantLines[i], wantGroups[i])
		}
	}
	if !got[0].GroupStart || got[1].GroupStart || !got[5].GroupStart {
		t.Fatalf("unexpected GroupStart flags: %+v", got)
	}

	// 3. ShowFunction (-p) default fallback ([A-Za-z_$]) and custom Funcname pattern.
	fnSrc := "// file header\n\n// doc1\n// doc2\nfunc alpha() {\n\tx := 1\n\tneedle := 2\n\t_ = x + needle\n}\n\n\nfunc beta() {\n\tz := 3\n}\n"
	resP, err := searchSingleBlob(t, fnSrc, func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Expr = grep.Atom{Pattern: "needle :="}
		o.ShowFunction = true
	})
	if err != nil || len(resP.Files) != 1 {
		t.Fatalf("Search(-p): (%+v, %v)", resP, err)
	}
	if len(resP.Files[0].Lines) != 2 ||
		resP.Files[0].Lines[0].Kind != grep.LineFunctionHeading || resP.Files[0].Lines[0].Line != 5 ||
		resP.Files[0].Lines[1].Kind != grep.LineMatch || resP.Files[0].Lines[1].Line != 7 {
		t.Fatalf("unexpected -p records: %+v", resP.Files[0].Lines)
	}

	// 4. FunctionContext (-W): rewinds across contiguous preceding comment lines (3, 4) stopping at blank line 2,
	// includes function body through line 9, and stops before trailing blank lines (10, 11) + next function heading (12)!
	resW, err := searchSingleBlob(t, fnSrc, func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Expr = grep.Atom{Pattern: "needle :="}
		o.FunctionContext = true
	})
	if err != nil || len(resW.Files) != 1 {
		t.Fatalf("Search(-W): (%+v, %v)", resW, err)
	}
	var wLineNos []int
	for _, lr := range resW.Files[0].Lines {
		wLineNos = append(wLineNos, lr.Line)
	}
	wantW := []int{3, 4, 5, 6, 7, 8, 9}
	if len(wLineNos) != len(wantW) {
		t.Fatalf("-W line numbers = %v, want %v", wLineNos, wantW)
	}
	for i := range wantW {
		if wLineNos[i] != wantW[i] {
			t.Fatalf("-W line[%d] = %d, want %d (all=%v)", i, wLineNos[i], wantW[i], wLineNos)
		}
	}
	if resW.Files[0].Lines[2].Kind != grep.LineFunctionHeading {
		t.Fatalf("line 5 kind = %v, want LineFunctionHeading", resW.Files[0].Lines[2].Kind)
	}

	// Custom Funcname pattern (`def ` in ERE).
	pySrc := "# top\ndef custom_fn():\n    pass\n    hit_here()\n"
	resCustom, err := searchSingleBlob(t, pySrc, func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Compiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
		o.Expr = grep.Atom{Pattern: "hit_here"}
		o.ShowFunction = true
		o.Funcname = opt.Of(content.FuncnamePattern{
			Pattern: "^def ",
			Dialect: regex.DialectERE,
		})
	})
	if err != nil || len(resCustom.Files) != 1 || resCustom.Files[0].Lines[0].Line != 2 {
		t.Fatalf("custom Funcname -p = (%+v, %v)", resCustom, err)
	}

	// POSIX Funcname with nil Compiler must fail honestly with both diff.ErrCapabilityUnavailable and regex.ErrCapabilityUnavailable rather than silently substituting Go RE2.
	if _, err := searchSingleBlob(t, pySrc, func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Compiler = nil
		o.Expr = grep.Atom{Pattern: "hit_here"}
		o.ShowFunction = true
		o.Funcname = opt.Of(content.FuncnamePattern{
			Pattern: "^def ",
			Dialect: regex.DialectERE,
		})
	}); !errors.Is(err, diff.ErrCapabilityUnavailable) || !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("POSIX Funcname without Compiler = %v, want diff & regex ErrCapabilityUnavailable", err)
	}

	// DialectGo and DialectFixed Funcname work with nil Compiler (or a POSIX-only Compiler) via shipped fallbacks.
	resGoFn, err := searchSingleBlob(t, pySrc, func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Expr = grep.Atom{Pattern: "hit_here"}
		o.ShowFunction = true
		o.Funcname = opt.Of(content.FuncnamePattern{
			Pattern: "^def ",
			Dialect: regex.DialectGo,
		})
	})
	if err != nil || len(resGoFn.Files) != 1 || resGoFn.Files[0].Lines[0].Line != 2 {
		t.Fatalf("DialectGo Funcname -p = (%+v, %v)", resGoFn, err)
	}
	resFixedFn, err := searchSingleBlob(t, pySrc, func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Compiler = regex.NewRouter(map[regex.Dialect]regex.Compiler{regex.DialectFixed: regex.NewFixedCompiler()}, nil)
		o.Expr = grep.Atom{Pattern: "hit_here"}
		o.ShowFunction = true
		o.Funcname = opt.Of(content.FuncnamePattern{
			Pattern: "def ",
			Dialect: regex.DialectFixed,
		})
	})
	if err != nil || len(resFixedFn.Files) != 1 || resFixedFn.Files[0].Lines[0].Line != 2 {
		t.Fatalf("DialectFixed Funcname -p = (%+v, %v)", resFixedFn, err)
	}

	// Runtime Funcname matcher failures wrap into *grep.EngineFailedError / *grep.PatternTooCostlyError with Path and Line.
	_, err = searchSingleBlob(t, pySrc, func(o *grep.Options) {
		o.Dialect = regex.DialectFixed
		o.Expr = grep.Atom{Pattern: "hit_here"}
		o.ShowFunction = true
		o.Compiler = regex.NewRouter(map[regex.Dialect]regex.Compiler{
			regex.DialectFixed: regex.NewFixedCompiler(),
			regex.DialectERE: regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
				return regex.Serialize(&runtimeFaultFuncMatcher{}), nil
			}),
		}, nil)
		o.Funcname = opt.Of(content.FuncnamePattern{
			Pattern: "^def ",
			Dialect: regex.DialectERE,
		})
	})
	var fnEngErr *grep.EngineFailedError
	if !errors.Is(err, grep.ErrEngineFailed) || !errors.As(err, &fnEngErr) ||
		fnEngErr.Origin != "funcname" || fnEngErr.Dialect != regex.DialectERE || fnEngErr.Path != "f.txt" || fnEngErr.Line != 3 {
		t.Fatalf("runtime Funcname failure = %v (%+v), want *grep.EngineFailedError at f.txt:3 from funcname", err, fnEngErr)
	}
}

type runtimeFaultFuncMatcher struct{}

func (*runtimeFaultFuncMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{Ranges: true, Captures: true, SubjectContext: true, ConcurrentSafe: true}
}

func (*runtimeFaultFuncMatcher) Search(_ context.Context, _ regex.Request) (regex.Match, error) {
	return regex.Match{}, &regex.EngineFailedError{Engine: "stub", Dialect: regex.DialectERE, Detail: "boom"}
}

func TestSplitLinesRoundTripRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		data := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, "data")
		lines := grep.SplitLines(data)
		if len(data) == 0 {
			if len(lines) != 0 {
				rt.Fatalf("non-empty lines for empty data: %+v", lines)
			}
			return
		}
		var reconstructed bytes.Buffer
		for i, l := range lines {
			if l.Number != i+1 {
				rt.Fatalf("line number %d != %d", l.Number, i+1)
			}
			if bytes.IndexByte(l.Bytes, '\n') >= 0 {
				rt.Fatalf("line %d retained LF byte: %q", l.Number, l.Bytes)
			}
			reconstructed.Write(l.Bytes)
			if l.HasFinalLF {
				reconstructed.WriteByte('\n')
			} else if i != len(lines)-1 {
				rt.Fatalf("non-final line %d missing HasFinalLF", l.Number)
			}
		}
		if !bytes.Equal(reconstructed.Bytes(), data) {
			rt.Fatalf("roundtrip mismatch: got %q, want %q", reconstructed.Bytes(), data)
		}
	})
}
