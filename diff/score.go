package diff

import "fmt"

// ScoreScheme identifies the numeric scale and comparison semantics of a
// similarity or rewrite score.
type ScoreScheme string

const (
	// SchemeGit60000 is the standard 0..60000 integer similarity and rewrite
	// score scale, where 60000 represents 100%.
	SchemeGit60000 ScoreScheme = "git-60000"
)

// MaxGitScore is the maximum score (60000) in SchemeGit60000, representing
// 100% similarity or a complete rewrite.
const MaxGitScore = 60000

// ScoreProvenance identifies how a Score value was produced.
type ScoreProvenance uint8

const (
	// ScoreProvenanceNone indicates no score is present.
	ScoreProvenanceNone ScoreProvenance = iota
	// ScoreProvenanceDetected indicates an unrounded score computed during
	// detection or rewrite breaking.
	ScoreProvenanceDetected
	// ScoreProvenanceRawAdapter indicates a percentage*600 adapter score
	// reconstructed from a wire similarity percentage, where the original
	// unrounded detection score is unavailable.
	ScoreProvenanceRawAdapter
	// ScoreProvenanceConverted indicates a score converted from another ScoreScheme
	// via an explicit ScoreConverter.
	ScoreProvenanceConverted
)

// Score represents a similarity or rewrite score together with its declared
// scheme and provenance.
type Score struct {
	// Value is the integer score in Scheme.
	Value int
	// Scheme is the score's active scale (e.g., SchemeGit60000).
	Scheme ScoreScheme
	// OriginalScheme records the source scheme when Provenance is
	// ScoreProvenanceConverted.
	OriginalScheme ScoreScheme
	// Provenance records how Value was obtained.
	Provenance ScoreProvenance
	// UnroundedKnown is true when Value is the exact unrounded detection score
	// and false when reconstructed from a rounded wire percentage.
	UnroundedKnown bool
}

// GitScore constructs a detected unrounded Score in SchemeGit60000.
func GitScore(val int) Score {
	return Score{
		Value:          val,
		Scheme:         SchemeGit60000,
		Provenance:     ScoreProvenanceDetected,
		UnroundedKnown: true,
	}
}

// RawAdapterGitScore constructs a percentage*600 adapter Score reconstructed
// from a wire percentage (0..100) with UnroundedKnown == false.
func RawAdapterGitScore(percent int) Score {
	return Score{
		Value:          percent * 600,
		Scheme:         SchemeGit60000,
		Provenance:     ScoreProvenanceRawAdapter,
		UnroundedKnown: false,
	}
}

// ScoreConverter converts a non-Git Score into a 0..60000 Git score for raw or
// patch wire rendering.
type ScoreConverter interface {
	ToGitScore(score Score) (int, error)
}

// ScoreConverterFunc adapts an ordinary function to ScoreConverter.
type ScoreConverterFunc func(score Score) (int, error)

// ToGitScore implements ScoreConverter.
func (f ScoreConverterFunc) ToGitScore(score Score) (int, error) {
	if f == nil {
		return 0, &CapabilityUnavailableError{
			Capability: "score_converter",
			Role:       "score_rendering",
			Reason:     fmt.Sprintf("cannot render score scheme %q as Git similarity percentage without a ScoreConverter", score.Scheme),
		}
	}
	return f(score)
}

// ConvertToGitScore converts score into SchemeGit60000 using converter when
// score.Scheme != SchemeGit60000, preserving score.Scheme in OriginalScheme and
// setting Provenance to ScoreProvenanceConverted, or failing with
// ErrCapabilityUnavailable when converter is nil.
func ConvertToGitScore(score Score, converter ScoreConverter) (Score, error) {
	if fn, ok := converter.(ScoreConverterFunc); ok && fn == nil {
		converter = nil
	}
	if score.Provenance == ScoreProvenanceNone && score.Scheme == "" {
		return Score{Scheme: SchemeGit60000}, nil
	}
	if score.Scheme == "" || score.Scheme == SchemeGit60000 {
		if score.Scheme == "" {
			score.Scheme = SchemeGit60000
		}
		return score, nil
	}
	if converter == nil {
		return Score{}, &CapabilityUnavailableError{
			Capability: "score_converter",
			Role:       "score_rendering",
			Reason:     fmt.Sprintf("cannot render score scheme %q as Git similarity percentage without a ScoreConverter", score.Scheme),
		}
	}
	gitVal, err := converter.ToGitScore(score)
	if err != nil {
		return Score{}, err
	}
	if gitVal < 0 || gitVal > MaxGitScore {
		return Score{}, &InvalidComparisonOptionsError{
			Option: "ScoreConverter",
			Value:  fmt.Sprintf("%d", gitVal),
			Reason: "converted Git score must be in 0..60000",
		}
	}
	return Score{
		Value:          gitVal,
		Scheme:         SchemeGit60000,
		OriginalScheme: score.Scheme,
		Provenance:     ScoreProvenanceConverted,
		UnroundedKnown: score.UnroundedKnown,
	}, nil
}

// GitSimilarityPercent returns the rounded-down 0..100 similarity percentage
// floor(score * 100 / 60000) for a SchemeGit60000 score, or converts a non-Git
// score using converter, failing with ErrCapabilityUnavailable if score uses a
// non-Git scheme and converter is nil.
func GitSimilarityPercent(score Score, converter ScoreConverter) (int, error) {
	converted, err := ConvertToGitScore(score, converter)
	if err != nil {
		return 0, err
	}
	if converted.Value <= 0 {
		return 0, nil
	}
	if converted.Value >= MaxGitScore {
		return 100, nil
	}
	return (converted.Value * 100) / MaxGitScore, nil
}
