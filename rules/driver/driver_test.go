package driver_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestResolveDriverAttrAndSelectionPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-attribute",
		"REQ-patch-driver-values",
		"REQ-patch-driver-select",
	)

	custom := map[string]driver.Driver{
		"mycustom": {
			Name:      "mycustom",
			Binary:    diff.BinaryText,
			Algorithm: lines.Patience(),
			Funcname:  content.FuncnamePattern{Pattern: "^custom_fn", Dialect: regex.DialectBRE},
		},
	}

	// Set -> BinaryText ("text")
	if d := driver.ResolveAttr(attr.SetState(), custom); d.Binary != diff.BinaryText || d.Name != "text" {
		t.Fatalf("unexpected set driver: %+v", d)
	}
	if d := driver.ResolveAttr(attr.ValueState("true"), custom); d.Binary != diff.BinaryText || d.Name != "text" {
		t.Fatalf("unexpected diff=true driver: %+v", d)
	}

	// Unset -> BinaryBinary ("binary")
	if d := driver.ResolveAttr(attr.UnsetState(), custom); d.Binary != diff.BinaryBinary || d.Name != "binary" {
		t.Fatalf("unexpected unset driver: %+v", d)
	}
	if d := driver.ResolveAttr(attr.ValueState("false"), custom); d.Binary != diff.BinaryBinary || d.Name != "binary" {
		t.Fatalf("unexpected diff=false driver: %+v", d)
	}

	// Configured custom driver.
	if d := driver.ResolveAttr(attr.ValueState("mycustom"), custom); d.Name != "mycustom" || d.Funcname.Pattern != "^custom_fn" {
		t.Fatalf("unexpected custom driver: %+v", d)
	}

	// Built-in driver fallback.
	if d := driver.ResolveAttr(attr.ValueState("golang"), custom); d.Name != "golang" || d.Funcname.Pattern == "" {
		t.Fatalf("unexpected golang built-in driver: %+v", d)
	}

	// Unknown driver name -> Default ("default", BinaryAuto).
	if d := driver.ResolveAttr(attr.ValueState("no_such_driver"), custom); d.Name != "default" || d.Binary != diff.BinaryAuto {
		t.Fatalf("unexpected unknown driver fallback: %+v", d)
	}

	// Unspecified -> Default.
	if d := driver.ResolveAttr(attr.UnspecifiedState(), custom); d.Name != "default" || d.Binary != diff.BinaryAuto {
		t.Fatalf("unexpected unspecified driver: %+v", d)
	}

	// ResolveEffectiveFuncname prefers explicit > oldDriver > newDriver (REQ-patch-driver-select).
	goDrv, _ := driver.BuiltinDriver("golang")
	pyDrv, _ := driver.BuiltinDriver("python")
	defDrv := driver.Default()

	fp, ok := driver.ResolveEffectiveFuncname(nil, goDrv, pyDrv)
	if !ok || fp.Pattern != goDrv.Funcname.Pattern {
		t.Fatalf("expected oldDriver funcname to win, got %+v", fp)
	}
	fp, ok = driver.ResolveEffectiveFuncname(nil, defDrv, pyDrv)
	if !ok || fp.Pattern != pyDrv.Funcname.Pattern {
		t.Fatalf("expected newDriver funcname when oldDriver has none, got %+v", fp)
	}
	if _, ok = driver.ResolveEffectiveFuncname(nil, defDrv, defDrv); ok {
		t.Fatal("expected no funcname when neither driver specifies one")
	}
	explicitFP := content.FuncnamePattern{Pattern: "^explicit", Dialect: regex.DialectERE}
	fp, ok = driver.ResolveEffectiveFuncname(&explicitFP, goDrv, pyDrv)
	if !ok || fp.Pattern != "^explicit" {
		t.Fatalf("expected explicit funcname to win, got %+v", fp)
	}
}

func TestResolverAdapterCapabilities(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-attribute",
		"REQ-patch-driver-select",
		"REQ-patch-driver-permission",
	)
	ctx := context.Background()

	// Nil *Resolver returns defaults safely.
	var nilRes *driver.Resolver
	if drv, err := nilRes.ResolveDriver(ctx, "a.go"); err != nil || drv.Name != "default" {
		t.Fatalf("nilRes.ResolveDriver = (%+v, %v)", drv, err)
	}
	if bm, err := nilRes.ResolveBinaryMode(ctx, "a.go"); err != nil || bm != diff.BinaryAuto {
		t.Fatalf("nilRes.ResolveBinaryMode = (%v, %v)", bm, err)
	}

	// Defensive cloning of Drivers map and ExplicitDriver pointer in NewResolver.
	driversMap := map[string]driver.Driver{
		"pdf": {
			Name:            "pdf",
			Binary:          diff.BinaryBinary,
			TextconvCommand: "pdf2txt",
			CacheTextconv:   true,
		},
	}
	ar := &mapAttrReader{
		attrs: map[string]attr.State{
			"doc.pdf:diff":   attr.ValueState("pdf"),
			"force.txt:diff": attr.SetState(),
			"force.bin:diff": attr.UnsetState(),
		},
	}
	res := driver.NewResolver(driver.ResolverOptions{
		AttrReader:                ar,
		Drivers:                   driversMap,
		RequiresProgramPermission: true,
		TextConverter: driver.TextConverterFunc(func(_ context.Context, in driver.TextconvInput) ([]byte, []byte, error) {
			return append([]byte("TXT:"), in.Content...), nil, nil
		}),
	})
	delete(driversMap, "pdf")

	prof, err := res.ResolveProfile(ctx, "doc.pdf")
	if err != nil || prof.Name != "pdf" || prof.TextconvIdentity != "pdf\x00pdf2txt" || prof.Textconv == nil {
		t.Fatalf("ResolveProfile(doc.pdf) = (%+v, %v)", prof, err)
	}
	if _, err := prof.Textconv(ctx, content.TextconvInput{Path: "doc.pdf", Content: []byte("raw")}); !errors.Is(err, driver.ErrProgramRefused) {
		t.Fatalf("expected ErrProgramRefused without permission, got %v", err)
	}
	out, err := prof.Textconv(ctx, content.TextconvInput{Path: "doc.pdf", Content: []byte("raw"), AllowProgramExec: true})
	if err != nil || string(out) != "TXT:raw" {
		t.Fatalf("expected textconv output with AllowProgramExec=true, got (%q, %v)", out, err)
	}

	if bm, err := res.ResolveBinaryMode(ctx, "force.txt"); err != nil || bm != diff.BinaryText {
		t.Fatalf("ResolveBinaryMode(force.txt) = (%v, %v)", bm, err)
	}
	if bm, err := res.ResolveBinaryMode(ctx, "force.bin"); err != nil || bm != diff.BinaryBinary {
		t.Fatalf("ResolveBinaryMode(force.bin) = (%v, %v)", bm, err)
	}
	if bm, err := res.ResolveBinaryMode(ctx, "other.c"); err != nil || bm != diff.BinaryAuto {
		t.Fatalf("ResolveBinaryMode(other.c) = (%v, %v)", bm, err)
	}

	expRes := driver.NewResolver(driver.ResolverOptions{
		AttrReader:     ar,
		ExplicitDriver: opt.Of(driver.Driver{Name: "forced", Binary: diff.BinaryBinary}),
	})
	if drv, err := expRes.ResolveDriver(ctx, "force.txt"); err != nil || drv.Name != "forced" || drv.Binary != diff.BinaryBinary {
		t.Fatalf("ExplicitDriver ResolveDriver = (%+v, %v)", drv, err)
	}
}

func TestAttributeRulesUnavailablePropagation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-attribute",
		"REQ-line-diff-attribute-error",
	)
	ctx := context.Background()

	ar := &mapAttrReader{
		attrs: map[string]attr.State{
			"binary.dat": attr.UnsetState(),
		},
	}

	binOpts := content.DefaultOptions()
	binOpts.OldPath = "binary.dat"
	binOpts.NewPath = "binary.dat"
	binOpts.Profiles = driver.NewResolver(driver.ResolverOptions{AttrReader: ar})
	cdBin, err := content.Bytes(ctx, []byte("old\n"), []byte("new\n"), binOpts)
	if err != nil || !cdBin.Binary {
		t.Fatalf("Bytes(binary.dat) = (%+v, %v), want Binary=true", cdBin, err)
	}

	// Failing AttrReader wraps as attr.ErrUnavailable (*attr.UnavailableError) with Path and Cause.
	boom := errors.New("attr db corrupt")
	failAR := &mapAttrReader{err: boom}
	failOpts := content.DefaultOptions()
	failOpts.OldPath = "broken.c"
	failOpts.NewPath = "broken.c"
	failOpts.Profiles = driver.NewResolver(driver.ResolverOptions{AttrReader: failAR})
	_, err = content.Bytes(ctx, []byte("a\n"), []byte("b\n"), failOpts)
	if !errors.Is(err, attr.ErrUnavailable) || !errors.Is(err, boom) {
		t.Fatalf("Bytes(failAR) = %v, want attr.ErrUnavailable + boom", err)
	}
	var attrErr *attr.UnavailableError
	if !errors.As(err, &attrErr) || attrErr.Path != "broken.c" {
		t.Fatalf("expected UnavailableError with Path=broken.c, got %+v", attrErr)
	}

	// Incomplete slice from AttrReader fails with attr.ErrUnavailable.
	shortAR := attr.ReaderFunc(func(_ context.Context, _ string, _ []string) ([]attr.State, error) {
		return nil, nil
	})
	shortOpts := content.DefaultOptions()
	shortOpts.OldPath = "short.c"
	shortOpts.NewPath = "short.c"
	shortOpts.Profiles = driver.NewResolver(driver.ResolverOptions{AttrReader: shortAR})
	if _, err = content.Bytes(ctx, []byte("a\n"), []byte("b\n"), shortOpts); !errors.Is(err, attr.ErrUnavailable) {
		t.Fatalf("Bytes(shortAR) = %v, want attr.ErrUnavailable", err)
	}
}

func TestTextconvDriverFuncnameAndIgnoreLines(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-textconv-classify",
		"REQ-line-diff-attribute",
		"REQ-line-diff-config",
		"REQ-patch-driver-select",
		"REQ-line-diff-function-pattern",
		"REQ-line-diff-ignore-patterns",
	)
	ctx := context.Background()

	// Textconv converts NUL-containing binary data into text and skips binary
	// classification on both raw and converted bytes (REQ-line-diff-textconv-classify).
	bOld := newTestBlob(object.SHA1, []byte("BIN\x00v1"))
	bNew := newTestBlob(object.SHA1, []byte("BIN\x00v2"))

	converter := driver.TextConverterFunc(func(_ context.Context, in driver.TextconvInput) ([]byte, []byte, error) {
		replaced := bytes.ReplaceAll(in.Content, []byte{0}, []byte(":"))
		return append(replaced, '\n'), nil, nil
	})
	attrs := &mapAttrReader{
		attrs: map[string]attr.State{
			"data.custom:diff": attr.ValueState("customdrv"),
		},
	}
	drivers := map[string]driver.Driver{
		"customdrv": {
			Name:            "customdrv",
			Binary:          diff.BinaryBinary,
			TextconvCommand: "custom-dump",
		},
	}

	tcOpts := content.DefaultOptions()
	tcOpts.AllowTextconv = true
	tcOpts.Profiles = driver.NewResolver(driver.ResolverOptions{
		AttrReader:    attrs,
		Drivers:       drivers,
		TextConverter: converter,
	})
	cd, err := content.Blobs(
		ctx,
		content.PresentBlobSide("data.custom", object.ModeRegular, bOld),
		content.PresentBlobSide("data.custom", object.ModeRegular, bNew),
		tcOpts,
	)
	if err != nil || cd.Binary || cd.LineDiff.AddedLines != 1 || cd.LineDiff.RemovedLines != 1 {
		t.Fatalf("expected textconv line diff with 1 add and 1 delete, got (%+v, %v)", cd, err)
	}

	// Built-in golang diff driver funcname + IgnoreLinePatterns (-I) + ConfiguredAlgorithm.
	goAttrs := &mapAttrReader{
		attrs: map[string]attr.State{
			"main.go:diff": attr.ValueState("golang"),
		},
	}
	oldGo := []byte("package main\n\nfunc Hello() {\n\t// comment 1\n\tprintln(1)\n\t// keep\n\tprintln(2)\n}\n")
	newGo := []byte("package main\n\nfunc Hello() {\n\t// comment 2\n\tprintln(1)\n\t// keep\n\tprintln(2)\n}\n")

	ignOpts := content.DefaultOptions()
	ignOpts.OldPath = "main.go"
	ignOpts.NewPath = "main.go"
	ignOpts.Profiles = driver.NewResolver(driver.ResolverOptions{AttrReader: goAttrs})
	ignOpts.IgnoreLinePatterns = []string{`^\t// comment`}
	ignOpts.RegexCompiler = testRegexCompiler{}
	ignOpts.ConfiguredAlgorithm = lines.Patience()

	cdIgnored, err := content.Bytes(ctx, oldGo, newGo, ignOpts)
	if err != nil || len(cdIgnored.LineDiff.Hunks) != 0 {
		t.Fatalf("expected all hunks suppressed by -I pattern, got (%+v, %v)", cdIgnored.LineDiff.Hunks, err)
	}

	newGoChanged := []byte("package main\n\nfunc Hello() {\n\tprintln(1)\n\tprintln(2)\n\tprintln(3)\n\tprintln(4)\n\tprintln(99)\n}\n")
	oldGoBase := []byte("package main\n\nfunc Hello() {\n\tprintln(1)\n\tprintln(2)\n\tprintln(3)\n\tprintln(4)\n\tprintln(5)\n}\n")
	funcOpts := content.DefaultOptions()
	funcOpts.OldPath = "main.go"
	funcOpts.NewPath = "main.go"
	funcOpts.Profiles = driver.NewResolver(driver.ResolverOptions{AttrReader: goAttrs})
	funcOpts.RegexCompiler = testRegexCompiler{}

	cdFunc, err := content.Bytes(ctx, oldGoBase, newGoChanged, funcOpts)
	if err != nil || len(cdFunc.LineDiff.Hunks) != 1 || cdFunc.LineDiff.Hunks[0].FunctionHeading != "func Hello() {" {
		t.Fatalf("expected hunk header %q, got (%+v, %v)", "func Hello() {", cdFunc.LineDiff.Hunks, err)
	}

	// Rename / two-path driver selection uses OldPath when present, whereas an absent old side
	// (or empty OldPath with non-empty NewPath in Bytes) selects NewPath's driver.
	algOld := []byte("U\na\na\na\n")
	algNew := []byte("a\na\na\nU\n")
	patDrv := driver.Driver{Name: "pat", Algorithm: lines.Patience()}
	patResolver := driver.NewResolver(driver.ResolverOptions{
		AttrReader: &mapAttrReader{
			attrs: map[string]attr.State{
				"new.pat:diff": attr.ValueState("pat"),
			},
		},
		Drivers: map[string]driver.Driver{"pat": patDrv},
	})

	renameOpts := content.DefaultOptions()
	renameOpts.OldPath = "old.txt"
	renameOpts.NewPath = "new.pat"
	renameOpts.Profiles = patResolver
	cdRenameBytes, err := content.Bytes(ctx, algOld, algNew, renameOpts)
	if err != nil || cdRenameBytes.LineDiff.AddedLines != 1 || cdRenameBytes.LineDiff.RemovedLines != 1 {
		t.Fatalf("rename old.txt -> new.pat in Bytes expected Myers +1/-1 from old.txt, got (%+v, %v)", cdRenameBytes.LineDiff, err)
	}

	newOnlyOpts := content.DefaultOptions()
	newOnlyOpts.NewPath = "new.pat"
	newOnlyOpts.Profiles = patResolver
	cdNewOnlyBytes, err := content.Bytes(ctx, algOld, algNew, newOnlyOpts)
	if err != nil || cdNewOnlyBytes.LineDiff.AddedLines != 3 || cdNewOnlyBytes.LineDiff.RemovedLines != 3 {
		t.Fatalf("single NewPath=new.pat in Bytes expected Patience +3/-3, got (%+v, %v)", cdNewOnlyBytes.LineDiff, err)
	}

	bAlgOld := newTestBlob(object.SHA1, algOld)
	bAlgNew := newTestBlob(object.SHA1, algNew)
	blobRenameOpts := content.DefaultOptions()
	blobRenameOpts.Profiles = patResolver
	cdRenameBlobs, err := content.Blobs(
		ctx,
		content.PresentBlobSide("old.txt", object.ModeRegular, bAlgOld),
		content.PresentBlobSide("new.pat", object.ModeRegular, bAlgNew),
		blobRenameOpts,
	)
	if err != nil || cdRenameBlobs.LineDiff.AddedLines != 1 || cdRenameBlobs.LineDiff.RemovedLines != 1 {
		t.Fatalf("rename old.txt -> new.pat in Blobs expected Myers +1/-1 from old.txt, got (%+v, %v)", cdRenameBlobs.LineDiff, err)
	}
}

func TestPropertyResolveDriverAndFuncnamePrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-attribute",
		"REQ-patch-driver-select",
	)

	builtins := driver.Builtins()
	rapid.Check(t, func(rt *rapid.T) {
		customName := rapid.StringMatching(`[a-z][a-z0-9_]{0,12}`).Draw(rt, "customName")
		customPat := rapid.StringMatching(`\^[a-z]{1,8}`).Draw(rt, "customPat")
		hasCustom := rapid.Bool().Draw(rt, "hasCustom")

		var configured map[string]driver.Driver
		if hasCustom {
			configured = map[string]driver.Driver{
				customName: {
					Name:     customName,
					Binary:   diff.BinaryText,
					Funcname: content.FuncnamePattern{Pattern: customPat, Dialect: regex.DialectBRE},
				},
			}
		}

		modeIdx := rapid.IntRange(0, 3).Draw(rt, "modeIdx")
		mode := []attr.Mode{
			attr.Unspecified,
			attr.Set,
			attr.Unset,
			attr.Value,
		}[modeIdx]

		builtinName := builtins[rapid.IntRange(0, len(builtins)-1).Draw(rt, "builtinIdx")].Name
		val := rapid.SampledFrom([]string{"true", "false", "", customName, builtinName, "unknown_drv_xyz"}).Draw(rt, "val")
		var state attr.State
		switch mode {
		case attr.Unspecified:
			state = attr.UnspecifiedState()
		case attr.Set:
			state = attr.SetState()
		case attr.Unset:
			state = attr.UnsetState()
		case attr.Value:
			state = attr.ValueState(val)
		}
		got := driver.ResolveAttr(state, configured)

		switch mode {
		case attr.Set:
			if got.Binary != diff.BinaryText {
				rt.Fatalf("attr.Set must yield BinaryText, got %+v", got)
			}
		case attr.Unset:
			if got.Binary != diff.BinaryBinary {
				rt.Fatalf("attr.Unset must yield BinaryBinary, got %+v", got)
			}
		case attr.Unspecified:
			if got.Name != "default" || got.Binary != diff.BinaryAuto {
				rt.Fatalf("attr.Unspecified must yield default auto driver, got %+v", got)
			}
		case attr.Value:
			switch val {
			case "true":
				if got.Binary != diff.BinaryText {
					rt.Fatalf("diff=true must yield BinaryText, got %+v", got)
				}
			case "false":
				if got.Binary != diff.BinaryBinary {
					rt.Fatalf("diff=false must yield BinaryBinary, got %+v", got)
				}
			case "":
				if got.Name != "default" || got.Binary != diff.BinaryAuto {
					rt.Fatalf("empty diff= must yield default auto driver, got %+v", got)
				}
			default:
				if hasCustom && val == customName {
					if got.Name != customName || got.Funcname.Pattern != customPat {
						rt.Fatalf("configured driver must override built-in/default, got %+v", got)
					}
				} else if b, ok := driver.BuiltinDriver(val); ok {
					if got.Name != b.Name || got.Funcname != b.Funcname {
						rt.Fatalf("built-in driver mismatch: got %+v, want %+v", got, b)
					}
				} else if got.Name != "default" || got.Binary != diff.BinaryAuto {
					rt.Fatalf("unknown driver must fall back to default auto, got %+v", got)
				}
			}
		}

		// ResolveEffectiveFuncname precedence: explicit > oldDrv > newDrv.
		oldHas := rapid.Bool().Draw(rt, "oldHas")
		newHas := rapid.Bool().Draw(rt, "newHas")
		expHas := rapid.Bool().Draw(rt, "expHas")
		var oldDrv, newDrv driver.Driver
		if oldHas {
			oldDrv.Funcname = content.FuncnamePattern{Pattern: "old_pat"}
		}
		if newHas {
			newDrv.Funcname = content.FuncnamePattern{Pattern: "new_pat"}
		}
		var expPtr *content.FuncnamePattern
		if expHas {
			exp := content.FuncnamePattern{Pattern: "exp_pat"}
			expPtr = &exp
		}
		fp, ok := driver.ResolveEffectiveFuncname(expPtr, oldDrv, newDrv)
		switch {
		case expHas:
			if !ok || fp.Pattern != "exp_pat" {
				rt.Fatalf("explicit funcname must win, got (%+v, %v)", fp, ok)
			}
		case oldHas:
			if !ok || fp.Pattern != "old_pat" {
				rt.Fatalf("old driver funcname must win when explicit is nil, got (%+v, %v)", fp, ok)
			}
		case newHas:
			if !ok || fp.Pattern != "new_pat" {
				rt.Fatalf("new driver funcname must win when explicit and old are empty, got (%+v, %v)", fp, ok)
			}
		default:
			if ok {
				rt.Fatalf("expected no funcname when all three are empty, got %+v", fp)
			}
		}
	})
}

func TestPureGoDriverTextconvWithoutProgramPermission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bOld := newTestBlob(object.SHA1, []byte("HDR\x00one"))
	bNew := newTestBlob(object.SHA1, []byte("HDR\x00two"))

	defOpts := driver.DefaultResolverOptions()
	if defOpts.AttrReader != nil || defOpts.TextConverter != nil {
		t.Fatalf("DefaultResolverOptions() = %+v, want zero options", defOpts)
	}

	pureConv := driver.TextConverterFunc(func(_ context.Context, in driver.TextconvInput) ([]byte, []byte, error) {
		out := append(bytes.ReplaceAll(in.Content, []byte{0}, []byte("=")), '\n')
		return out, []byte("v1:" + in.Path), nil
	})
	res := driver.NewResolver(driver.ResolverOptions{
		AttrReader: &mapAttrReader{
			attrs: map[string]attr.State{"blob.dat:diff": attr.ValueState("inproc")},
		},
		Drivers: map[string]driver.Driver{
			"inproc": {
				Name:             "inproc",
				Binary:           diff.BinaryBinary,
				Textconv:         pureConv,
				TextconvIdentity: "inproc-v1",
			},
		},
	})
	prof, err := res.ResolveProfile(ctx, "blob.dat")
	if err != nil {
		t.Fatalf("ResolveProfile: %v", err)
	}
	if prof.Textconv == nil || prof.TextconvIdentity != "inproc\x00inproc-v1" {
		t.Fatalf("expected command-free Go Textconv (TextconvIdentity=inproc\\x00inproc-v1), got %+v", prof)
	}

	// Succeeds even when RequiresProgramPermission is true and AllowProgramExecution is false,
	// because in-process Go Textconv requires zero subprocess permission!
	resStrict := driver.NewResolver(driver.ResolverOptions{
		AttrReader: &mapAttrReader{
			attrs: map[string]attr.State{"blob.dat:diff": attr.ValueState("inproc")},
		},
		Drivers: map[string]driver.Driver{
			"inproc": {
				Name:             "inproc",
				Binary:           diff.BinaryBinary,
				Textconv:         pureConv,
				TextconvIdentity: "inproc-v1",
			},
		},
		RequiresProgramPermission: true,
		AllowProgramExecution:     false,
	})
	opts := content.DefaultOptions()
	opts.AllowTextconv = true
	opts.Profiles = resStrict
	cd, err := content.Blobs(
		ctx,
		content.PresentBlobSide("blob.dat", object.ModeRegular, bOld),
		content.PresentBlobSide("blob.dat", object.ModeRegular, bNew),
		opts,
	)
	if err != nil || cd.Binary || cd.LineDiff.AddedLines != 1 || cd.LineDiff.RemovedLines != 1 {
		t.Fatalf("pure-Go Driver.Textconv diff = (%+v, %v)", cd, err)
	}
}
