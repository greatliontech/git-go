package diff

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
)

// DetectionBounds specifies optional limits on scoring invocations and content
// bytes delivered through the operation's supplied ContentSource, where unset
// is unbounded, >= 0 enforces that exact limit (opt.Of[int64](0) admitting
// none), and negative values fail option validation.
type DetectionBounds struct {
	MaxScoringInvocations opt.Val[int64]
	MaxContentBytes       opt.Val[int64]
}

// DefaultDetectionBounds returns unbounded [DetectionBounds] (both limits
// unset).
func DefaultDetectionBounds() DetectionBounds {
	return DetectionBounds{}
}

// DetectionEvidence summarizes the policy identity, executed/skipped passes,
// pairings, consumed occurrences, and search-completion or limit facts of a
// detection run.
type DetectionEvidence struct {
	PolicyName                 string
	ScoreScheme                ScoreScheme
	PassesRun                  []DetectionPass
	PassesSkipped              []DetectionPass
	Pairs                      []PairEvidence
	ConsumedDeletionIndices    []int
	ConsumedDestinationIndices []int
	ScoringInvocations         uint64
	ContentBytesDelivered      uint64
	CandidateSources           int
	CandidateDestinations      int
	RemainingSources           int
	RemainingDestinations      int
	RemainingUnknown           bool
	ExhaustiveSkipped          bool
	DegradedHarderCopies       bool
	SuggestedLimit             int
	ConfiguredLimit            int
}

// DetectionReport is the completed result of Detect, containing the ordered
// post-detection differences and the supporting DetectionEvidence.
type DetectionReport struct {
	Differences     []TreeDifference
	Evidence        DetectionEvidence
	DirRenameCounts map[string]map[string]int
}

// ScoreRequest is the input to a Scorer invocation.
type ScoreRequest struct {
	Source       Side
	Destination  Side
	MinimumScore int
	Content      ContentSource
}

// Scorer computes a similarity Score between a candidate Source and
// Destination.
type Scorer interface {
	Score(ctx context.Context, req ScoreRequest) (Score, error)
}

// ScorerFunc adapts an ordinary function to Scorer.
type ScorerFunc func(ctx context.Context, req ScoreRequest) (Score, error)

// Score implements Scorer.
func (f ScorerFunc) Score(ctx context.Context, req ScoreRequest) (Score, error) {
	if ctx == nil {
		panic("diff: nil context.Context in Scorer.Score is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return Score{}, err
		}
		return Score{}, &CapabilityUnavailableError{
			Capability: "scorer",
			Role:       "detection",
			Reason:     "nil ScorerFunc",
		}
	}
	return f(ctx, req)
}

// SchemeReporter is an optional metadata capability implemented by a Scorer or
// DetectionPolicy that statically declares its ScoreScheme.
type SchemeReporter interface {
	Scheme() ScoreScheme
}

// PolicyNamer is an optional metadata capability implemented by a
// DetectionPolicy that declares a stable policy identifier for
// DetectionEvidence.
type PolicyNamer interface {
	Name() string
}

// CopyInventoryRequirer is an optional validation capability implemented by a
// DetectionPolicy that requires a non-nil CopySources inventory.
type CopyInventoryRequirer interface {
	RequiresCopyInventory() bool
}

// PolicyValidator is an optional validation capability implemented by a
// DetectionPolicy that validates its configuration at admission.
type PolicyValidator interface {
	Validate() error
}

// ActivityReporter is an optional metadata capability implemented by a
// DetectionPolicy reporting whether movement detection is active under its
// configuration.
type ActivityReporter interface {
	IsDetectionActive() bool
}

func scorerScheme(s Scorer) ScoreScheme {
	if sr, ok := s.(SchemeReporter); ok {
		return sr.Scheme()
	}
	return ""
}

func policyNameOf(p DetectionPolicy) string {
	if pn, ok := p.(PolicyNamer); ok {
		if name := pn.Name(); name != "" {
			return name
		}
	}
	return "custom"
}

func policySchemeOf(p DetectionPolicy) ScoreScheme {
	if sr, ok := p.(SchemeReporter); ok {
		if scheme := sr.Scheme(); scheme != "" {
			return scheme
		}
	}
	return SchemeGit60000
}

// PairCandidate describes one source or destination occurrence presented to a
// Pairer.
type PairCandidate struct {
	// Index is the index in the input Differences slice (when FromCopyInventory
	// is false) or in the input CopySources slice (when FromCopyInventory is true).
	Index                int
	FromCopyInventory    bool
	Side                 Side
	OriginalStatus       Status
	BrokenPair           bool
	RetainedRewriteScore Score
}

// PairRequest is the input to a Pairer invocation.
type PairRequest struct {
	Differences  []TreeDifference
	Sources      []PairCandidate
	Destinations []PairCandidate
	Scorer       Scorer
	Content      ContentSource
}

// PairDecision represents one movement pairing selected by a Pairer.
type PairDecision struct {
	SourceCandidateIndex      int
	DestinationCandidateIndex int
	Status                    Status
	Score                     Score
	Pass                      DetectionPass
	ConsumeSource             bool
}

// PairAnswer is the output of a Pairer invocation.
type PairAnswer struct {
	Pairs                 []PairDecision
	PassesRun             []DetectionPass
	PassesSkipped         []DetectionPass
	RemainingSources      int
	RemainingDestinations int
	RemainingUnknown      bool
	ExhaustiveSkipped     bool
	DegradedHarderCopies  bool
	SuggestedLimit        int
	ConfiguredLimit       int
}

// Pairer selects movement pairings over candidate Sources and Destinations
// using the supplied Scorer and ContentSource.
type Pairer interface {
	Pair(ctx context.Context, req PairRequest) (PairAnswer, error)
}

// PairerFunc adapts an ordinary function to Pairer.
type PairerFunc func(ctx context.Context, req PairRequest) (PairAnswer, error)

// Pair implements Pairer.
func (f PairerFunc) Pair(ctx context.Context, req PairRequest) (PairAnswer, error) {
	if ctx == nil {
		panic("diff: nil context.Context in Pairer.Pair is misuse")
	}
	if f == nil {
		if err := ctx.Err(); err != nil {
			return PairAnswer{}, err
		}
		return PairAnswer{}, &CapabilityUnavailableError{
			Capability: "pairer",
			Role:       "detection",
			Reason:     "nil PairerFunc",
		}
	}
	return f(ctx, req)
}

// PolicyRequest is the input to a DetectionPolicy.Detect invocation.
type PolicyRequest struct {
	Differences []TreeDifference
	CopySources []Side
	Content     ContentSource
}

func resolveBoundTracker(req PolicyRequest, policyName string, scheme ScoreScheme) *boundTracker {
	if t, ok := req.Content.(*boundTracker); ok {
		return t
	}
	if to, ok := req.Content.(*boundTrackerWithOpener); ok {
		return to.boundTracker
	}
	_, hasOpener := UnwrapContentSourceAs[SideOpener](req.Content)
	return &boundTracker{
		base:      req.Content,
		hasOpener: hasOpener,
		bounds:    DefaultDetectionBounds(),
		evidence: DetectionEvidence{
			PolicyName:  policyName,
			ScoreScheme: scheme,
		},
	}
}

// DetectionPolicy is a complete movement-interpretation policy over structural
// differences and optional copy-source inventories.
type DetectionPolicy interface {
	Detect(ctx context.Context, req PolicyRequest) (DetectionReport, error)
}

// DetectionPolicyFunc adapts an ordinary function to DetectionPolicy.
type DetectionPolicyFunc func(ctx context.Context, req PolicyRequest) (DetectionReport, error)

// Detect implements DetectionPolicy.
func (f DetectionPolicyFunc) Detect(ctx context.Context, req PolicyRequest) (DetectionReport, error) {
	if f == nil {
		return DetectionReport{Differences: slices.Clone(req.Differences)}, nil
	}
	return f(ctx, req)
}

// CustomPolicyConfig configures a composed DetectionPolicy from an independent
// Scorer and Pairer.
type CustomPolicyConfig struct {
	Name                    string
	Scheme                  ScoreScheme
	Scorer                  Scorer
	Pairer                  Pairer
	AllowCopies             bool
	IncludeModifiedSources  bool
	IncludeUnchangedSources bool
}

// NewCustomPolicy composes an independent Scorer and Pairer into a
// DetectionPolicy with full answer validation and evidence retention.
func NewCustomPolicy(cfg CustomPolicyConfig) DetectionPolicy {
	if fn, ok := cfg.Scorer.(ScorerFunc); ok && fn == nil {
		cfg.Scorer = nil
	}
	if fn, ok := cfg.Pairer.(PairerFunc); ok && fn == nil {
		cfg.Pairer = nil
	}
	return &customDetectionPolicy{cfg: cfg}
}

type customDetectionPolicy struct {
	cfg CustomPolicyConfig
}

func (p *customDetectionPolicy) Name() string {
	if p.cfg.Name != "" {
		return p.cfg.Name
	}
	return "custom"
}

func (p *customDetectionPolicy) Scheme() ScoreScheme {
	if p.cfg.Scheme != "" {
		return p.cfg.Scheme
	}
	if sc := scorerScheme(p.cfg.Scorer); sc != "" {
		return sc
	}
	return SchemeGit60000
}

func (p *customDetectionPolicy) RequiresCopyInventory() bool {
	return p.cfg.IncludeUnchangedSources
}

func (p *customDetectionPolicy) Validate() error {
	pairer := p.cfg.Pairer
	if fn, ok := pairer.(PairerFunc); ok && fn == nil {
		pairer = nil
	}
	scorer := p.cfg.Scorer
	if fn, ok := scorer.(ScorerFunc); ok && fn == nil {
		scorer = nil
	}
	if pairer == nil {
		return &InvalidComparisonOptionsError{
			Option: "Pairer",
			Reason: "custom detection policy requires a non-nil Pairer",
		}
	}
	if sc := scorerScheme(scorer); p.cfg.Scheme != "" && sc != "" && p.cfg.Scheme != sc {
		return &InvalidComparisonOptionsError{
			Option: "Scheme",
			Value:  string(p.cfg.Scheme),
			Reason: fmt.Sprintf("policy scheme %q does not match scorer scheme %q", p.cfg.Scheme, sc),
		}
	}
	return nil
}

func (p *customDetectionPolicy) Detect(ctx context.Context, req PolicyRequest) (DetectionReport, error) {
	if ctx == nil {
		panic("diff: nil context.Context in DetectionPolicy.Detect is misuse")
	}
	if err := ctx.Err(); err != nil {
		return DetectionReport{}, err
	}
	tracker := resolveBoundTracker(req, p.Name(), p.Scheme())
	sources, destinations := buildCustomCandidates(
		req.Differences,
		req.CopySources,
		p.cfg.IncludeModifiedSources,
		p.cfg.IncludeUnchangedSources,
	)

	tracker.evidence.PolicyName = p.Name()
	tracker.evidence.ScoreScheme = p.Scheme()
	tracker.evidence.CandidateSources = len(sources)
	tracker.evidence.CandidateDestinations = len(destinations)

	var wrappedScorer Scorer
	if p.cfg.Scorer != nil {
		wrappedScorer = &boundedScorer{
			base:    p.cfg.Scorer,
			tracker: tracker,
		}
	}

	ans, err := p.cfg.Pairer.Pair(ctx, PairRequest{
		Differences:  slices.Clone(req.Differences),
		Sources:      sources,
		Destinations: destinations,
		Scorer:       wrappedScorer,
		Content:      tracker.contentSource(),
	})
	if err != nil {
		return DetectionReport{}, err
	}

	return applyValidatedPairAnswer(
		p.Name(),
		p.Scheme(),
		p.cfg.AllowCopies,
		req.Differences,
		sources,
		destinations,
		ans,
		tracker,
	)
}

func buildCustomCandidates(
	diffs []TreeDifference,
	copySources []Side,
	includeModified bool,
	includeUnchanged bool,
) (sources, destinations []PairCandidate) {
	diffByOldPath := make(map[string]int, len(diffs))
	for i, d := range diffs {
		st := d.Status
		if st == 0 {
			st = ComputeStructuralStatus(d)
		}
		if !d.Old.Present && d.New.Present {
			destinations = append(destinations, PairCandidate{
				Index:                i,
				Side:                 d.New,
				OriginalStatus:       StatusAdded,
				BrokenPair:           d.BrokenPair,
				RetainedRewriteScore: d.Score,
			})
			continue
		}
		if d.Old.Present && !d.New.Present {
			sources = append(sources, PairCandidate{
				Index:                i,
				Side:                 d.Old,
				OriginalStatus:       StatusDeleted,
				BrokenPair:           d.BrokenPair,
				RetainedRewriteScore: d.Score,
			})
			diffByOldPath[d.Old.Path] = len(sources) - 1
			continue
		}
		if d.Old.Present && d.New.Present && st != StatusUnmerged {
			diffByOldPath[d.Old.Path] = -1
			if includeModified && st != StatusUnknown {
				sources = append(sources, PairCandidate{
					Index:          i,
					Side:           d.Old,
					OriginalStatus: st,
				})
			} else if includeUnchanged && st == StatusUnknown {
				sources = append(sources, PairCandidate{
					Index:          i,
					Side:           d.Old,
					OriginalStatus: StatusUnknown,
				})
			}
		}
	}

	if includeUnchanged && len(copySources) > 0 {
		// Interleave unchanged CopySources with diff sources in native tree walk order.
		interleaved := make([]PairCandidate, 0, len(sources)+len(copySources))
		srcIdx := 0
		for csIdx, cs := range copySources {
			for srcIdx < len(sources) && CompareTreePaths(
				sources[srcIdx].Side.Path, sources[srcIdx].Side.Mode == object.ModeDir,
				cs.Path, cs.Mode == object.ModeDir,
			) < 0 {
				interleaved = append(interleaved, sources[srcIdx])
				srcIdx++
			}
			if _, exists := diffByOldPath[cs.Path]; exists {
				for srcIdx < len(sources) && sources[srcIdx].Side.Path == cs.Path {
					interleaved = append(interleaved, sources[srcIdx])
					srcIdx++
				}
				continue
			}
			interleaved = append(interleaved, PairCandidate{
				Index:             csIdx,
				FromCopyInventory: true,
				Side:              cs,
				OriginalStatus:    StatusUnknown,
			})
		}
		for ; srcIdx < len(sources); srcIdx++ {
			interleaved = append(interleaved, sources[srcIdx])
		}
		sources = interleaved
	}
	return sources, destinations
}

func applyValidatedPairAnswer(
	policyName string,
	scheme ScoreScheme,
	allowCopies bool,
	diffs []TreeDifference,
	sources []PairCandidate,
	destinations []PairCandidate,
	ans PairAnswer,
	tracker *boundTracker,
) (DetectionReport, error) {
	usedDst := make(map[int]bool, len(ans.Pairs))
	type srcUsage struct {
		count    int
		consumed bool
		renamed  bool
	}
	usedSrc := make(map[int]*srcUsage, len(ans.Pairs))

	// Validate all decisions before yielding any affected pairing.
	for k, dec := range ans.Pairs {
		if dec.SourceCandidateIndex < 0 || dec.SourceCandidateIndex >= len(sources) {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.SourceCandidateIndex",
				Value:  fmt.Sprintf("%d", dec.SourceCandidateIndex),
				Reason: fmt.Sprintf("pair decision %d references unknown source candidate index", k),
			}
		}
		if dec.DestinationCandidateIndex < 0 || dec.DestinationCandidateIndex >= len(destinations) {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.DestinationCandidateIndex",
				Value:  fmt.Sprintf("%d", dec.DestinationCandidateIndex),
				Reason: fmt.Sprintf("pair decision %d references unknown destination candidate index", k),
			}
		}
		if usedDst[dec.DestinationCandidateIndex] {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.DestinationCandidateIndex",
				Value:  fmt.Sprintf("%d", dec.DestinationCandidateIndex),
				Reason: "destination candidate consumed by more than one pairing",
			}
		}
		usedDst[dec.DestinationCandidateIndex] = true

		if dec.Status != StatusRenamed && dec.Status != StatusCopied {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.Status",
				Value:  dec.Status.String(),
				Reason: "pairing status must be R (renamed) or C (copied)",
			}
		}

		if dec.Score.Value < 0 {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.Score",
				Value:  fmt.Sprintf("%d", dec.Score.Value),
				Reason: "pairing score must be non-negative",
			}
		}
		if dec.Score.Scheme != "" && dec.Score.Scheme != scheme {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.Score.Scheme",
				Value:  string(dec.Score.Scheme),
				Reason: fmt.Sprintf("pairing score scheme %q does not match policy scheme %q", dec.Score.Scheme, scheme),
			}
		}
		if scheme == SchemeGit60000 && dec.Score.Value > MaxGitScore {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.Score",
				Value:  fmt.Sprintf("%d", dec.Score.Value),
				Reason: "Git score must be in 0..60000",
			}
		}

		srcCand := sources[dec.SourceCandidateIndex]
		isDeletionSource := !srcCand.FromCopyInventory && srcCand.OriginalStatus == StatusDeleted
		if (dec.ConsumeSource || dec.Status == StatusRenamed) && !isDeletionSource {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.ConsumeSource",
				Value:  srcCand.Side.Path,
				Reason: "cannot consume or rename-withdraw a non-deleted source occurrence",
			}
		}
		if dec.Status == StatusRenamed && !dec.ConsumeSource {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.ConsumeSource",
				Value:  srcCand.Side.Path,
				Reason: "StatusRenamed requires ConsumeSource=true",
			}
		}
		if dec.Status == StatusCopied && dec.ConsumeSource && len(ans.Pairs) == 1 {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.ConsumeSource",
				Value:  srcCand.Side.Path,
				Reason: "StatusCopied cannot withdraw its source without another rename consuming it",
			}
		}

		u := usedSrc[dec.SourceCandidateIndex]
		if u == nil {
			u = &srcUsage{}
			usedSrc[dec.SourceCandidateIndex] = u
		}
		u.count++
		if u.count > 1 && !allowCopies {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.SourceCandidateIndex",
				Value:  srcCand.Side.Path,
				Reason: "source reused multiple times when copies are disabled",
			}
		}
		if dec.Status == StatusRenamed {
			if u.renamed {
				return DetectionReport{}, &InvalidComparisonOptionsError{
					Option: "PairDecision.Status",
					Value:  srcCand.Side.Path,
					Reason: "source cannot be consumed as StatusRenamed more than once",
				}
			}
			u.renamed = true
		}
		if dec.ConsumeSource {
			u.consumed = true
		}
	}

	// Verify multi-use consistency: if a deletion source is marked consumed in
	// any decision, exactly one decision for that source must be StatusRenamed.
	for srcCandIdx, u := range usedSrc {
		if u.consumed && !u.renamed {
			return DetectionReport{}, &InvalidComparisonOptionsError{
				Option: "PairDecision.ConsumeSource",
				Value:  sources[srcCandIdx].Side.Path,
				Reason: "consumed deletion source has no StatusRenamed pairing",
			}
		}
	}

	// Build output differences and evidence.
	consumedDelDiffIdx := make(map[int]bool)
	dstReplacementByDiffIdx := make(map[int]TreeDifference, len(ans.Pairs))
	pairEvidences := make([]PairEvidence, 0, len(ans.Pairs))
	var consumedDelList, consumedDstList []int

	for _, dec := range ans.Pairs {
		srcCand := sources[dec.SourceCandidateIndex]
		dstCand := destinations[dec.DestinationCandidateIndex]
		sc := dec.Score
		if sc.Scheme == "" {
			sc.Scheme = scheme
		}
		if sc.Provenance == ScoreProvenanceNone {
			sc.Provenance = ScoreProvenanceDetected
			sc.UnroundedKnown = true
		}
		pass := dec.Pass
		if pass == "" {
			pass = PassCustom
		}
		ev := PairEvidence{
			PolicyName:        policyName,
			Pass:              pass,
			SourceIndex:       srcCand.Index,
			FromCopyInventory: srcCand.FromCopyInventory,
			DestinationIndex:  dstCand.Index,
			Source:            srcCand.Side,
			Destination:       dstCand.Side,
			Score:             sc,
			SourceConsumed:    dec.ConsumeSource,
		}
		pairEvidences = append(pairEvidences, ev)
		evCopy := ev

		pairedDiff := TreeDifference{
			Path:     dstCand.Side.Path,
			Old:      srcCand.Side,
			New:      dstCand.Side,
			Status:   dec.Status,
			Score:    sc,
			Evidence: &evCopy,
		}
		dstReplacementByDiffIdx[dstCand.Index] = pairedDiff
		consumedDstList = append(consumedDstList, dstCand.Index)

		if dec.ConsumeSource && !srcCand.FromCopyInventory {
			if !consumedDelDiffIdx[srcCand.Index] {
				consumedDelDiffIdx[srcCand.Index] = true
				consumedDelList = append(consumedDelList, srcCand.Index)
			}
		}
	}

	outDiffs := make([]TreeDifference, 0, len(diffs))
	for i, d := range diffs {
		if consumedDelDiffIdx[i] {
			continue
		}
		if rep, ok := dstReplacementByDiffIdx[i]; ok {
			outDiffs = append(outDiffs, rep)
			continue
		}
		outDiffs = append(outDiffs, d)
	}

	ev := tracker.snapshotEvidence()
	ev.PolicyName = policyName
	ev.ScoreScheme = scheme
	ev.PassesRun = slices.Clone(ans.PassesRun)
	ev.PassesSkipped = slices.Clone(ans.PassesSkipped)
	ev.Pairs = pairEvidences
	ev.ConsumedDeletionIndices = consumedDelList
	ev.ConsumedDestinationIndices = consumedDstList
	ev.RemainingSources = ans.RemainingSources
	ev.RemainingDestinations = ans.RemainingDestinations
	ev.RemainingUnknown = ans.RemainingUnknown
	ev.ExhaustiveSkipped = ans.ExhaustiveSkipped
	ev.DegradedHarderCopies = ans.DegradedHarderCopies
	ev.SuggestedLimit = ans.SuggestedLimit
	ev.ConfiguredLimit = ans.ConfiguredLimit

	return DetectionReport{
		Differences: outDiffs,
		Evidence:    ev,
	}, nil
}

// DetectionOptions configures Detect without consulting ambient configuration.
type DetectionOptions struct {
	// Policy selects the movement detection policy (such as
	// GitDetectionPolicy(gitOpts)). When nil, detection is disabled and leaves
	// Differences unchanged.
	Policy DetectionPolicy
	// Content supplies blob sizes and content bytes when requested by the policy.
	Content ContentSource
	// CopySources supplies the complete selected old-side entry inventory when
	// harder copy detection (-C -C / --find-copies-harder) or an unchanged-source
	// policy is active.
	CopySources []Side
	// Bounds optionally limits scoring invocations and delivered content bytes,
	// where unset (the zero value) is unbounded and >= 0 enforces that exact limit
	// (opt.Of[int64](0) admitting none).
	Bounds DetectionBounds
}

// DefaultDetectionOptions returns DetectionOptions with detection disabled and
// unbounded DetectionBounds.
func DefaultDetectionOptions() DetectionOptions {
	return DetectionOptions{
		Bounds: DefaultDetectionBounds(),
	}
}

// ValidateDetectionOptions validates opts ahead of candidate path checks and
// cancellation.
func ValidateDetectionOptions(opts DetectionOptions) (DetectionPolicy, error) {
	if maxInv, ok := opts.Bounds.MaxScoringInvocations.Get(); ok && maxInv < 0 {
		return nil, &InvalidComparisonOptionsError{
			Option: "Bounds.MaxScoringInvocations",
			Value:  fmt.Sprintf("%d", maxInv),
			Reason: "max scoring invocations bound must be non-negative when set",
		}
	}
	if maxBytes, ok := opts.Bounds.MaxContentBytes.Get(); ok && maxBytes < 0 {
		return nil, &InvalidComparisonOptionsError{
			Option: "Bounds.MaxContentBytes",
			Value:  fmt.Sprintf("%d", maxBytes),
			Reason: "max content bytes bound must be non-negative when set",
		}
	}

	policy := opts.Policy
	if fn, ok := policy.(DetectionPolicyFunc); ok && fn == nil {
		policy = nil
	}
	if policy == nil {
		return nil, nil
	}
	if pv, ok := policy.(PolicyValidator); ok {
		if err := pv.Validate(); err != nil {
			return nil, err
		}
	}
	if cir, ok := policy.(CopyInventoryRequirer); ok && cir.RequiresCopyInventory() && opts.CopySources == nil {
		return nil, &InvalidComparisonOptionsError{
			Option: "CopySources",
			Reason: "harder copy detection requires a non-nil CopySources inventory",
		}
	}
	return policy, nil
}

// Detect runs movement/similarity detection over diffs according to opts,
// leaving the caller's diffs slice unmodified and returning the post-detection
// differences and DetectionEvidence.
func Detect(ctx context.Context, diffs []TreeDifference, opts DetectionOptions) (DetectionReport, error) {
	if ctx == nil {
		panic("diff: nil context.Context in Detect is misuse")
	}
	// 1. Validate options and bounds first.
	policy, err := ValidateDetectionOptions(opts)
	if err != nil {
		return DetectionReport{}, err
	}

	// 2. Validate candidate descriptors before initial cancellation.
	if err := ValidateCandidatePaths(diffs, opts.CopySources); err != nil {
		return DetectionReport{}, err
	}

	// 3. Check already-raised cancellation before invoking policy or content
	// providers.
	if err := ctx.Err(); err != nil {
		return DetectionReport{}, err
	}

	clonedDiffs := cloneDifferences(diffs)
	if policy == nil {
		return DetectionReport{
			Differences: clonedDiffs,
			Evidence: DetectionEvidence{
				PolicyName:  "none",
				ScoreScheme: SchemeGit60000,
			},
		}, nil
	}

	pName := policyNameOf(policy)
	pScheme := policySchemeOf(policy)
	_, hasOpener := UnwrapContentSourceAs[SideOpener](opts.Content)
	tracker := &boundTracker{
		base:      opts.Content,
		hasOpener: hasOpener,
		bounds:    opts.Bounds,
		evidence: DetectionEvidence{
			PolicyName:  pName,
			ScoreScheme: pScheme,
		},
	}

	rep, err := policy.Detect(ctx, PolicyRequest{
		Differences: clonedDiffs,
		CopySources: slices.Clone(opts.CopySources),
		Content:     tracker.contentSource(),
	})
	if err != nil {
		return DetectionReport{}, err
	}
	if rep.Evidence.PolicyName == "" {
		rep.Evidence.PolicyName = pName
	}
	if rep.Evidence.ScoreScheme == "" {
		rep.Evidence.ScoreScheme = pScheme
	}
	if rep.Evidence.ContentBytesDelivered == 0 && tracker.contentBytesDelivered > 0 {
		rep.Evidence.ContentBytesDelivered = tracker.contentBytesDelivered
	}
	return rep, nil
}

func cloneDifferences(diffs []TreeDifference) []TreeDifference {
	if len(diffs) == 0 {
		return nil
	}
	out := slices.Clone(diffs)
	for i := range out {
		if out[i].Evidence != nil {
			evCopy := *out[i].Evidence
			out[i].Evidence = &evCopy
		}
	}
	return out
}

type boundTracker struct {
	base                  ContentSource
	hasOpener             bool
	bounds                DetectionBounds
	scoringInvocations    uint64
	contentBytesDelivered uint64
	evidence              DetectionEvidence
}

func (t *boundTracker) contentSource() ContentSource {
	if t.hasOpener {
		return &boundTrackerWithOpener{boundTracker: t}
	}
	return t
}

func (t *boundTracker) UnwrapContentSource() ContentSource {
	return t.base
}

func (t *boundTracker) checkScoringInvocation() error {
	next := t.scoringInvocations + 1
	if maxInv, ok := t.bounds.MaxScoringInvocations.Get(); ok && next > uint64(maxInv) {
		return &DetectionLimitExceededError{
			LimitKind:       LimitScoringInvocations,
			Bound:           uint64(maxInv),
			Observed:        next,
			PartialEvidence: t.snapshotEvidence(),
		}
	}
	t.scoringInvocations = next
	return nil
}

func (t *boundTracker) Size(ctx context.Context, side Side) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if t.base == nil {
		return 0, &CapabilityUnavailableError{
			Capability: "content_source",
			Role:       "detection",
			Reason:     "content capability is required for content-based similarity scoring",
		}
	}
	return t.base.Size(ctx, side)
}

func (t *boundTracker) Read(ctx context.Context, side Side) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.base == nil {
		return nil, &CapabilityUnavailableError{
			Capability: "content_source",
			Role:       "detection",
			Reason:     "content capability is required for content-based similarity scoring",
		}
	}
	maxBytes, hasMaxBytes := t.bounds.MaxContentBytes.Get()
	if hasMaxBytes {
		bound := uint64(maxBytes)
		sz, err := t.base.Size(ctx, side)
		if err != nil {
			return nil, err
		}
		next := t.contentBytesDelivered + sz
		if next > bound || (bound == 0 && sz == 0) {
			observed := next
			if bound == 0 && observed == 0 {
				observed = 1
			}
			return nil, &DetectionLimitExceededError{
				LimitKind:       LimitContentBytes,
				Bound:           bound,
				Observed:        observed,
				PartialEvidence: t.snapshotEvidence(),
			}
		}
	}
	data, err := t.base.Read(ctx, side)
	if err != nil {
		return nil, err
	}
	next := t.contentBytesDelivered + uint64(len(data))
	if hasMaxBytes {
		bound := uint64(maxBytes)
		if next > bound {
			return nil, &DetectionLimitExceededError{
				LimitKind:       LimitContentBytes,
				Bound:           bound,
				Observed:        next,
				PartialEvidence: t.snapshotEvidence(),
			}
		}
	}
	t.contentBytesDelivered = next
	return data, nil
}

type boundTrackerWithOpener struct {
	*boundTracker
}

func (t *boundTrackerWithOpener) Open(ctx context.Context, side Side) (io.ReadCloser, uint64, error) {
	if ctx == nil {
		panic("diff: nil context.Context in SideOpener.Open is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	opener, ok := UnwrapContentSourceAs[SideOpener](t.base)
	if !ok || t.base == nil {
		return nil, 0, &CapabilityUnavailableError{
			Capability: "content_source",
			Role:       "detection",
			Reason:     "streaming content capability is unavailable",
		}
	}
	maxBytes, hasMaxBytes := t.bounds.MaxContentBytes.Get()
	if hasMaxBytes && maxBytes == 0 {
		sz, err := t.base.Size(ctx, side)
		if err != nil {
			return nil, 0, err
		}
		observed := t.contentBytesDelivered + sz
		if observed == 0 {
			observed = 1
		}
		return nil, 0, &DetectionLimitExceededError{
			LimitKind:       LimitContentBytes,
			Bound:           0,
			Observed:        observed,
			PartialEvidence: t.snapshotEvidence(),
		}
	}
	rc, sz, err := opener.Open(ctx, side)
	if err != nil {
		return nil, 0, err
	}
	return &boundTrackedReadCloser{
		tracker:     t.boundTracker,
		rc:          rc,
		maxBytes:    uint64(maxBytes),
		hasMaxBytes: hasMaxBytes,
	}, sz, nil
}

type boundTrackedReadCloser struct {
	tracker     *boundTracker
	rc          io.ReadCloser
	maxBytes    uint64
	hasMaxBytes bool
	exceededErr error
}

func (r *boundTrackedReadCloser) Read(p []byte) (int, error) {
	if r.exceededErr != nil {
		return 0, r.exceededErr
	}
	if len(p) == 0 {
		return r.rc.Read(p)
	}
	readBuf := p
	if r.hasMaxBytes {
		if r.tracker.contentBytesDelivered > r.maxBytes {
			r.exceededErr = &DetectionLimitExceededError{
				LimitKind:       LimitContentBytes,
				Bound:           r.maxBytes,
				Observed:        r.tracker.contentBytesDelivered,
				PartialEvidence: r.tracker.snapshotEvidence(),
			}
			return 0, r.exceededErr
		}
		rem := r.maxBytes - r.tracker.contentBytesDelivered
		if uint64(len(readBuf)) > rem+1 {
			readBuf = readBuf[:int(rem+1)]
		}
	}
	n, err := r.rc.Read(readBuf)
	if n > 0 {
		next := r.tracker.contentBytesDelivered + uint64(n)
		if r.hasMaxBytes && next > r.maxBytes {
			clear(readBuf[:n])
			r.exceededErr = &DetectionLimitExceededError{
				LimitKind:       LimitContentBytes,
				Bound:           r.maxBytes,
				Observed:        next,
				PartialEvidence: r.tracker.snapshotEvidence(),
			}
			return 0, r.exceededErr
		}
		r.tracker.contentBytesDelivered = next
	}
	return n, err
}

func (r *boundTrackedReadCloser) Close() error {
	return r.rc.Close()
}

func (t *boundTracker) snapshotEvidence() DetectionEvidence {
	ev := t.evidence
	ev.PassesRun = slices.Clone(t.evidence.PassesRun)
	ev.PassesSkipped = slices.Clone(t.evidence.PassesSkipped)
	ev.Pairs = slices.Clone(t.evidence.Pairs)
	ev.ConsumedDeletionIndices = slices.Clone(t.evidence.ConsumedDeletionIndices)
	ev.ConsumedDestinationIndices = slices.Clone(t.evidence.ConsumedDestinationIndices)
	ev.ScoringInvocations = t.scoringInvocations
	ev.ContentBytesDelivered = t.contentBytesDelivered
	return ev
}

type boundedScorer struct {
	base    Scorer
	tracker *boundTracker
}

func (s *boundedScorer) Scheme() ScoreScheme {
	return scorerScheme(s.base)
}

func (s *boundedScorer) Score(ctx context.Context, req ScoreRequest) (Score, error) {
	if err := ctx.Err(); err != nil {
		return Score{}, err
	}
	if err := s.tracker.checkScoringInvocation(); err != nil {
		return Score{}, err
	}
	req.Content = s.tracker.contentSource()
	return s.base.Score(ctx, req)
}
