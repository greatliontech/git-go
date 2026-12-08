package log

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
)

// LineRangeSpec specifies one file line-range or function-name history selector
// (`-L [<start>][,<end>]:<file>` or `-L [:^]:<funcname>:<file>`).
type LineRangeSpec struct {
	Range blame.RangeSpec
	Path  string
}

// LineSpan represents a 1-based inclusive `[StartLine, EndLine]` line interval.
type LineSpan struct {
	StartLine int
	EndLine   int
}

// TrackedFileRange reports the tracked 1-based inclusive line intervals for one
// file at a selected commit in line-range history.
type TrackedFileRange struct {
	Path   string
	Ranges []LineSpan
}

type fileRangeSet struct {
	path   string
	ranges []blame.LineRange
}

func normalizeHalfOpenRanges(in []blame.LineRange) []blame.LineRange {
	if len(in) == 0 {
		return nil
	}
	cp := slices.Clone(in)
	slices.SortFunc(cp, func(a, b blame.LineRange) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End))
	})
	out := make([]blame.LineRange, 0, len(cp))
	for _, r := range cp {
		if r.Start >= r.End {
			continue
		}
		if len(out) > 0 && r.Start <= out[len(out)-1].End {
			if r.End > out[len(out)-1].End {
				out[len(out)-1].End = r.End
			}
		} else {
			out = append(out, r)
		}
	}
	return out
}

func unionHalfOpenRanges(a, b []blame.LineRange) []blame.LineRange {
	combined := make([]blame.LineRange, 0, len(a)+len(b))
	combined = append(combined, a...)
	combined = append(combined, b...)
	return normalizeHalfOpenRanges(combined)
}

func diffHalfOpenRanges(a, b []blame.LineRange) []blame.LineRange {
	var out []blame.LineRange
	j := 0
	for _, ra := range a {
		st, en := ra.Start, ra.End
		for st < en {
			for j < len(b) && st >= b[j].End {
				j++
			}
			if j >= len(b) || en <= b[j].Start {
				out = append(out, blame.LineRange{Start: st, End: en})
				break
			}
			if st >= b[j].Start {
				st = b[j].End
			} else {
				out = append(out, blame.LineRange{Start: st, End: b[j].Start})
				st = b[j].End
			}
		}
	}
	return out
}

func rangesOverlap(a, b blame.LineRange) bool {
	return !(a.End <= b.Start || b.End <= a.Start)
}

type diffPairRanges struct {
	parent []blame.LineRange
	target []blame.LineRange
}

func mapRangesAcrossDiff(rs []blame.LineRange, dr diffPairRanges) (mapped []blame.LineRange, touched diffPairRanges) {
	j := 0
	for i := 0; i < len(dr.target); i++ {
		for j < len(rs) && dr.target[i].Start >= rs[j].End {
			j++
		}
		if j == len(rs) {
			break
		}
		if rangesOverlap(dr.target[i], rs[j]) {
			touched.parent = append(touched.parent, dr.parent[i])
			touched.target = append(touched.target, dr.target[i])
		}
	}
	untouched := diffHalfOpenRanges(rs, touched.target)
	var shifted []blame.LineRange
	dj := 0
	offset := 0
	for _, r := range untouched {
		for dj < len(dr.target) && r.Start >= dr.target[dj].Start {
			offset += (dr.parent[dj].End - dr.parent[dj].Start) - (dr.target[dj].End - dr.target[dj].Start)
			dj++
		}
		shifted = append(shifted, blame.LineRange{Start: r.Start + offset, End: r.End + offset})
	}
	mapped = unionHalfOpenRanges(shifted, touched.parent)
	return mapped, touched
}

func mergeFileRangeSets(a, b []fileRangeSet) []fileRangeSet {
	byPath := make(map[string][]blame.LineRange, len(a)+len(b))
	for _, fa := range a {
		if len(fa.ranges) > 0 {
			byPath[fa.path] = unionHalfOpenRanges(byPath[fa.path], fa.ranges)
		}
	}
	for _, fb := range b {
		if len(fb.ranges) > 0 {
			byPath[fb.path] = unionHalfOpenRanges(byPath[fb.path], fb.ranges)
		}
	}
	out := make([]fileRangeSet, 0, len(byPath))
	for p, r := range byPath {
		if len(r) > 0 {
			out = append(out, fileRangeSet{path: p, ranges: r})
		}
	}
	slices.SortFunc(out, func(x, y fileRangeSet) int {
		return strings.Compare(x.path, y.path)
	})
	return out
}

func toTrackedFileRanges(sets []fileRangeSet) []TrackedFileRange {
	if len(sets) == 0 {
		return nil
	}
	out := make([]TrackedFileRange, 0, len(sets))
	for _, fs := range sets {
		if len(fs.ranges) == 0 {
			continue
		}
		spans := make([]LineSpan, len(fs.ranges))
		for i, r := range fs.ranges {
			spans[i] = LineSpan{StartLine: r.Start + 1, EndLine: r.End}
		}
		out = append(out, TrackedFileRange{Path: fs.path, Ranges: spans})
	}
	return out
}

// ParseLineRangeArgs parses zero or more Git `-L` specifications via
// [ParseLineRangeArg].
func ParseLineRangeArgs(raw ...string) ([]LineRangeSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]LineRangeSpec, len(raw))
	for i, r := range raw {
		sp, err := ParseLineRangeArg(r)
		if err != nil {
			return nil, err
		}
		out[i] = sp
	}
	return out, nil
}

// ParseLineRangeArg parses a Git `-L` specification (`[<start>][,<end>]:<file>`
// or `[:^]:<funcname>:<file>`) into a structured [LineRangeSpec].
func ParseLineRangeArg(raw string) (LineRangeSpec, error) {
	if raw == "" {
		return LineRangeSpec{}, &InvalidOptionsError{
			Operation: "ParseLineRangeArg",
			Option:    "LineRanges",
			Reason:    "empty -L specification",
		}
	}
	if strings.HasPrefix(raw, ":") || strings.HasPrefix(raw, "^:") {
		rest := raw
		if strings.HasPrefix(rest, "^:") {
			rest = rest[1:]
		}
		i := 1
		for i < len(rest) && rest[i] != ':' {
			if rest[i] == '\\' && i+1 < len(rest) {
				i++
			}
			i++
		}
		if i == 1 || i >= len(rest) || rest[i] != ':' || i+1 >= len(rest) {
			return LineRangeSpec{}, &InvalidOptionsError{
				Operation: "ParseLineRangeArg",
				Option:    "LineRanges",
				Value:     raw,
				Reason:    "malformed function-name -L specification (want :funcname:file)",
			}
		}
		splitPos := len(raw) - (len(rest) - i)
		rs, err := blame.ParseRangeSpec(raw[:splitPos])
		if err != nil {
			return LineRangeSpec{}, &InvalidOptionsError{
				Operation: "ParseLineRangeArg",
				Option:    "LineRanges",
				Value:     raw,
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		return LineRangeSpec{
			Range: rs,
			Path:  rest[i+1:],
		}, nil
	}

	colonIdx := -1
	inSlash := false
	for i := 0; i < len(raw); i++ {
		if inSlash {
			if raw[i] == '\\' && i+1 < len(raw) {
				i++
				continue
			}
			if raw[i] == '/' {
				inSlash = false
			}
			continue
		}
		if raw[i] == '/' {
			inSlash = true
			continue
		}
		if raw[i] == ':' {
			colonIdx = i
			break
		}
	}
	if colonIdx < 0 || colonIdx+1 >= len(raw) {
		return LineRangeSpec{}, &InvalidOptionsError{
			Operation: "ParseLineRangeArg",
			Option:    "LineRanges",
			Value:     raw,
			Reason:    "malformed -L specification (want start,end:file or :funcname:file)",
		}
	}
	rs, err := blame.ParseRangeSpec(raw[:colonIdx])
	if err != nil {
		return LineRangeSpec{}, &InvalidOptionsError{
			Operation: "ParseLineRangeArg",
			Option:    "LineRanges",
			Value:     raw,
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	return LineRangeSpec{
		Range: rs,
		Path:  raw[colonIdx+1:],
	}, nil
}

func resolveLineRangePath(op, commandPrefix, rawPath string) (string, error) {
	if rawPath == "" || strings.ContainsRune(rawPath, '\x00') {
		return "", &InvalidOptionsError{
			Operation: op,
			Option:    "LineRanges.Path",
			Value:     rawPath,
			Reason:    "empty or NUL-containing file path in -L specification",
		}
	}
	var stack []string
	if !strings.HasPrefix(rawPath, "/") && commandPrefix != "" {
		cleanPfx := strings.Trim(commandPrefix, "/")
		if cleanPfx != "" {
			for _, comp := range strings.Split(cleanPfx, "/") {
				if comp == "" || comp == "." || comp == ".." || strings.ContainsRune(comp, '\x00') {
					return "", &InvalidOptionsError{
						Operation: op,
						Option:    "CommandPrefix",
						Value:     commandPrefix,
						Reason:    "invalid path component in CommandPrefix",
					}
				}
				stack = append(stack, comp)
			}
		}
	}
	trimmed := strings.TrimPrefix(rawPath, "/")
	if trimmed == "" || strings.HasSuffix(trimmed, "/") {
		return "", &InvalidOptionsError{
			Operation: op,
			Option:    "LineRanges.Path",
			Value:     rawPath,
			Reason:    "invalid directory or empty file path in -L specification",
		}
	}
	for _, part := range strings.Split(trimmed, "/") {
		switch part {
		case "":
			return "", &InvalidOptionsError{
				Operation: op,
				Option:    "LineRanges.Path",
				Value:     rawPath,
				Reason:    "empty path component in -L file path",
			}
		case ".":
			continue
		case "..":
			if len(stack) == 0 {
				return "", &InvalidOptionsError{
					Operation: op,
					Option:    "LineRanges.Path",
					Value:     rawPath,
					Reason:    "-L file path escapes repository root",
				}
			}
			stack = stack[:len(stack)-1]
		default:
			stack = append(stack, part)
		}
	}
	if len(stack) == 0 {
		return "", &InvalidOptionsError{
			Operation: op,
			Option:    "LineRanges.Path",
			Value:     rawPath,
			Reason:    "empty normalized file path in -L specification",
		}
	}
	return strings.Join(stack, "/"), nil
}

func validateAndNormalizeLineRangeSpecs(
	op string,
	commandPrefix string,
	typedSpecs []LineRangeSpec,
	regexCompiler regex.Compiler,
) ([]LineRangeSpec, error) {
	specs := make([]LineRangeSpec, 0, len(typedSpecs))
	for _, sp := range typedSpecs {
		if err := blame.ValidateRangeSpec(sp.Range); err != nil {
			return nil, &InvalidOptionsError{
				Operation: op,
				Option:    "LineRanges",
				Reason:    err.Error(),
				Cause:     err,
			}
		}
		specs = append(specs, sp)
	}
	needsCompiler := false
	for i := range specs {
		normPath, err := resolveLineRangePath(op, commandPrefix, specs[i].Path)
		if err != nil {
			return nil, err
		}
		specs[i].Path = normPath
		r := specs[i].Range
		if r.StartKind == blame.AnchorRegex || r.StartKind == blame.AnchorFuncname || r.EndKind == blame.EndRegex {
			needsCompiler = true
		}
	}
	if needsCompiler && !hasRegexCompiler(regexCompiler) {
		return nil, &regex.CapabilityUnavailableError{
			Capability: "compiler",
			Dialect:    regex.DialectERE,
			Detail:     "-L regular expression requires RegexCompiler",
		}
	}
	return specs, nil
}

func readTreeBlobBytes(ctx context.Context, objs object.Reader, tr object.Tree, fullPath string) ([]byte, bool, error) {
	if tr == nil || fullPath == "" {
		return nil, false, nil
	}
	res, err := revision.LookupTreePath(ctx, tr, fullPath)
	if err != nil {
		if errors.Is(err, revision.ErrUnknownRevision) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if res.Mode == object.ModeDir || res.Mode == object.ModeGitlink {
		return nil, false, nil
	}
	blobObj := res.Object
	if blobObj == nil {
		o, oErr := objs.Object(ctx, res.ID)
		if oErr != nil {
			return nil, false, oErr
		}
		blobObj = o
	}
	if blobObj.Kind() != object.KindBlob {
		return nil, false, &object.UnexpectedObjectTypeError{
			ID:       res.ID,
			Expected: object.KindBlob,
			Actual:   blobObj.Kind(),
		}
	}
	raw, rErr := object.ReadAll(ctx, blobObj)
	if rErr != nil {
		return nil, false, rErr
	}
	return raw, true, nil
}

func resolveFuncnameFinderForPath(
	ctx context.Context,
	path string,
	drivers map[string]driver.Driver,
	attrs attr.Reader,
	regexCompiler regex.Compiler,
	locale regex.Locale,
) (lines.FuncnameFinder, error) {
	var drvName string
	if attrs != nil && path != "" {
		states, err := attr.Check(ctx, attrs, path, "diff")
		if err != nil {
			return nil, err
		}
		if states[0].Mode() == attr.Value {
			drvName = states[0].Value()
		}
	}
	if drvName == "" {
		return lines.DefaultFuncnameFinder(), nil
	}
	drv, ok := drivers[drvName]
	if !ok {
		drv, ok = driver.BuiltinDriver(drvName)
	}
	if !ok || drv.Funcname.Pattern == "" {
		return lines.DefaultFuncnameFinder(), nil
	}
	if !hasRegexCompiler(regexCompiler) {
		return nil, &regex.CapabilityUnavailableError{
			Capability: "compiler",
			Dialect:    cmp.Or(drv.Funcname.Dialect, regex.DialectERE),
			Detail:     "driver funcname pattern requires RegexCompiler",
		}
	}
	return content.CompileFuncname(ctx, regexCompiler, drv.Funcname, string(locale))
}

func resolveInitialLineRanges(
	ctx context.Context,
	op string,
	target Target,
	startCommit object.Commit,
	normSpecs []LineRangeSpec,
	opts Options,
) ([]fileRangeSet, error) {
	startTree, err := startCommit.Tree(ctx)
	if err != nil {
		return nil, err
	}

	type fileBucket struct {
		path      string
		blobBytes []byte
		specs     []blame.RangeSpec
		needsFunc bool
	}
	var buckets []fileBucket
	idxByPath := make(map[string]int, len(normSpecs))

	for _, sp := range normSpecs {
		bIdx, exists := idxByPath[sp.Path]
		if !exists {
			blobBytes, found, bErr := readTreeBlobBytes(ctx, target.objs, startTree, sp.Path)
			if bErr != nil {
				return nil, bErr
			}
			if !found {
				return nil, &InvalidOptionsError{
					Operation: op,
					Option:    "LineRanges.Path",
					Value:     sp.Path,
					Reason:    fmt.Sprintf("there is no path %q in starting commit %s", sp.Path, startCommit.ID()),
				}
			}
			bIdx = len(buckets)
			idxByPath[sp.Path] = bIdx
			buckets = append(buckets, fileBucket{
				path:      sp.Path,
				blobBytes: blobBytes,
			})
		}
		buckets[bIdx].specs = append(buckets[bIdx].specs, sp.Range)
		if sp.Range.StartKind == blame.AnchorFuncname {
			buckets[bIdx].needsFunc = true
		}
	}

	out := make([]fileRangeSet, 0, len(buckets))
	for _, b := range buckets {
		var finder lines.FuncnameFinder
		if b.needsFunc {
			var fErr error
			finder, fErr = resolveFuncnameFinderForPath(ctx, b.path, opts.Drivers, opts.Attrs, opts.RegexCompiler, opts.RegexLocale)
			if fErr != nil {
				return nil, fErr
			}
		}
		rs, rErr := blame.ResolveRanges(ctx, b.blobBytes, b.specs, blame.RangeResolveOptions{
			Compiler: opts.RegexCompiler,
			Dialect:  regex.DialectERE,
			Locale:   opts.RegexLocale,
			Funcname: finder,
		})
		if rErr != nil {
			if errors.Is(rErr, blame.ErrInvalidOptions) || errors.Is(rErr, regex.ErrInvalidPattern) {
				return nil, &InvalidOptionsError{
					Operation: op,
					Option:    "LineRanges",
					Value:     b.path,
					Reason:    rErr.Error(),
					Cause:     rErr,
				}
			}
			return nil, rErr
		}
		if len(rs) > 0 {
			out = append(out, fileRangeSet{path: b.path, ranges: rs})
		}
	}
	slices.SortFunc(out, func(a, b fileRangeSet) int {
		return strings.Compare(a.path, b.path)
	})
	return out, nil
}

func computeZeroContextDiffRanges(ctx context.Context, parentBytes, targetBytes []byte, lineOpts lines.Options) (diffPairRanges, error) {
	zeroOpts := lineOpts
	zeroOpts.ContextLines = 0
	zeroOpts.InterHunkContextLines = 0
	zeroOpts.FunctionContext = false
	res, err := lines.CompareBytes(ctx, parentBytes, targetBytes, zeroOpts)
	if err != nil {
		return diffPairRanges{}, err
	}
	var out diffPairRanges
	for _, h := range res.Hunks {
		for _, ed := range h.Edits {
			out.parent = append(out.parent, blame.LineRange{Start: ed.Old.Start, End: ed.Old.Start + ed.Old.Count})
			out.target = append(out.target, blame.LineRange{Start: ed.New.Start, End: ed.New.Start + ed.New.Count})
		}
	}
	return out, nil
}

func queueLineLogDiffs(
	ctx context.Context,
	target Target,
	parentTree object.Tree,
	childTree object.Tree,
	tracked []fileRangeSet,
	opts Options,
) ([]diff.TreeDifference, string, error) {
	paths := make([]string, len(tracked))
	for i, tr := range tracked {
		paths[i] = tr.path
	}
	dtOpts := diff.DefaultTreeWalkOptions()
	dtOpts.Selector = exactPathsSelector(paths)
	rawDiffs, err := diff.Trees(ctx, parentTree, childTree, dtOpts)
	if err != nil {
		return nil, "", err
	}

	pipeOpts := opts.Pipeline
	src := diff.ReaderContentSource(target.objs)
	if pipeOpts.Break.Enabled {
		bOpts := pipeOpts.Break
		if bOpts.Content == nil {
			bOpts.Content = src
		}
		rawDiffs, err = diff.BreakRewrites(ctx, rawDiffs, bOpts)
		if err != nil {
			return nil, "", err
		}
	}

	mightBeRename := false
	for _, d := range rawDiffs {
		if !d.Old.Present {
			mightBeRename = true
			break
		}
	}
	if mightBeRename && pipeOpts.Detection.Policy != nil {
		fullRaw, fErr := diff.Trees(ctx, parentTree, childTree, diff.DefaultTreeWalkOptions())
		if fErr != nil {
			return nil, "", fErr
		}
		if pipeOpts.Break.Enabled {
			bOpts := pipeOpts.Break
			if bOpts.Content == nil {
				bOpts.Content = src
			}
			fullRaw, fErr = diff.BreakRewrites(ctx, fullRaw, bOpts)
			if fErr != nil {
				return nil, "", fErr
			}
		}
		trackedSet := make(map[string]struct{}, len(paths))
		for _, p := range paths {
			trackedSet[p] = struct{}{}
		}
		var candDiffs []diff.TreeDifference
		if pipeOpts.Break.Enabled {
			candDiffs = fullRaw
		} else {
			for _, d := range fullRaw {
				if !d.New.Present {
					candDiffs = append(candDiffs, d)
					continue
				}
				if _, ok := trackedSet[d.New.Path]; ok {
					candDiffs = append(candDiffs, d)
				}
			}
		}
		detOpts := pipeOpts.Detection
		if detOpts.Content == nil {
			detOpts.Content = src
		}
		if csErr := ensureTreeCopySources(ctx, parentTree, &detOpts); csErr != nil {
			return nil, "", csErr
		}
		detReport, dErr := diff.Detect(ctx, candDiffs, detOpts)
		if dErr != nil {
			return nil, "", dErr
		}
		postDet := detReport.Differences
		if pipeOpts.Break.Enabled {
			postDet = diff.MergeBroken(postDet)
		}
		var filtered []diff.TreeDifference
		for _, d := range postDet {
			if d.New.Present {
				if _, ok := trackedSet[d.New.Path]; ok {
					filtered = append(filtered, d)
				}
			}
		}
		return content.ResolveStatus(filtered), detReport.Evidence.PolicyName, nil
	}
	if pipeOpts.Break.Enabled {
		rawDiffs = diff.MergeBroken(rawDiffs)
	}
	return content.ResolveStatus(rawDiffs), "", nil
}

type touchedFileDiff struct {
	pair       diff.TreeDifference
	ranges     []blame.LineRange // target-side tracked ranges before mapping
	policyName string
}

func mapCommitLineRangesToParent(
	ctx context.Context,
	target Target,
	parentTree object.Tree,
	childTree object.Tree,
	current []fileRangeSet,
	opts Options,
) (parentRanges []fileRangeSet, touchedPairs []touchedFileDiff, changed bool, err error) {
	pairs, policyName, err := queueLineLogDiffs(ctx, target, parentTree, childTree, current, opts)
	if err != nil {
		return nil, nil, false, err
	}
	pairByNewPath := make(map[string]diff.TreeDifference, len(pairs))
	for _, p := range pairs {
		if p.New.Present {
			pairByNewPath[p.New.Path] = p
		}
	}

	var nextSets []fileRangeSet
	for _, fr := range current {
		if len(fr.ranges) == 0 {
			continue
		}
		pair, hasPair := pairByNewPath[fr.path]
		if !hasPair {
			nextSets = append(nextSets, fileRangeSet{
				path:   fr.path,
				ranges: slices.Clone(fr.ranges),
			})
			continue
		}
		newBytes, _, nErr := readTreeBlobBytes(ctx, target.objs, childTree, pair.New.Path)
		if nErr != nil {
			return nil, nil, false, nErr
		}
		var oldBytes []byte
		if pair.Old.Present && parentTree != nil {
			oldBytes, _, nErr = readTreeBlobBytes(ctx, target.objs, parentTree, pair.Old.Path)
			if nErr != nil {
				return nil, nil, false, nErr
			}
		}
		dr, dErr := computeZeroContextDiffRanges(ctx, oldBytes, newBytes, opts.Content.Lines)
		if dErr != nil {
			return nil, nil, false, dErr
		}
		mapped, touched := mapRangesAcrossDiff(fr.ranges, dr)
		nextPath := fr.path
		if pair.Old.Present && pair.Old.Path != "" {
			nextPath = pair.Old.Path
		}
		if len(mapped) > 0 {
			nextSets = mergeFileRangeSets(nextSets, []fileRangeSet{{path: nextPath, ranges: mapped}})
		}
		if len(touched.parent) > 0 || len(touched.target) > 0 {
			changed = true
			touchedPairs = append(touchedPairs, touchedFileDiff{
				pair:       pair,
				ranges:     slices.Clone(fr.ranges),
				policyName: policyName,
			})
		}
	}
	return nextSets, touchedPairs, changed, nil
}

func editsFromHunkLines(hunkLines []patch.HunkLine, oldStart0, newStart0 int) []lines.EditRange {
	var edits []lines.EditRange
	oldPos := oldStart0
	newPos := newStart0
	i := 0
	for i < len(hunkLines) {
		if hunkLines[i].Kind == patch.LineContext {
			oldPos++
			newPos++
			i++
			continue
		}
		edOldStart := oldPos
		edNewStart := newPos
		edOldCount := 0
		edNewCount := 0
		for i < len(hunkLines) && hunkLines[i].Kind != patch.LineContext {
			if hunkLines[i].Kind == patch.LineRemoved {
				edOldCount++
				oldPos++
			} else if hunkLines[i].Kind == patch.LineAdded {
				edNewCount++
				newPos++
			}
			i++
		}
		edits = append(edits, lines.EditRange{
			Old: lines.Range{Start: edOldStart, Count: edOldCount},
			New: lines.Range{Start: edNewStart, Count: edNewCount},
		})
	}
	return edits
}

func clipHunksToRanges(hunks []patch.Hunk, rs []blame.LineRange) []patch.Hunk {
	if len(hunks) == 0 || len(rs) == 0 {
		return nil
	}
	var (
		out               []patch.Hunk
		curRange          int
		rhunkActive       bool
		rhunkHasChanges   bool
		rhunkOldStart     int
		rhunkNew0         int
		rhunkOldCount     int
		rhunkNewCount     int
		rhunkHeading      string
		rhunkLines        []patch.HunkLine
		pendingRm         []patch.HunkLine
		pendingRmPreStart int
	)

	discardPendingRm := func() {
		pendingRm = pendingRm[:0]
	}

	flushRhunk := func() {
		if !rhunkActive {
			return
		}
		if len(pendingRm) > 0 {
			rhunkLines = append(rhunkLines, pendingRm...)
			rhunkOldCount += len(pendingRm)
			rhunkHasChanges = true
			discardPendingRm()
		}
		if rhunkHasChanges {
			oldStart := rhunkOldStart
			old0 := max(0, oldStart-1)
			newStart := rhunkNew0 + 1
			if rhunkNewCount == 0 {
				newStart = rhunkNew0
			}
			clonedLines := slices.Clone(rhunkLines)
			out = append(out, patch.Hunk{
				OldStart:          oldStart,
				OldCount:          rhunkOldCount,
				NewStart:          newStart,
				NewCount:          rhunkNewCount,
				OldStartZeroBased: old0,
				NewStartZeroBased: rhunkNew0,
				Heading:           rhunkHeading,
				Lines:             clonedLines,
				Edits:             editsFromHunkLines(clonedLines, old0, rhunkNew0),
			})
		}
		rhunkActive = false
		rhunkHasChanges = false
		rhunkOldCount = 0
		rhunkNewCount = 0
		rhunkLines = rhunkLines[:0]
	}

	for _, h := range hunks {
		lnoPre := h.OldStart
		lnoPost0 := h.NewStartZeroBased
		curHeading := h.Heading

		for _, hl := range h.Lines {
			if hl.Kind == patch.LineRemoved {
				if len(pendingRm) == 0 {
					pendingRmPreStart = lnoPre
				}
				lnoPre++
				pendingRm = append(pendingRm, hl)
				continue
			}

			lno0 := lnoPost0
			curPre := lnoPre
			lnoPost0++
			if hl.Kind == patch.LineContext {
				lnoPre++
			}

			for curRange < len(rs) && lno0 >= rs[curRange].End {
				if rhunkActive {
					flushRhunk()
				}
				discardPendingRm()
				curRange++
			}
			if curRange >= len(rs) || lno0 < rs[curRange].Start {
				discardPendingRm()
				continue
			}

			if !rhunkActive {
				rhunkActive = true
				rhunkHasChanges = false
				rhunkNew0 = lno0
				if len(pendingRm) > 0 {
					rhunkOldStart = pendingRmPreStart
				} else {
					rhunkOldStart = curPre
				}
				rhunkOldCount = 0
				rhunkNewCount = 0
				rhunkHeading = curHeading
				rhunkLines = rhunkLines[:0]
			}
			if len(pendingRm) > 0 {
				rhunkLines = append(rhunkLines, pendingRm...)
				rhunkOldCount += len(pendingRm)
				rhunkHasChanges = true
				discardPendingRm()
			}
			rhunkLines = append(rhunkLines, hl)
			rhunkNewCount++
			if hl.Kind == patch.LineAdded {
				rhunkHasChanges = true
			} else {
				rhunkOldCount++
			}
		}
	}
	flushRhunk()
	return out
}

func formatExplicitCountHunkHeader(h patch.Hunk) string {
	if h.Heading != "" {
		return fmt.Sprintf("@@ -%d,%d +%d,%d @@ %s\n", h.OldStart, h.OldCount, h.NewStart, h.NewCount, h.Heading)
	}
	return fmt.Sprintf("@@ -%d,%d +%d,%d @@\n", h.OldStart, h.OldCount, h.NewStart, h.NewCount)
}

func formatLineRangePatch(ctx context.Context, built patch.Patch, renderOpts patch.RenderOptions) ([]byte, error) {
	if !renderOpts.Format.Valid() && built.Format.Valid() {
		renderOpts.Format = built.Format
	}
	var out strings.Builder
	for _, fp := range built.Files {
		secBytes, err := patch.FormatFilePatch(ctx, fp, renderOpts)
		if err != nil {
			return nil, err
		}
		if len(secBytes) == 0 {
			continue
		}
		if len(fp.Hunks) == 0 || fp.IsBinary || fp.IsRewrite {
			out.Write(secBytes)
			continue
		}
		secStr := string(secBytes)
		plusIdx := strings.Index(secStr, "\n+++ ")
		if plusIdx < 0 {
			out.Write(secBytes)
			continue
		}
		afterPlusNL := strings.IndexByte(secStr[plusIdx+1:], '\n')
		if afterPlusNL < 0 {
			out.Write(secBytes)
			continue
		}
		pos := plusIdx + 1 + afterPlusNL + 1
		out.WriteString(secStr[:pos])
		for _, h := range fp.Hunks {
			hdrNL := strings.IndexByte(secStr[pos:], '\n')
			if hdrNL < 0 {
				break
			}
			pos += hdrNL + 1
			out.WriteString(formatExplicitCountHunkHeader(h))

			bodyLineCount := len(h.Lines)
			for _, hl := range h.Lines {
				hasNL := hl.HasNewline || (len(hl.Text) > 0 && hl.Text[len(hl.Text)-1] == '\n')
				if !hasNL {
					bodyLineCount++
				}
			}
			bodyStart := pos
			for range bodyLineCount {
				nl := strings.IndexByte(secStr[pos:], '\n')
				if nl < 0 {
					pos = len(secStr)
					break
				}
				pos += nl + 1
			}
			out.WriteString(secStr[bodyStart:pos])
		}
		if pos < len(secStr) {
			out.WriteString(secStr[pos:])
		}
	}
	return []byte(out.String()), nil
}

func buildHunkFilteredComparison(
	ctx context.Context,
	target Target,
	parentID object.ID,
	isRoot bool,
	touched []touchedFileDiff,
	prepDiff preparedCommitDiff,
	opts Options,
) (ParentComparison, error) {
	rawPairs := make([]diff.TreeDifference, len(touched))
	rangesByNewPath := make(map[string][]blame.LineRange, len(touched))
	maxSpan := 0
	var policyName string
	for i, tf := range touched {
		rawPairs[i] = tf.pair
		rangesByNewPath[tf.pair.New.Path] = tf.ranges
		if policyName == "" && tf.policyName != "" {
			policyName = tf.policyName
		}
		for _, r := range tf.ranges {
			if span := r.End - r.Start; span > maxSpan {
				maxSpan = span
			}
		}
	}

	contentOpts := prepDiff.contentOpts
	src := prepDiff.source
	pipeOpts := prepDiff.pipeOpts
	pipeOpts.Detection.Policy = nil
	pipeOpts.Break.Enabled = false
	pRes, err := content.RunPipeline(ctx, rawPairs, pipeOpts)
	if err != nil {
		return ParentComparison{}, err
	}
	if len(pRes.Diffs) == 0 {
		return ParentComparison{
			ParentID: parentID,
			IsRoot:   isRoot,
		}, nil
	}

	inflatedContentOpts := contentOpts
	if maxSpan > inflatedContentOpts.Lines.ContextLines {
		inflatedContentOpts.Lines.ContextLines = maxSpan
	}

	renderOpts := opts.PatchRender
	renderOpts.Format = target.format

	bOpts := patch.DefaultBuildOptions()
	bOpts.Source = src
	bOpts.Content = inflatedContentOpts
	bOpts.Render = renderOpts
	bOpts.DetectionPolicyName = cmp.Or(pRes.Report.Evidence.PolicyName, policyName)

	built, err := patch.Build(ctx, pRes.Diffs, bOpts)
	if err != nil {
		return ParentComparison{}, err
	}

	var filteredFiles []patch.FilePatch
	var retainedDiffs []diff.TreeDifference
	for _, fp := range built.Files {
		rs := rangesByNewPath[fp.Diff.New.Path]
		if len(rs) == 0 {
			continue
		}
		if len(fp.Hunks) == 0 {
			filteredFiles = append(filteredFiles, fp)
			retainedDiffs = append(retainedDiffs, fp.Diff)
			continue
		}
		clipped := clipHunksToRanges(fp.Hunks, rs)
		if len(clipped) > 0 {
			fp.Hunks = clipped
			filteredFiles = append(filteredFiles, fp)
			retainedDiffs = append(retainedDiffs, fp.Diff)
		}
	}
	built.Files = filteredFiles

	rawBytes, fErr := formatLineRangePatch(ctx, built, renderOpts)
	if fErr != nil {
		return ParentComparison{}, fErr
	}

	comp := ParentComparison{
		ParentID:   parentID,
		IsRoot:     isRoot,
		Diffs:      retainedDiffs,
		Patch:      &built,
		PatchBytes: rawBytes,
	}
	if opts.IncludeStat {
		stOpts := content.DefaultStatOptions()
		stOpts.Source = src
		stOpts.Content = contentOpts
		summary, sErr := content.ComputeStat(ctx, retainedDiffs, stOpts)
		if sErr != nil {
			return ParentComparison{}, sErr
		}
		comp.Stat = &summary
	}
	return comp, nil
}

func resolveLineRangeMergeDiffMode(opts Options) DiffMergesMode {
	if opts.DiffMerges == DiffMergesUnset {
		if opts.FirstParent {
			return DiffMergesFirstParent
		}
		cfgDef := opts.ConfiguredDiffMerges
		if cfgDef == DiffMergesUnset {
			return DiffMergesSeparate
		}
		return cfgDef
	}
	eff, _ := resolveEffectiveDiffMerges(opts)
	return eff
}

func openLineRangeStream(ctx context.Context, op string, target Target, opts Options, notices *[]string) (*Stream, error) {
	if err := validateLogOptions(op, opts); err != nil {
		return nil, err
	}
	normSpecs, err := validateAndNormalizeLineRangeSpecs(op, opts.CommandPrefix, opts.LineRanges, opts.RegexCompiler)
	if err != nil {
		return nil, err
	}
	if err := validateAllSelectorSteps(op, target.format, opts.DateParser, opts.Operands, opts.Selectors); err != nil {
		return nil, err
	}
	if err := prevalidateAncestryRevisions(op, target.format, opts.DateParser, opts.AncestryRevisions); err != nil {
		return nil, err
	}
	for _, anc := range opts.AncestryAnchors {
		if anc == nil {
			return nil, &InvalidOptionsError{Operation: op, Option: "AncestryAnchors", Reason: "ancestry anchor commit must not be nil"}
		}
		if anc.Format() != target.format {
			return nil, &object.FormatMismatchError{Expected: target.format, Actual: anc.Format()}
		}
	}
	preMsgFilter, err := buildMessageFilter(op, opts.RevisionQueryOptions, nil)
	if err != nil {
		return nil, err
	}
	fullWalkOpts := buildBaseWalkOptions(opts.RevisionQueryOptions, opts.FullDiff, preMsgFilter, nil)
	if err := validateWalkAndFilterCapabilities(op, fullWalkOpts, preMsgFilter); err != nil {
		return nil, err
	}
	prepDiff, err := buildPreparedCommitDiff(ctx, target, opts)
	if err != nil {
		return nil, err
	}
	if cErr := ctx.Err(); cErr != nil {
		return nil, cErr
	}

	revRes, err := resolveRevisionInputs(ctx, target, revisionEvalInput{
		op:             op,
		operands:       opts.Operands,
		selectors:      opts.Selectors,
		defaultHEAD:    true,
		ignoreMissing:  opts.IgnoreMissing,
		trackSources:   opts.TrackSources,
		includeObjects: false,
		singleWorktree: opts.SingleWorktree,
		nsPrefix:       opts.NamespacePrefix,
		commandPrefix:  opts.CommandPrefix,
		regexLocale:    opts.RegexLocale,
		hideRules:      opts.HideRefRulesBySection,
		disambiguate:   opts.Disambiguate,
		dateParser:     opts.DateParser,
		tracking:       opts.Tracking,
		opNames:        opts.OperationNames,
		regexCompiler:  opts.RegexCompiler,
		globCompiler:   opts.GlobCompiler,
		events:         opts.Events,
		notices:        notices,
	})
	if err != nil {
		return nil, err
	}
	if revRes.walk.Symmetric != nil || len(revRes.walk.Starts) != 1 {
		return nil, &InvalidOptionsError{
			Operation: op,
			Option:    "LineRanges",
			Reason:    fmt.Sprintf("line-range history requires exactly 1 positive starting commit (got %d)", len(revRes.walk.Starts)),
		}
	}

	startCommit := revRes.walk.Starts[0]
	initialRanges, err := resolveInitialLineRanges(ctx, op, target, startCommit, normSpecs, opts)
	if err != nil {
		return nil, err
	}

	notesList, err := loadNotesTrees(ctx, target, opts)
	if err != nil {
		return nil, err
	}
	msgFilter, err := buildMessageFilter(op, opts.RevisionQueryOptions, notesList)
	if err != nil {
		return nil, err
	}
	decorations, err := loadCommitDecorations(ctx, target, opts.Decorate)
	if err != nil {
		return nil, err
	}
	ancAnchors, err := resolveAncestryAnchors(ctx, op, target, opts.RevisionQueryOptions)
	if err != nil {
		return nil, err
	}

	// Traverse reachable commits in child-before-parent topological order
	// (defaulting OrderDefault to OrderTopological) honoring only graph/pruning
	// bounds so activeRanges propagates across diamond merges and intermediate
	// commits even when clock skew or Until/MessageFilter/MinParents applies.
	travOpts := revision.DefaultWalkOptions()
	travOpts.Order = opts.Order
	if travOpts.Order == revision.OrderDefault {
		travOpts.Order = revision.OrderTopological
	}
	travOpts.FirstParent = opts.FirstParent
	travOpts.MaximalOnly = opts.MaximalOnly
	travOpts.AncestryPath = opts.AncestryPath || len(ancAnchors) > 0
	travOpts.AncestryAnchors = ancAnchors
	if !opts.Since.IsZero() && !opts.SinceFilterOnly {
		travOpts.MinTime = opt.Of(opts.Since.Unix())
		travOpts.PruneMinTime = true
	}

	baseEntries, report, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:   []object.Commit{startCommit},
		Excludes: revRes.walk.Excludes,
		Options:  travOpts,
	})
	if err != nil {
		return nil, wrapRevisionWalkError(op, err)
	}

	var sourceTracker *tipSourceTracker
	if opts.TrackSources {
		sourceTracker = newTipSourceTracker(
			[]object.Commit{startCommit},
			revRes.walk.Excludes,
			nil,
			revRes.tipSources,
			opts.FirstParent,
			opts.IgnoreMissing,
		)
	}

	emptyTree, err := object.NewTree(ctx, target.format, nil)
	if err != nil {
		return nil, err
	}

	activeRanges := map[object.ID][]fileRangeSet{
		startCommit.ID(): initialRanges,
	}
	effectiveParents := make(map[object.ID][]object.Commit, len(baseEntries))
	treesame := make(map[object.ID]bool, len(baseEntries))
	simplifiedMerge := make(map[object.ID]bool, len(baseEntries))

	type selectedCommitInfo struct {
		entry       revision.WalkEntry
		rangesAtCm  []fileRangeSet
		comparisons []ParentComparison
	}
	var selected []selectedCommitInfo

	for _, ent := range baseEntries {
		if cErr := ctx.Err(); cErr != nil {
			return nil, cErr
		}
		cm := ent.Commit
		cmID := cm.ID()
		curRange := activeRanges[cmID]
		delete(activeRanges, cmID)

		origParents := ent.OriginalParents
		effectiveParents[cmID] = slices.Clone(origParents)
		if len(curRange) == 0 {
			treesame[cmID] = true
			continue
		}

		childTree, tErr := cm.Tree(ctx)
		if tErr != nil {
			return nil, tErr
		}

		nParents := len(origParents)
		if nParents > 1 && opts.FirstParent {
			nParents = 1
		}

		if nParents <= 1 {
			var pCommit object.Commit
			pTree := emptyTree
			var pID object.ID
			isRoot := true
			if nParents == 1 {
				pCommit = origParents[0]
				var ptErr error
				pTree, ptErr = pCommit.Tree(ctx)
				if ptErr != nil {
					return nil, ptErr
				}
				pID = pCommit.ID()
				isRoot = false
			}
			mapped, touched, changed, mErr := mapCommitLineRangesToParent(ctx, target, pTree, childTree, curRange, opts)
			if mErr != nil {
				return nil, mErr
			}
			if pCommit != nil && len(mapped) > 0 {
				activeRanges[pID] = mergeFileRangeSets(activeRanges[pID], mapped)
			}
			if !changed {
				treesame[cmID] = true
				continue
			}
			var comps []ParentComparison
			if !isRoot || opts.ShowRoot || hasDiffSelection(opts.Pipeline) {
				comp, cErr := buildHunkFilteredComparison(ctx, target, pID, isRoot, touched, prepDiff, opts)
				if cErr != nil {
					return nil, cErr
				}
				if !isRoot || opts.ShowRoot {
					comps = append(comps, comp)
				} else if hasDiffSelection(opts.Pipeline) && len(comp.Diffs) == 0 {
					continue
				}
			}
			if hasDiffSelection(opts.Pipeline) && !anyNonEmptyComparison(comps) && (!isRoot || opts.ShowRoot) {
				continue
			}
			selected = append(selected, selectedCommitInfo{
				entry:       ent,
				rangesAtCm:  curRange,
				comparisons: comps,
			})
		} else {
			type mergeCand struct {
				parent  object.Commit
				mapped  []fileRangeSet
				touched []touchedFileDiff
			}
			cands := make([]mergeCand, 0, nParents)
			simplified := false
			for i := 0; i < nParents; i++ {
				pCommit := origParents[i]
				pTree, ptErr := pCommit.Tree(ctx)
				if ptErr != nil {
					return nil, ptErr
				}
				mapped, touched, changed, mErr := mapCommitLineRangesToParent(ctx, target, pTree, childTree, curRange, opts)
				if mErr != nil {
					return nil, mErr
				}
				if !changed {
					if len(mapped) > 0 {
						activeRanges[pCommit.ID()] = mergeFileRangeSets(activeRanges[pCommit.ID()], mapped)
					}
					effectiveParents[cmID] = []object.Commit{pCommit}
					treesame[cmID] = true
					simplifiedMerge[cmID] = true
					simplified = true
					break
				}
				cands = append(cands, mergeCand{parent: pCommit, mapped: mapped, touched: touched})
			}
			if simplified {
				continue
			}
			effDiffMerges := resolveLineRangeMergeDiffMode(opts)
			var comps []ParentComparison
			for i, c := range cands {
				if len(c.mapped) > 0 {
					activeRanges[c.parent.ID()] = mergeFileRangeSets(activeRanges[c.parent.ID()], c.mapped)
				}
				if effDiffMerges == DiffMergesOff {
					continue
				}
				if effDiffMerges == DiffMergesFirstParent && i > 0 {
					continue
				}
				comp, cErr := buildHunkFilteredComparison(ctx, target, c.parent.ID(), false, c.touched, prepDiff, opts)
				if cErr != nil {
					return nil, cErr
				}
				comps = append(comps, comp)
			}
			if hasDiffSelection(opts.Pipeline) && !anyNonEmptyComparison(comps) {
				continue
			}
			selected = append(selected, selectedCommitInfo{
				entry:       ent,
				rangesAtCm:  curRange,
				comparisons: comps,
			})
		}
	}

	// Apply post-selection commit predicates (Until, SinceFilterOnly, MinParents/MaxParents,
	// MessageFilter) plus OldestCount, Skip, MaxCount, and Reverse on range-changing commits.
	if len(selected) > 0 {
		postStarts := make([]object.Commit, len(selected))
		infoByID := make(map[object.ID]selectedCommitInfo, len(selected))
		for i, sc := range selected {
			postStarts[i] = sc.entry.Commit
			infoByID[sc.entry.Commit.ID()] = sc
		}
		postOpts := revision.DefaultWalkOptions()
		postOpts.NoWalk = revision.NoWalkUnsorted
		if !opts.Since.IsZero() && opts.SinceFilterOnly {
			postOpts.MinTime = opt.Of(opts.Since.Unix())
		}
		if !opts.Until.IsZero() {
			postOpts.MaxTime = opt.Of(opts.Until.Unix())
		}
		postOpts.MinParents = opts.MinParents
		if opts.MaxParents >= 0 {
			postOpts.MaxParents = opt.Of(opts.MaxParents)
		}
		postOpts.MessageFilter = msgFilter
		postOpts.Skip = opts.Skip
		if opts.MaxCount >= 0 {
			postOpts.MaxCount = opt.Of(opts.MaxCount)
		}
		if opts.OldestCount >= 0 {
			postOpts.OldestCount = opt.Of(opts.OldestCount)
		}
		postOpts.Reverse = opts.Reverse

		surviving, _, fErr := revision.Collect(ctx, revision.WalkDefinition{
			Starts:  postStarts,
			Options: postOpts,
		})
		if fErr != nil {
			return nil, wrapRevisionWalkError(op, fErr)
		}
		filtered := make([]selectedCommitInfo, 0, len(surviving))
		for _, sv := range surviving {
			if sc, ok := infoByID[sv.Commit.ID()]; ok {
				filtered = append(filtered, sc)
			}
		}
		selected = filtered
	}

	excludedSet := make(map[object.ID]bool, len(revRes.walk.Excludes))
	for _, ex := range revRes.walk.Excludes {
		excludedSet[ex.ID()] = true
	}
	rewriteLinear := opts.RewriteParents ||
		opts.Simplification == revision.SimplifyMerges ||
		opts.Simplification == revision.SimplifyByDecoration
	rewriteParent := func(p object.Commit) (object.ID, bool) {
		cur := p
		for cur != nil {
			cid := cur.ID()
			pars, known := effectiveParents[cid]
			if !known || len(pars) > 1 || excludedSet[cid] || !treesame[cid] {
				return cid, true
			}
			if !rewriteLinear && !simplifiedMerge[cid] {
				return cid, true
			}
			if len(pars) == 0 {
				return object.ID{}, false
			}
			cur = pars[0]
		}
		return object.ID{}, false
	}

	cursor := 0
	return &Stream{
		ctx:     ctx,
		notices: slices.Clone(*notices),
		report:  report,
		nextRecord: func() (CommitRecord, error) {
			if cursor >= len(selected) {
				return CommitRecord{}, io.EOF
			}
			if cErr := ctx.Err(); cErr != nil {
				return CommitRecord{}, cErr
			}
			sc := selected[cursor]
			selected[cursor] = selectedCommitInfo{}
			cursor++

			cm := sc.entry.Commit
			var parentIDs []object.ID
			for _, p := range effectiveParents[cm.ID()] {
				if pid, keep := rewriteParent(p); keep {
					if !slices.Contains(parentIDs, pid) {
						parentIDs = append(parentIDs, pid)
					}
				}
			}
			origParentIDs := make([]object.ID, len(sc.entry.OriginalParents))
			for i, p := range sc.entry.OriginalParents {
				origParentIDs[i] = p.ID()
			}

			rec, rErr := populateCommitRecordMetadata(
				ctx,
				op,
				cm,
				parentIDs,
				origParentIDs,
				sc.entry.OriginalParents,
				sourceTracker,
				decorations,
				notesList,
				opts,
			)
			if rErr != nil {
				return CommitRecord{}, rErr
			}
			rec.Comparisons = sc.comparisons
			rec.TrackedLineRanges = toTrackedFileRanges(sc.rangesAtCm)
			return rec, nil
		},
	}, nil
}
