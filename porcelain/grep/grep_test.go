package grep_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/grep"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestValidationPrecedenceBinaryTextconvAllMatchLimitsStreamAndCompatible(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-grep-inputs",
		"REQ-grep-textconv",
		"REQ-grep-binary",
		"REQ-grep-binary-mode",
		"REQ-grep-all-match",
		"REQ-grep-compatible-context",
		"REQ-grep-compatible-matches",
		"REQ-grep-compatible-mechanism",
		"REQ-grep-compatible-errors",
		"REQ-grep-size",
		"REQ-grep-count-bound",
		"REQ-grep-workers",
		"REQ-grep-order",
		"REQ-grep-stream",
		"REQ-grep-file-result",
		"REQ-grep-quiet",
		"REQ-grep-options",
		"REQ-grep-readonly",
		"REQ-grep-outcomes",
		"REQ-grep-read-errors",
		"REQ-grep-precedence",
		"REQ-grep-live",
		"REQ-grep-cancel",
		"REQ-grep-terminal",
		"REQ-grep-finite",
	)
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	b1 := store.putBlob(t, []byte("alpha\nbeta\n"))
	tr := store.putTree(t, treeEntrySpec{name: "a.txt", mode: object.ModeRegular, target: b1})

	// 1. REQ-grep-precedence on already-cancelled context:
	//    invalid options -> invalid pattern -> initial CanceledError.
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	badOpts := grep.DefaultOptions() // Source.Kind == 0, Expr == nil
	if _, err := grep.Search(cancCtx, badOpts); !errors.Is(err, grep.ErrInvalidOptions) {
		t.Fatalf("invalid options on cancelled ctx = %v, want ErrInvalidOptions", err)
	}

	badPatOpts := grep.DefaultOptions()
	badPatOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: tr, Name: "HEAD"}}}
	badPatOpts.Expr = grep.Atom{Pattern: "[unclosed"}
	if _, err := grep.Search(cancCtx, badPatOpts); !errors.Is(err, grep.ErrInvalidPattern) {
		t.Fatalf("invalid pattern on cancelled ctx = %v, want ErrInvalidPattern", err)
	}

	validOpts := badPatOpts
	validOpts.Expr = grep.Atom{Pattern: "alpha"}
	if _, err := grep.Search(cancCtx, validOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("valid search on cancelled ctx = %v, want context.Canceled", err)
	}

	// Invalid Funcname (empty Pattern == "", trailing negated "!x", or syntax error) fails with grep.ErrInvalidPattern ahead of cancelled ctx!
	for _, badPat := range []string{"", "!negated", "[unclosed"} {
		badFnOpts := validOpts
		badFnOpts.Funcname = opt.Of(content.FuncnamePattern{Pattern: badPat, Dialect: regex.DialectGo})
		if _, err := grep.Search(cancCtx, badFnOpts); !errors.Is(err, grep.ErrInvalidPattern) || !errors.Is(err, regex.ErrInvalidPattern) {
			t.Fatalf("Funcname(%q) on cancelled ctx in Search = %v, want grep.ErrInvalidPattern", badPat, err)
		}
		badFnComp := grep.DefaultCompatibleOptions()
		badFnComp.Options = badFnOpts
		if _, err := grep.SearchCompatible(cancCtx, badFnComp); !errors.Is(err, grep.ErrInvalidPattern) || !errors.Is(err, regex.ErrInvalidPattern) {
			t.Fatalf("Funcname(%q) on cancelled ctx in SearchCompatible = %v, want grep.ErrInvalidPattern", badPat, err)
		}
	}

	// Conflicting option combinations fail as ErrInvalidOptions (REQ-grep-options).
	for _, mutate := range []func(*grep.Options){
		func(o *grep.Options) { o.MaxFileBytes = -2 },
		func(o *grep.Options) { o.MaxCount = -2 },
		func(o *grep.Options) { o.MaxDepth = -2 },
		func(o *grep.Options) { o.BeforeContext = -1 },
		func(o *grep.Options) { o.AfterContext = -1 },
		func(o *grep.Options) { o.Workers = -1 },
		func(o *grep.Options) { o.Binary = grep.BinaryHandling(99) },
		func(o *grep.Options) { o.Ignore = grep.IgnoreMode(99) },
		func(o *grep.Options) { o.Ignore = grep.IgnoreStandard }, // invalid on SourceTree
		func(o *grep.Options) { o.Expr = nil },
		func(o *grep.Options) { o.Untracked = true }, // invalid on SourceTree
	} {
		cp := validOpts
		mutate(&cp)
		if _, err := grep.Search(ctx, cp); !errors.Is(err, grep.ErrInvalidOptions) {
			t.Fatalf("expected ErrInvalidOptions for %+v, got %v", cp, err)
		}
	}

	// 2. Binary classification & BinaryHandling modes + AllowTextconv (REQ-grep-binary, REQ-grep-binary-mode, REQ-grep-textconv).
	binBlob := store.putBlob(t, []byte("header\x00hit1\nhit2\n"))
	binTree := store.putTree(t, treeEntrySpec{name: "doc.bin", mode: object.ModeRegular, target: binBlob})

	// BinaryDefault: reports Matched=true, SelectedLineCount=2, Binary=true, and withholds Lines!
	binOpts := grep.DefaultOptions()
	binOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: binTree, Name: "HEAD"}}}
	binOpts.Dialect = regex.DialectFixed
	binOpts.Expr = grep.Atom{Pattern: "hit"}
	resBinDef, err := grep.Search(ctx, binOpts)
	if err != nil || len(resBinDef.Files) != 1 || !resBinDef.Files[0].Binary ||
		resBinDef.Files[0].SelectedLineCount != 2 || len(resBinDef.Files[0].Lines) != 0 {
		t.Fatalf("BinaryDefault = (%+v, %v)", resBinDef, err)
	}

	// BinarySkip (-I): skips binary file as non-matching.
	binSkipOpts := binOpts
	binSkipOpts.Binary = grep.BinarySkip
	resBinSkip, err := grep.Search(ctx, binSkipOpts)
	if err != nil || len(resBinSkip.Files) != 0 {
		t.Fatalf("BinarySkip = (%+v, %v), want 0 files", resBinSkip, err)
	}

	// BinaryText (-a): emits line records even on NUL-containing content.
	binTextOpts := binOpts
	binTextOpts.Binary = grep.BinaryText
	resBinText, err := grep.Search(ctx, binTextOpts)
	if err != nil || len(resBinText.Files) != 1 || len(resBinText.Files[0].Lines) != 2 {
		t.Fatalf("BinaryText = (%+v, %v)", resBinText, err)
	}

	// AllowTextconv converts binary bytes, bypasses raw binary check, preserves original ObjectID & Textconv=true,
	// and enforces MaxFileBytes on converted output too!
	tcOpts := binOpts
	tcOpts.AllowTextconv = true
	tcOpts.ProfileResolver = content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{
			Name:             "custom",
			Binary:           diff.BinaryBinary,
			TextconvIdentity: "v1",
			Textconv: func(_ context.Context, in content.TextconvInput) ([]byte, error) {
				if in.SideID != binBlob.ID() {
					return nil, fmt.Errorf("unexpected SideID %s", in.SideID)
				}
				return []byte("converted hit line\n"), nil
			},
		}, nil
	})
	resTC, err := grep.Search(ctx, tcOpts)
	if err != nil || len(resTC.Files) != 1 || !resTC.Files[0].Textconv || resTC.Files[0].Binary ||
		resTC.Files[0].Source.ObjectID != binBlob.ID() || len(resTC.Files[0].Lines) != 1 {
		t.Fatalf("AllowTextconv = (%+v, %v)", resTC, err)
	}
	tcTooBig := tcOpts
	tcTooBig.MaxFileBytes = int64(len("header\x00hit1\nhit2\n")) // raw fits (17 bytes), converted (19 bytes) exceeds!
	var szErr *grep.SizeExceededError
	if _, err := grep.Search(ctx, tcTooBig); !errors.Is(err, grep.ErrSizeExceeded) || !errors.As(err, &szErr) || !szErr.Textconv {
		t.Fatalf("AllowTextconv MaxFileBytes = %v (%+v), want Textconv SizeExceededError", err, szErr)
	}

	// 3. AllMatch (REQ-grep-all-match): checks top-level OR operands BEFORE Invert across lines of the file.
	bBoth := store.putBlob(t, []byte("has_a\nhas_b\nother\n"))
	bOnlyA := store.putBlob(t, []byte("has_a\nother\n"))
	amTree := store.putTree(t,
		treeEntrySpec{name: "both.txt", mode: object.ModeRegular, target: bBoth},
		treeEntrySpec{name: "only_a.txt", mode: object.ModeRegular, target: bOnlyA},
	)
	amOpts := grep.DefaultOptions()
	amOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: amTree, Name: "HEAD"}}}
	amOpts.Dialect = regex.DialectFixed
	amOpts.AllMatch = true
	amOpts.Invert = true
	amOpts.Expr = grep.Or{Left: grep.Atom{Pattern: "has_a"}, Right: grep.Atom{Pattern: "has_b"}}
	resAM, err := grep.Search(ctx, amOpts)
	if err != nil || len(resAM.Files) != 1 || resAM.Files[0].Path != "both.txt" ||
		resAM.Files[0].SelectedLineCount != 1 || resAM.Files[0].Lines[0].Line != 3 {
		t.Fatalf("AllMatch + Invert = (%+v, %v)", resAM, err)
	}

	// 4. MaxCount: 0 selects nothing (CountLimited=true when a hit existed), >0 retains trailing context & reports CountLimited.
	mcBlob := store.putBlob(t, []byte("hit1\nctx2\nhit3\n"))
	mcTree := store.putTree(t, treeEntrySpec{name: "m.txt", mode: object.ModeRegular, target: mcBlob})
	mcOpts := grep.DefaultOptions()
	mcOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: mcTree, Name: "HEAD"}}}
	mcOpts.Dialect = regex.DialectFixed
	mcOpts.Expr = grep.Atom{Pattern: "hit"}
	mcOpts.MaxCount = 1
	mcOpts.AfterContext = 1
	resMC, err := grep.Search(ctx, mcOpts)
	if err != nil || len(resMC.Files) != 1 || !resMC.Files[0].CountLimited ||
		resMC.Files[0].SelectedLineCount != 1 || len(resMC.Files[0].Lines) != 2 ||
		resMC.Files[0].Lines[1].Kind != grep.LineContext {
		t.Fatalf("MaxCount=1 + AfterContext=1 = (%+v, %v)", resMC, err)
	}
	mcZero := mcOpts
	mcZero.MaxCount = 0
	resZero, err := grep.Search(ctx, mcZero)
	if err != nil || len(resZero.Files) != 0 {
		t.Fatalf("MaxCount=0 = (%+v, %v), want 0 matched files", resZero, err)
	}

	// 5. ReadError & CanceledError retain yielded Prefix and Stream is terminal after failure/close (REQ-grep-read-errors, REQ-grep-cancel, REQ-grep-terminal).
	missingID, _ := object.ParseID(object.SHA1, strings.Repeat("f", 40))
	partialTree := store.putTree(t,
		treeEntrySpec{name: "01_ok.txt", mode: object.ModeRegular, target: b1},
		treeEntrySpec{name: "02_missing.txt", mode: object.ModeRegular, id: missingID},
		treeEntrySpec{name: "03_after.txt", mode: object.ModeRegular, target: b1},
	)
	pOpts := grep.DefaultOptions()
	pOpts.Source = grep.Source{
		Kind:         grep.SourceTree,
		Trees:        []grep.TreeOperand{{Tree: partialTree, Name: "HEAD"}},
		ObjectReader: store,
	}
	pOpts.Workers = 1
	pOpts.Dialect = regex.DialectFixed
	pOpts.Expr = grep.Atom{Pattern: "alpha"}

	var rErr *grep.ReadError
	_, err = grep.Search(ctx, pOpts)
	if !errors.Is(err, object.ErrNotFound) || !errors.As(err, &rErr) {
		t.Fatalf("partial read failure = %v, want ReadError wrapping ErrNotFound", err)
	}
	if len(rErr.Prefix) != 1 || rErr.Prefix[0].Path != "01_ok.txt" {
		t.Fatalf("ReadError.Prefix = %+v, want [01_ok.txt]", rErr.Prefix)
	}

	// Stream bounded memory & Stream.Next cancellation race (when events holds a task and jobs is full):
	// OpenStream does not accumulate yielded FileResults internally, and cancelling while worker is busy
	// unblocks Next() promptly without deadlocking; meanwhile Search retains an unmutated Prefix even when
	// EventSink mutates its yielded slice in place!
	manySpecs := make([]treeEntrySpec, 0, 8)
	for i := range 8 {
		manySpecs = append(manySpecs, treeEntrySpec{
			name:   fmt.Sprintf("f%02d.txt", i),
			mode:   object.ModeRegular,
			target: b1,
		})
	}
	manyTree := store.putTree(t, manySpecs...)
	firstDone := make(chan struct{})
	releaseWorker := make(chan struct{})
	fileCalls := 0
	raceMatcher := regex.NewBooleanMatcher(true, func(mCtx context.Context, subj string) (bool, error) {
		fileCalls++
		if fileCalls <= 2 { // 2 lines in f00.txt
			return strings.Contains(subj, "alpha"), nil
		}
		select {
		case <-firstDone:
		default:
			close(firstDone)
		}
		select {
		case <-mCtx.Done():
			return false, mCtx.Err()
		case <-releaseWorker:
			return false, nil
		}
	})
	raceCtx, cancelRace := context.WithCancel(ctx)
	raceOpts := grep.DefaultOptions()
	raceOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: manyTree, Name: "HEAD"}}}
	raceOpts.Workers = 1
	raceOpts.Expr = grep.Atom{Matcher: raceMatcher}
	raceStream, err := grep.OpenStream(raceCtx, raceOpts)
	if err != nil {
		t.Fatalf("OpenStream(race): %v", err)
	}
	firstRes, err := raceStream.Next()
	if err != nil || firstRes.Path != "f00.txt" {
		t.Fatalf("first Next = (%+v, %v), want f00.txt", firstRes, err)
	}
	<-firstDone
	cancelRace()
	close(releaseWorker)
	var cancErr *grep.CanceledError
	_, err = raceStream.Next()
	if !errors.Is(err, context.Canceled) || !errors.As(err, &cancErr) {
		t.Fatalf("Next after mid-stream cancel = %v, want CanceledError", err)
	}
	if len(cancErr.Prefix) != 0 {
		t.Fatalf("OpenStream CanceledError.Prefix = %+v, want empty (bounded-memory stream)", cancErr.Prefix)
	}
	_ = raceStream.Close()

	// Search with mutating EventSink retains unmutated Prefix on CanceledError!
	searchCtx, cancelSearch := context.WithCancel(ctx)
	defer cancelSearch()
	searchRaceOpts := grep.DefaultOptions()
	searchRaceOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: manyTree, Name: "HEAD"}}}
	searchRaceOpts.Workers = 1
	searchRaceOpts.Dialect = regex.DialectFixed
	searchRaceOpts.Expr = grep.Atom{Pattern: "alpha"}
	searchRaceOpts.EventSink = grep.EventSinkFunc(func(_ context.Context, res grep.FileResult) error {
		if res.Path == "f00.txt" {
			res.Lines[0].Bytes[0] = 'Z'
			return nil
		}
		cancelSearch()
		return context.Canceled
	})
	var searchCancErr *grep.CanceledError
	_, err = grep.Search(searchCtx, searchRaceOpts)
	if !errors.Is(err, context.Canceled) || !errors.As(err, &searchCancErr) {
		t.Fatalf("Search mid-cancel = %v, want CanceledError", err)
	}
	if len(searchCancErr.Prefix) != 1 || string(searchCancErr.Prefix[0].Lines[0].Bytes) != "alpha" {
		t.Fatalf("Search CanceledError.Prefix mutated or lost: %+v", searchCancErr.Prefix)
	}

	// Quiet short-circuits on "01_ok.txt" BEFORE reading "02_missing.txt"!
	qRes, err := grep.Quiet(ctx, pOpts)
	if err != nil || !qRes.Matched || !qRes.ShortCircuited || qRes.Exhausted {
		t.Fatalf("Quiet short-circuit = (%+v, %v)", qRes, err)
	}
	qNoOpts := validOpts
	qNoOpts.Expr = grep.Atom{Pattern: "absent"}
	qNoRes, err := grep.Quiet(ctx, qNoOpts)
	if err != nil || qNoRes.Matched || qNoRes.ShortCircuited || !qNoRes.Exhausted {
		t.Fatalf("Quiet exhaustive = (%+v, %v)", qNoRes, err)
	}

	// Stream terminal invariant after Close.
	st, err := grep.OpenStream(ctx, validOpts)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, nErr := st.Next(); !errors.Is(nErr, io.EOF) {
		t.Fatalf("Next after Close = %v, want io.EOF", nErr)
	}

	// 6. SearchCompatible:
	// - phantom line 3 on "a\nb\n" for "^$" (REQ-grep-compatible-context, REQ-grep-compatible-matches)
	// - ContinueOnReadError records broken file in Errors and continues to "03_after.txt" (REQ-grep-compatible-errors)!
	phBlob := store.putBlob(t, []byte("a\nb\n"))
	phTree := store.putTree(t, treeEntrySpec{name: "p.txt", mode: object.ModeRegular, target: phBlob})
	compOpts := grep.DefaultCompatibleOptions()
	compOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: phTree, Name: "HEAD"}}}
	compOpts.Dialect = regex.DialectERE
	compOpts.Compiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	compOpts.Expr = grep.Atom{Pattern: "^$"}
	compRes, err := grep.SearchCompatible(ctx, compOpts)
	if err != nil || len(compRes.Files) != 1 || compRes.Files[0].SelectedLineCount != 1 || compRes.Files[0].Lines[0].Line != 3 {
		t.Fatalf("SearchCompatible '^$' on 'a\\nb\\n' = (%+v, %v), want phantom line 3", compRes, err)
	}

	// ContinueOnReadError continues past "02_missing.txt" to match "03_after.txt".
	contOpts := grep.DefaultCompatibleOptions()
	contOpts.Source = pOpts.Source
	contOpts.Dialect = regex.DialectFixed
	contOpts.Expr = grep.Atom{Pattern: "alpha"}
	contRes, err := grep.SearchCompatible(ctx, contOpts)
	if err != nil {
		t.Fatalf("SearchCompatible(ContinueOnReadError): %v", err)
	}
	if len(contRes.Errors) != 1 || contRes.Errors[0].Path != "02_missing.txt" {
		t.Fatalf("SearchCompatible Errors = %+v, want [02_missing.txt]", contRes.Errors)
	}
	if len(contRes.Files) != 2 || contRes.Files[0].Path != "01_ok.txt" || contRes.Files[1].Path != "03_after.txt" {
		t.Fatalf("SearchCompatible Files = %+v, want [01_ok.txt, 03_after.txt]", contRes.Files)
	}

	// SearchCompatible remaining-buffer look-ahead & isolated-line matching:
	// 1) '\`bar' on "bar\nbar\n" matches BOTH lines 1 and 2 via remaining-buffer look-ahead + isolated-line match.
	// 2) Invert=true on 'foo\'' over "foo\nbar\n" selects ONLY line 2 ("bar").
	// 3) And('\`bar', 'bar') on "foo\nbar\n" selects line 2 ("bar").
	remBlob := store.putBlob(t, []byte("bar\nbar\n"))
	remTree := store.putTree(t, treeEntrySpec{name: "rem.txt", mode: object.ModeRegular, target: remBlob})
	remOpts := grep.DefaultCompatibleOptions()
	remOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: remTree, Name: "HEAD"}}}
	remOpts.Dialect = regex.DialectERE
	remOpts.Compiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	remOpts.Expr = grep.Atom{Pattern: "\\`bar"}
	remRes, err := grep.SearchCompatible(ctx, remOpts)
	if err != nil || len(remRes.Files) != 1 || remRes.Files[0].SelectedLineCount != 2 {
		t.Fatalf("SearchCompatible '\\`bar' on 'bar\\nbar\\n' = (%+v, %v), want 2 matched lines", remRes, err)
	}

	fbBlob := store.putBlob(t, []byte("foo\nbar\n"))
	fbTree := store.putTree(t, treeEntrySpec{name: "fb.txt", mode: object.ModeRegular, target: fbBlob})
	invEndOpts := remOpts
	invEndOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: fbTree, Name: "HEAD"}}}
	invEndOpts.Invert = true
	invEndOpts.Expr = grep.Atom{Pattern: `foo\'`}
	invEndRes, err := grep.SearchCompatible(ctx, invEndOpts)
	if err != nil || len(invEndRes.Files) != 1 || invEndRes.Files[0].SelectedLineCount != 1 || invEndRes.Files[0].Lines[0].Line != 2 {
		t.Fatalf("SearchCompatible Invert 'foo\\'' on 'foo\\nbar\\n' = (%+v, %v), want only line 2", invEndRes, err)
	}

	andAbsOpts := remOpts
	andAbsOpts.Source = invEndOpts.Source
	andAbsOpts.Expr = grep.And{Left: grep.Atom{Pattern: "\\`bar"}, Right: grep.Atom{Pattern: "bar"}}
	andAbsRes, err := grep.SearchCompatible(ctx, andAbsOpts)
	if err != nil || len(andAbsRes.Files) != 1 || andAbsRes.Files[0].SelectedLineCount != 1 || andAbsRes.Files[0].Lines[0].Line != 2 {
		t.Fatalf("SearchCompatible And('\\`bar', 'bar') on 'foo\\nbar\\n' = (%+v, %v), want line 2", andAbsRes, err)
	}

	// AllMatch: true disables buffer look-ahead so Or("a", "^$") on "a\n\nb\n" matches only real lines 1 and 2 (no phantom line 4)!
	allMatchBlob := store.putBlob(t, []byte("a\n\nb\n"))
	allMatchTree := store.putTree(t, treeEntrySpec{name: "am.txt", mode: object.ModeRegular, target: allMatchBlob})
	allMatchComp := grep.DefaultCompatibleOptions()
	allMatchComp.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: allMatchTree, Name: "HEAD"}}}
	allMatchComp.Compiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	allMatchComp.Dialect = regex.DialectERE
	allMatchComp.AllMatch = true
	allMatchComp.Expr = grep.Or{Left: grep.Atom{Pattern: "a"}, Right: grep.Atom{Pattern: "^$"}}
	allMatchRes, err := grep.SearchCompatible(ctx, allMatchComp)
	if err != nil || len(allMatchRes.Files) != 1 || allMatchRes.Files[0].SelectedLineCount != 2 {
		t.Fatalf("SearchCompatible AllMatch Or('a', '^$') = (%+v, %v), want SelectedLineCount=2", allMatchRes, err)
	}

	// 7. Options.Selector across Search, Quiet, OpenStream, and SearchCompatible (+ mutual exclusion):
	bSel1 := store.putBlob(t, []byte("needle\n"))
	bSel2 := store.putBlob(t, []byte("needle\n"))
	selTree := store.putTree(t,
		treeEntrySpec{name: "include.txt", mode: object.ModeRegular, target: bSel1},
		treeEntrySpec{name: "omit.txt", mode: object.ModeRegular, target: bSel2},
	)
	onlyInclude := diff.SelectorFunc(func(_ context.Context, in diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{Select: in.Path == "include.txt"}, nil
	})
	sOpts := grep.DefaultOptions()
	sOpts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: selTree, Name: "HEAD"}}}
	sOpts.Dialect = regex.DialectFixed
	sOpts.Expr = grep.Atom{Pattern: "needle"}
	sOpts.Selector = onlyInclude

	sRes, err := grep.Search(ctx, sOpts)
	if err != nil || len(sRes.Files) != 1 || sRes.Files[0].Path != "include.txt" {
		t.Fatalf("Search(Selector) = (%+v, %v), want [include.txt]", sRes, err)
	}
	qOpts := sOpts
	qOpts.Selector = diff.SelectorFunc(func(_ context.Context, _ diff.SelectInput) (diff.Selection, error) {
		return diff.Selection{Select: false}, nil
	})
	qSelRes, err := grep.Quiet(ctx, qOpts)
	if err != nil || qSelRes.Matched || !qSelRes.Exhausted {
		t.Fatalf("Quiet(empty Selector) = (%+v, %v), want Matched=false Exhausted=true", qSelRes, err)
	}
	cSelOpts := grep.DefaultCompatibleOptions()
	cSelOpts.Options = sOpts
	cSelRes, err := grep.SearchCompatible(ctx, cSelOpts)
	if err != nil || len(cSelRes.Files) != 1 || cSelRes.Files[0].Path != "include.txt" {
		t.Fatalf("SearchCompatible(Selector) = (%+v, %v), want [include.txt]", cSelRes, err)
	}
	psAny, _ := pathspec.New(pathspec.Spec{})
	bothOpts := sOpts
	bothOpts.Pathspec = opt.Of(psAny)
	if _, err := grep.OpenStream(cancCtx, bothOpts); !errors.Is(err, grep.ErrInvalidOptions) {
		t.Fatalf("OpenStream(Selector + Pathspec) = %v, want ErrInvalidOptions before ctx.Err()", err)
	}
}

func TestWorkerCountDeterminismRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		store := newMemObjectStore(object.SHA1)
		nFiles := rapid.IntRange(1, 12).Draw(rt, "nFiles")
		specs := make([]treeEntrySpec, 0, nFiles)
		for i := range nFiles {
			hasHit := rapid.Bool().Draw(rt, fmt.Sprintf("hit_%d", i))
			body := fmt.Sprintf("line1_%d\n", i)
			if hasHit {
				body += fmt.Sprintf("needle_%d\n", i)
			}
			b := store.putBlob(rt, []byte(body))
			specs = append(specs, treeEntrySpec{
				name:   fmt.Sprintf("f%02d.txt", i),
				mode:   object.ModeRegular,
				target: b,
			})
		}
		tr := store.putTree(rt, specs...)

		runWithWorkers := func(w int) []string {
			opts := grep.DefaultOptions()
			opts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: tr, Name: "HEAD"}}}
			opts.Dialect = regex.DialectFixed
			opts.Expr = grep.Atom{Pattern: "needle_"}
			opts.Workers = w
			res, err := grep.Search(ctx, opts)
			if err != nil {
				rt.Fatalf("Search(workers=%d): %v", w, err)
			}
			out := make([]string, len(res.Files))
			for i, f := range res.Files {
				out[i] = fmt.Sprintf("%s:%d", f.Path, f.Lines[0].Line)
			}
			return out
		}

		got1 := runWithWorkers(1)
		got4 := runWithWorkers(4)
		got0 := runWithWorkers(0)
		if !slices.Equal(got1, got4) || !slices.Equal(got1, got0) {
			rt.Fatalf("worker order mismatch: w1=%v w4=%v w0=%v", got1, got4, got0)
		}
	})
}

func TestPrefilterFuncnameMemoizationAndConcurrentProfiles(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-grep-function",
		"REQ-grep-go-regexp",
		"REQ-grep-all-match",
		"REQ-grep-workers",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	bMatch := store.putBlob(t, []byte("def handle_req():\n    ALPHA_TOKEN = 1\n    beta = 2\n"))
	bMiss := store.putBlob(t, []byte("def other():\n    gamma = 3\n"))
	bNonUTF8 := store.putBlob(t, []byte("prefix\xffsuffix\n"))

	specs := make([]treeEntrySpec, 0, 13)
	for i := range 6 {
		specs = append(specs,
			treeEntrySpec{name: fmt.Sprintf("m%02d.py", i), mode: object.ModeRegular, target: bMatch},
			treeEntrySpec{name: fmt.Sprintf("z%02d.py", i), mode: object.ModeRegular, target: bMiss},
		)
	}
	specs = append(specs, treeEntrySpec{name: "raw.bin", mode: object.ModeRegular, target: bNonUTF8})
	tr := store.putTree(t, specs...)

	var funcCompiles atomic.Int32
	baseComp := stdlib.NewCompiler(stdlib.Options{})
	countingComp := regex.CompilerFunc(func(cCtx context.Context, pattern string, cOpts regex.CompileOptions) (regex.Matcher, error) {
		if cOpts.Origin == "funcname" {
			funcCompiles.Add(1)
		}
		return baseComp.Compile(cCtx, pattern, cOpts)
	})

	opts := grep.DefaultOptions()
	opts.Source = grep.Source{Kind: grep.SourceTree, Trees: []grep.TreeOperand{{Tree: tr, Name: "HEAD"}}}
	opts.Dialect = regex.DialectGo
	opts.Expr = grep.Atom{Pattern: "ALPHA_[A-Z]+"}
	opts.ShowFunction = true
	opts.Workers = 4
	opts.Compiler = countingComp
	opts.ProfileResolver = content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{
			Name:   "py",
			Binary: diff.BinaryText,
			Funcname: content.FuncnamePattern{
				Pattern: "^def [a-z_]+",
				Dialect: regex.DialectGo,
			},
		}, nil
	})
	res, err := grep.Search(ctx, opts)
	if err != nil || len(res.Files) != 6 {
		t.Fatalf("Search(funcname memo) = (%d files, %v), want 6", len(res.Files), err)
	}
	if got := funcCompiles.Load(); got > 4 {
		t.Fatalf("funcname compiled %d times across 6 files, want cached (<= workers)", got)
	}

	// Shipped Go RE2 inline (?i), AllMatch prefilter, and raw non-UTF-8 fixed/Go patterns.
	inlineCaseOpts := grep.DefaultOptions()
	inlineCaseOpts.Source = opts.Source
	inlineCaseOpts.Dialect = regex.DialectGo
	inlineCaseOpts.Expr = grep.Atom{Pattern: "(?i)alpha_token"}
	icRes, err := grep.Search(ctx, inlineCaseOpts)
	if err != nil || len(icRes.Files) != 6 {
		t.Fatalf("Search(inline (?i)) = (%d files, %v), want 6", len(icRes.Files), err)
	}

	allMatchOpts := grep.DefaultOptions()
	allMatchOpts.Source = opts.Source
	allMatchOpts.Dialect = regex.DialectGo
	allMatchOpts.AllMatch = true
	allMatchOpts.Expr = grep.Or{
		Left:  grep.Atom{Pattern: "ALPHA_[A-Z]+"},
		Right: grep.Atom{Pattern: "NEVER_PRESENT"},
	}
	amRes, err := grep.Search(ctx, allMatchOpts)
	if err != nil || len(amRes.Files) != 0 {
		t.Fatalf("Search(AllMatch missing right operand) = (%d files, %v), want 0", len(amRes.Files), err)
	}

	nonUTF8Opts := grep.DefaultOptions()
	nonUTF8Opts.Source = opts.Source
	nonUTF8Opts.Binary = grep.BinaryText
	nonUTF8Opts.Dialect = regex.DialectFixed
	nonUTF8Opts.Expr = grep.Atom{Pattern: "\xffsuffix"}
	nuRes, err := grep.Search(ctx, nonUTF8Opts)
	if err != nil || len(nuRes.Files) != 1 || nuRes.Files[0].Path != "raw.bin" {
		t.Fatalf("Search(non-UTF8 fixed) = (%+v, %v), want [raw.bin]", nuRes.Files, err)
	}
}
