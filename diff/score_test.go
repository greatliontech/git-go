package diff_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestScoreConversionAndSimilarityPercentage(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rename-detect-score-scheme",
		"REQ-rename-detect-score-rendering",
	)

	zeroConv, err := diff.ConvertToGitScore(diff.Score{}, nil)
	if err != nil || zeroConv.Scheme != diff.SchemeGit60000 || zeroConv.Value != 0 {
		t.Fatalf("ConvertToGitScore(zero) = (%+v, %v)", zeroConv, err)
	}

	emptySchemeDetected, err := diff.ConvertToGitScore(diff.Score{
		Value:      30000,
		Provenance: diff.ScoreProvenanceDetected,
	}, nil)
	if err != nil || emptySchemeDetected.Scheme != diff.SchemeGit60000 || emptySchemeDetected.Value != 30000 {
		t.Fatalf("ConvertToGitScore(empty scheme) = (%+v, %v)", emptySchemeDetected, err)
	}

	pct, err := diff.GitSimilarityPercent(diff.GitScore(59999), nil)
	if err != nil || pct != 99 {
		t.Fatalf("GitSimilarityPercent(59999) = (%d, %v), want (99, nil)", pct, err)
	}
	pct, err = diff.GitSimilarityPercent(diff.GitScore(60000), nil)
	if err != nil || pct != 100 {
		t.Fatalf("GitSimilarityPercent(60000) = (%d, %v), want (100, nil)", pct, err)
	}
	pct, err = diff.GitSimilarityPercent(diff.GitScore(-5), nil)
	if err != nil || pct != 0 {
		t.Fatalf("GitSimilarityPercent(-5) = (%d, %v), want (0, nil)", pct, err)
	}
	pct, err = diff.GitSimilarityPercent(diff.GitScore(65000), nil)
	if err != nil || pct != 100 {
		t.Fatalf("GitSimilarityPercent(65000) = (%d, %v), want (100, nil)", pct, err)
	}

	rawSc := diff.RawAdapterGitScore(85)
	if rawSc.Value != 85*600 || rawSc.Provenance != diff.ScoreProvenanceRawAdapter || rawSc.UnroundedKnown {
		t.Fatalf("unexpected RawAdapterGitScore(85): %+v", rawSc)
	}

	customSc := diff.Score{
		Value:          750,
		Scheme:         diff.ScoreScheme("custom-1000"),
		Provenance:     diff.ScoreProvenanceDetected,
		UnroundedKnown: true,
	}
	_, err = diff.GitSimilarityPercent(customSc, nil)
	if !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable for custom scheme without converter, got %v", err)
	}
	var capErr *diff.CapabilityUnavailableError
	if !errors.As(err, &capErr) || capErr.Capability != "score_converter" {
		t.Fatalf("expected *diff.CapabilityUnavailableError, got %T (%v)", err, err)
	}

	conv := diff.ScoreConverterFunc(func(sc diff.Score) (int, error) {
		return sc.Value * 60, nil
	})
	converted, err := diff.ConvertToGitScore(customSc, conv)
	if err != nil {
		t.Fatalf("ConvertToGitScore failed: %v", err)
	}
	if converted.Scheme != diff.SchemeGit60000 ||
		converted.OriginalScheme != diff.ScoreScheme("custom-1000") ||
		converted.Provenance != diff.ScoreProvenanceConverted ||
		converted.Value != 45000 ||
		!converted.UnroundedKnown {
		t.Fatalf("unexpected converted Score: %+v", converted)
	}
	pct, err = diff.GitSimilarityPercent(customSc, conv)
	if err != nil || pct != 75 {
		t.Fatalf("GitSimilarityPercent(customSc) = (%d, %v), want (75, nil)", pct, err)
	}

	outOfRangeConv := diff.ScoreConverterFunc(func(_ diff.Score) (int, error) {
		return 60001, nil
	})
	if _, err := diff.ConvertToGitScore(customSc, outOfRangeConv); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidComparisonOptions for converted score > 60000, got %v", err)
	}

	boom := errors.New("converter boom")
	errConv := diff.ScoreConverterFunc(func(_ diff.Score) (int, error) {
		return 0, boom
	})
	if _, err := diff.ConvertToGitScore(customSc, errConv); !errors.Is(err, boom) {
		t.Fatalf("expected converter error propagation, got %v", err)
	}

	var nilConvFunc diff.ScoreConverterFunc
	if _, err := nilConvFunc.ToGitScore(customSc); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("nil ScoreConverterFunc.ToGitScore = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := diff.ConvertToGitScore(customSc, nilConvFunc); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("ConvertToGitScore(nil ScoreConverterFunc) = %v, want ErrCapabilityUnavailable", err)
	}
}

func TestScoreProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rename-detect-score-scheme",
		"REQ-rename-detect-score-rendering",
	)
	rapid.Check(t, func(rt *rapid.T) {
		val := rapid.IntRange(0, diff.MaxGitScore).Draw(rt, "score")
		sc := diff.GitScore(val)
		pct, err := diff.GitSimilarityPercent(sc, nil)
		if err != nil {
			rt.Fatalf("GitSimilarityPercent(%d) failed: %v", val, err)
		}
		want := (val * 100) / diff.MaxGitScore
		if pct != want {
			rt.Fatalf("GitSimilarityPercent(%d) = %d, want %d", val, pct, want)
		}
	})
}
