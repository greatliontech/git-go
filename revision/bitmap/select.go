package bitmap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
)

const (
	denseSelectionPrefix = 64
	maxSelectionWindow   = 4096

	defaultPseudoMergeDecay      = 1.0
	defaultPseudoMergeSampleRate = 1.0
	defaultPseudoMergeMaxMerges  = 64
	defaultPseudoMergeStableSize = 512
	secondsPerWeek               = 7 * 24 * 60 * 60
)

// CommitCandidate describes one candidate commit for bitmap commit selection.
type CommitCandidate struct {
	ID            object.ID
	CommitterTime uint64
	ParentCount   int
	Preferred     bool
}

// CommitSelector chooses the subset of candidate commits to receive ordinary
// reachability bitmaps during [Build].
type CommitSelector interface {
	SelectCommits(candidates []CommitCandidate) []CommitCandidate
}

// CommitSelectorFunc adapts a function to [CommitSelector].
type CommitSelectorFunc func(candidates []CommitCandidate) []CommitCandidate

// SelectCommits invokes f(candidates), returning nil when f is nil.
func (f CommitSelectorFunc) SelectCommits(candidates []CommitCandidate) []CommitCandidate {
	if f == nil {
		return nil
	}
	return f(candidates)
}

// OrderCandidates returns a copy of candidates sorted by descending full
// unsigned 64-bit committer timestamp, retaining supplied order among equal
// timestamps.
func OrderCandidates(candidates []CommitCandidate) []CommitCandidate {
	ordered := slices.Clone(candidates)
	slices.SortStableFunc(ordered, func(a, b CommitCandidate) int {
		return cmp.Compare(b.CommitterTime, a.CommitterTime)
	})
	return ordered
}

func selectionWindowWidth(index int) int {
	if index < denseSelectionPrefix {
		return 1
	}
	shift := min(bits.Len(uint(index/denseSelectionPrefix)), 12)
	return min(1<<shift, maxSelectionWindow)
}

// SelectCommits orders candidates by descending unsigned 64-bit committer time
// and selects commits using a logarithmic window policy: the newest 64 commits
// are selected densely, and remaining candidates are partitioned into
// geometrically growing windows capped at 4096 commits (including any partial
// final window). Within each multi-commit window, the first preferred candidate
// wins, else the first merge commit, else the window's newest candidate.
func SelectCommits(candidates []CommitCandidate) []CommitCandidate {
	ordered := OrderCandidates(candidates)
	if len(ordered) <= denseSelectionPrefix {
		return ordered
	}
	selected := make([]CommitCandidate, 0, denseSelectionPrefix+64)
	for i := 0; i < len(ordered); {
		w := selectionWindowWidth(i)
		end := min(i+w, len(ordered))
		chosen := ordered[i]
		if end-i > 1 {
			haveMerge := false
			for j := i; j < end; j++ {
				cand := ordered[j]
				if cand.Preferred {
					chosen = cand
					break
				}
				if !haveMerge && cand.ParentCount >= 2 {
					chosen = cand
					haveMerge = true
				}
			}
		}
		selected = append(selected, chosen)
		i = end
	}
	return selected
}

// PseudoMergeGroup configures one named pseudo-merge group for bitmap writing.
type PseudoMergeGroup struct {
	Name           string
	Pattern        string
	Decay          float64
	SampleRate     float64
	UnstableCutoff int64
	StableCutoff   int64
	MaxMerges      int
	StableSize     int
}

// DefaultPseudoMergeGroup returns a [PseudoMergeGroup] initialized with standard
// defaults: Decay 1, SampleRate 1, MaxMerges 64, StableSize 512, UnstableCutoff
// one week before evalTime, and StableCutoff one calendar month before evalTime
// (in evalTime's Location). When evalTime.IsZero(), both cutoffs are 0.
func DefaultPseudoMergeGroup(name, pattern string, evalTime time.Time) PseudoMergeGroup {
	g := PseudoMergeGroup{
		Name:       name,
		Pattern:    pattern,
		Decay:      defaultPseudoMergeDecay,
		SampleRate: defaultPseudoMergeSampleRate,
		MaxMerges:  defaultPseudoMergeMaxMerges,
		StableSize: defaultPseudoMergeStableSize,
	}
	if !evalTime.IsZero() {
		loc := evalTime.Location()
		if loc == nil {
			loc = time.UTC
		}
		sec := evalTime.Unix()
		g.UnstableCutoff = sec - secondsPerWeek
		tLocal := time.Unix(sec, 0).In(loc)
		g.StableCutoff = time.Date(
			tLocal.Year(),
			tLocal.Month()-1,
			tLocal.Day(),
			tLocal.Hour(),
			tLocal.Minute(),
			tLocal.Second(),
			0,
			loc,
		).Unix()
	}
	return g
}

// ValidatePseudoMergeGroup checks that g carries a non-empty pattern, valid
// numeric parameters, and an unstable cutoff not earlier than its stable cutoff.
func ValidatePseudoMergeGroup(g PseudoMergeGroup) error {
	if g.Pattern == "" {
		return &InvalidOptionsError{
			Option: "Pattern",
			Group:  g.Name,
			Reason: "pseudo-merge group missing required pattern",
		}
	}
	if g.UnstableCutoff < g.StableCutoff {
		return &InvalidOptionsError{
			Option: "UnstableCutoff",
			Group:  g.Name,
			Value:  fmt.Sprintf("%d < %d", g.UnstableCutoff, g.StableCutoff),
			Reason: "pseudo-merge group has unstable cutoff earlier than stable cutoff",
		}
	}
	if math.IsNaN(g.Decay) || math.IsInf(g.Decay, 0) || g.Decay < 0 {
		return &InvalidOptionsError{
			Option: "Decay",
			Group:  g.Name,
			Value:  fmt.Sprintf("%v", g.Decay),
			Reason: "decay rate must be finite and at least zero",
		}
	}
	if math.IsNaN(g.SampleRate) || !(g.SampleRate > 0 && g.SampleRate <= 1) {
		return &InvalidOptionsError{
			Option: "SampleRate",
			Group:  g.Name,
			Value:  fmt.Sprintf("%v", g.SampleRate),
			Reason: "sample rate must be in (0, 1]",
		}
	}
	if g.MaxMerges < 0 {
		return &InvalidOptionsError{
			Option: "MaxMerges",
			Group:  g.Name,
			Value:  fmt.Sprintf("%d", g.MaxMerges),
			Reason: "merge cap must be non-negative",
		}
	}
	if g.StableSize <= 0 {
		return &InvalidOptionsError{
			Option: "StableSize",
			Group:  g.Name,
			Value:  fmt.Sprintf("%d", g.StableSize),
			Reason: "stable size must be positive",
		}
	}
	return nil
}

// ResolvedRefCandidate describes a reference peeled to a commit inside the
// bitmap target space for [SelectPseudoMerges].
type ResolvedRefCandidate struct {
	Name              string
	CommitID          object.ID
	CommitterTime     int64
	HasOrdinaryBitmap bool
}

// SelectedPseudoMerge holds one formed pseudo-merge member-commit list.
type SelectedPseudoMerge struct {
	Group    string
	SubGroup string
	Stable   bool
	Commits  []object.ID
}

type subGroupMatches struct {
	stable   []ResolvedRefCandidate
	unstable []ResolvedRefCandidate
}

func ereHasCaptureGroup(expr string) bool {
	escaped := false
	inBracket := false
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if escaped {
			escaped = false
			continue
		}
		if inBracket {
			if c == '[' && i+1 < len(expr) && (expr[i+1] == ':' || expr[i+1] == '.' || expr[i+1] == '=') {
				delim := expr[i+1]
				i += 2
				for i+1 < len(expr) {
					if expr[i] == delim && expr[i+1] == ']' {
						i++
						break
					}
					i++
				}
				continue
			}
			if c == ']' {
				inBracket = false
			}
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '[':
			inBracket = true
			if i+1 < len(expr) && expr[i+1] == '^' {
				i++
			}
			if i+1 < len(expr) && expr[i+1] == ']' {
				i++
			}
		case '(':
			return true
		}
	}
	return false
}

// CompilePseudoMergePattern compiles an anchored POSIX ERE pseudo-merge pattern
// via compiler (prepending leading '^' when absent) and verifies that the
// returned [regex.Matcher] supports required match-range (and, when pattern
// contains capture groups, submatch-capture) capabilities.
func CompilePseudoMergePattern(
	ctx context.Context,
	subject string,
	group string,
	option string,
	origin string,
	pattern string,
	compiler regex.Compiler,
) (regex.Matcher, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if fn, ok := compiler.(regex.CompilerFunc); ok && fn == nil {
		compiler = nil
	}
	if compiler == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "regex.Compiler",
			Subject:    subject,
		}
	}
	expr := pattern
	if !strings.HasPrefix(expr, "^") {
		expr = "^" + expr
	}
	m, err := compiler.Compile(ctx, expr, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Locale:  regex.LocaleC,
		Origin:  origin,
	})
	if err != nil {
		if errors.Is(err, regex.ErrInvalidPattern) {
			return nil, &InvalidOptionsError{
				Option: option,
				Group:  group,
				Value:  pattern,
				Reason: err.Error(),
				Cause:  err,
			}
		}
		return nil, err
	}
	if m == nil || !m.Capabilities().Ranges {
		return nil, &object.CapabilityUnavailableError{
			Capability: "regex.Matcher.Ranges",
			Subject:    subject,
		}
	}
	if ereHasCaptureGroup(expr) && !m.Capabilities().Captures {
		return nil, &object.CapabilityUnavailableError{
			Capability: "regex.Matcher.Captures",
			Subject:    subject,
		}
	}
	return m, nil
}

func compilePseudoMergeGroups(
	ctx context.Context,
	groups []PseudoMergeGroup,
	compiler regex.Compiler,
) ([]regex.Matcher, error) {
	return compilePseudoMergeGroupsForSubject(ctx, "bitmap.SelectPseudoMerges", groups, compiler)
}

func compilePseudoMergeGroupsForSubject(
	ctx context.Context,
	subject string,
	groups []PseudoMergeGroup,
	compiler regex.Compiler,
) ([]regex.Matcher, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	if fn, ok := compiler.(regex.CompilerFunc); ok && fn == nil {
		compiler = nil
	}
	if compiler == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "regex.Compiler",
			Subject:    subject,
		}
	}
	for _, g := range groups {
		if err := ValidatePseudoMergeGroup(g); err != nil {
			return nil, err
		}
	}
	matchers := make([]regex.Matcher, len(groups))
	for i, g := range groups {
		m, err := CompilePseudoMergePattern(ctx, subject, g.Name, "Pattern", g.Name, g.Pattern, compiler)
		if err != nil {
			return nil, err
		}
		matchers[i] = m
	}
	return matchers, nil
}

// SelectPseudoMerges evaluates groups against refs using compiler (POSIX ERE
// with leading '^' prepended when absent) and returns the formed stable and
// unstable pseudo-merges in deterministic group and sub-group order.
func SelectPseudoMerges(
	ctx context.Context,
	groups []PseudoMergeGroup,
	refs []ResolvedRefCandidate,
	compiler regex.Compiler,
) ([]SelectedPseudoMerge, error) {
	if ctx == nil {
		panic("bitmap: nil context.Context is misuse")
	}
	if len(groups) == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	matchers, err := compilePseudoMergeGroups(ctx, groups, compiler)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, nil
	}

	sortedRefs := slices.Clone(refs)
	slices.SortStableFunc(sortedRefs, func(a, b ResolvedRefCandidate) int {
		return strings.Compare(a.Name, b.Name)
	})

	perGroupSub := make([]map[string]*subGroupMatches, len(groups))
	for i := range perGroupSub {
		perGroupSub[i] = make(map[string]*subGroupMatches)
	}

	for _, ref := range sortedRefs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for gIdx, g := range groups {
			m := matchers[gIdx]
			req := regex.Request{
				Subject:   ref.Name,
				MaxGroups: -1,
			}
			res, sErr := m.Search(ctx, req)
			if sErr != nil {
				return nil, sErr
			}
			if vErr := regex.ValidateMatch(req, m.Capabilities(), res); vErr != nil {
				return nil, vErr
			}
			if !res.Matched {
				continue
			}

			var subName string
			if len(res.Groups) <= 1 {
				subName = ref.Name[res.Range.Start:res.Range.End]
			} else {
				var parts []string
				for _, sp := range res.Groups[1:] {
					if sp.Matched {
						parts = append(parts, ref.Name[sp.Start:sp.End])
					}
				}
				subName = strings.Join(parts, "-")
			}

			sg := perGroupSub[gIdx][subName]
			if sg == nil {
				sg = &subGroupMatches{}
				perGroupSub[gIdx][subName] = sg
			}
			if ref.CommitterTime <= g.StableCutoff {
				sg.stable = append(sg.stable, ref)
			} else if ref.CommitterTime <= g.UnstableCutoff && !ref.HasOrdinaryBitmap {
				sg.unstable = append(sg.unstable, ref)
			}
		}
	}

	var out []SelectedPseudoMerge
	for gIdx, g := range groups {
		subMap := perGroupSub[gIdx]
		if len(subMap) == 0 {
			continue
		}
		subKeys := make([]string, 0, len(subMap))
		for k := range subMap {
			subKeys = append(subKeys, k)
		}
		slices.Sort(subKeys)

		for _, subKey := range subKeys {
			sg := subMap[subKey]
			if len(sg.stable) == 0 && len(sg.unstable) == 0 {
				continue
			}
			slices.SortStableFunc(sg.stable, func(a, b ResolvedRefCandidate) int {
				return cmp.Compare(a.CommitterTime, b.CommitterTime)
			})
			sg.stable = dedupeResolvedRefs(sg.stable)
			slices.SortStableFunc(sg.unstable, func(a, b ResolvedRefCandidate) int {
				return cmp.Compare(a.CommitterTime, b.CommitterTime)
			})
			sg.unstable = dedupeResolvedRefs(sg.unstable)

			// Stable slices of g.StableSize, final slice holding remainder.
			for start := 0; start < len(sg.stable); start += g.StableSize {
				end := min(start+g.StableSize, len(sg.stable))
				ids := extractCommitIDs(sg.stable[start:end])
				if len(ids) > 0 {
					out = append(out, SelectedPseudoMerge{
						Group:    g.Name,
						SubGroup: subKey,
						Stable:   true,
						Commits:  ids,
					})
				}
			}

			// Unstable power-law spans partitioned cumulatively across up to g.MaxMerges buckets.
			if g.MaxMerges > 0 && len(sg.unstable) > 0 {
				totalUnstable := len(sg.unstable)
				buckets := min(g.MaxMerges, totalUnstable)
				cumWeights := make([]float64, buckets)
				var totalWeight float64
				for i := range buckets {
					totalWeight += 1.0 / math.Pow(float64(i+1), g.Decay)
					cumWeights[i] = totalWeight
				}
				strideF := math.Floor(1.0 / g.SampleRate)
				sampleStride := totalUnstable
				if strideF < float64(totalUnstable) {
					sampleStride = max(1, int(strideF))
				}

				j := 0
				for i := range buckets {
					if j >= totalUnstable {
						break
					}
					var end int
					if i == buckets-1 {
						end = totalUnstable
					} else {
						end = int(math.Round(float64(totalUnstable) * (cumWeights[i] / totalWeight)))
						if end <= j {
							end = j + 1
						}
						if end > totalUnstable {
							end = totalUnstable
						}
					}

					var picked []ResolvedRefCandidate
					for ; j < end; j++ {
						if j%sampleStride == 0 {
							picked = append(picked, sg.unstable[j])
						}
					}
					ids := extractCommitIDs(picked)
					if len(ids) > 0 {
						out = append(out, SelectedPseudoMerge{
							Group:    g.Name,
							SubGroup: subKey,
							Stable:   false,
							Commits:  ids,
						})
					}
				}
			}
		}
	}

	return out, nil
}

func dedupeResolvedRefs(cands []ResolvedRefCandidate) []ResolvedRefCandidate {
	if len(cands) <= 1 {
		return cands
	}
	seen := make(map[object.ID]struct{}, len(cands))
	out := cands[:0]
	for _, c := range cands {
		if _, dup := seen[c.CommitID]; dup {
			continue
		}
		seen[c.CommitID] = struct{}{}
		out = append(out, c)
	}
	return out
}

func extractCommitIDs(cands []ResolvedRefCandidate) []object.ID {
	if len(cands) == 0 {
		return nil
	}
	out := make([]object.ID, len(cands))
	for i, c := range cands {
		out[i] = c.CommitID
	}
	return out
}
