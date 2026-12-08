package diff

import (
	"context"
	"sync"

	"github.com/greatliontech/git-go/object"
)

// BasenameMinimum computes the basename similarity threshold in exact integer
// arithmetic: `T + floor(F * (60000 - T) / 100)`. Negative minScore values
// default to DefaultSimilarityMinimum (30000), whereas 0 means literal 0.
func BasenameMinimum(minScore, factor int) int {
	if minScore < 0 {
		minScore = DefaultSimilarityMinimum
	}
	return minScore + (factor*(MaxGitScore-minScore))/100
}

// IsEmptyBlobID reports whether id is the canonical empty-blob object ID for
// its hash format.
func IsEmptyBlobID(id object.ID) bool {
	return object.IsEmptyBlob(id)
}

// GitScorerOptions configures the chunk-spectrum Scorer.
type GitScorerOptions struct {
	// Binary optionally resolves per-path text/binary scoring modes before
	// automatic NUL-byte scanning.
	Binary BinaryResolver
	// BinaryClassifier optionally overrides the automatic 8,000-byte NUL prefix
	// scan when Binary is nil or returns diff.BinaryAuto.
	BinaryClassifier BinaryClassifier
}

// DefaultGitScorerOptions returns [GitScorerOptions] with automatic 8,000-byte
// NUL-prefix binary classification.
func DefaultGitScorerOptions() GitScorerOptions {
	return GitScorerOptions{}
}

// NewGitScorer constructs a Scorer implementing chunk-spectrum similarity
// estimation, caching per-side sizes and chunk spectrums across matrix
// comparisons so each blob's stream is read at most once and only after passing
// SizeAdmissible.
func NewGitScorer(opts GitScorerOptions) Scorer {
	return &gitScorer{
		opts:  opts,
		cache: make(map[sideCacheKey]cachedSideSpectrum),
	}
}

type sideCacheKey struct {
	path string
	id   object.ID
	mode object.Mode
}

type cachedSideSpectrum struct {
	sizeKnown     bool
	size          uint64
	spectrumKnown bool
	spectrum      Spectrum
}

type gitScorer struct {
	opts  GitScorerOptions
	mu    sync.Mutex
	cache map[sideCacheKey]cachedSideSpectrum
}

func (s *gitScorer) Scheme() ScoreScheme {
	return SchemeGit60000
}

func cacheKeyOf(side Side) (sideCacheKey, bool) {
	if side.ID.IsAbsent() {
		return sideCacheKey{}, false
	}
	return sideCacheKey{path: side.Path, id: side.ID, mode: side.Mode}, true
}

func (s *gitScorer) lookupEntry(k sideCacheKey, cacheable bool) cachedSideSpectrum {
	if !cacheable {
		return cachedSideSpectrum{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cache[k]
}

func (s *gitScorer) storeSize(k sideCacheKey, cacheable bool, sz uint64) cachedSideSpectrum {
	if !cacheable {
		return cachedSideSpectrum{sizeKnown: true, size: sz}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.cache[k]
	if !e.sizeKnown {
		e.size = sz
		e.sizeKnown = true
		s.cache[k] = e
	}
	return e
}

func (s *gitScorer) storeSpectrum(k sideCacheKey, cacheable bool, sz uint64, spec Spectrum) cachedSideSpectrum {
	if !cacheable {
		return cachedSideSpectrum{sizeKnown: true, size: sz, spectrumKnown: true, spectrum: spec}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.cache[k]
	if !e.spectrumKnown {
		e.spectrum = spec
		e.spectrumKnown = true
		s.cache[k] = e
	}
	return e
}

func (s *gitScorer) Score(ctx context.Context, req ScoreRequest) (Score, error) {
	if ctx == nil {
		panic("diff: nil context.Context in Scorer.Score is misuse")
	}
	if err := ctx.Err(); err != nil {
		return Score{}, err
	}
	if !IsRegularOrExecutableMode(req.Source.Mode) || !IsRegularOrExecutableMode(req.Destination.Mode) {
		return GitScore(0), nil
	}
	if req.Content == nil {
		return Score{}, &CapabilityUnavailableError{
			Capability: "content_source",
			Role:       "detection",
			Reason:     "content capability is required for Git similarity scoring",
		}
	}

	srcKey, srcCacheable := cacheKeyOf(req.Source)
	dstKey, dstCacheable := cacheKeyOf(req.Destination)
	srcEntry := s.lookupEntry(srcKey, srcCacheable)
	dstEntry := s.lookupEntry(dstKey, dstCacheable)

	srcCtx := WithSideDirection(ctx, false)
	dstCtx := WithSideDirection(ctx, true)

	// 1. Obtain sizes first before opening either blob's content stream.
	if !srcEntry.sizeKnown {
		sz, err := req.Content.Size(srcCtx, req.Source)
		if err != nil {
			return Score{}, err
		}
		srcEntry = s.storeSize(srcKey, srcCacheable, sz)
	}
	if !dstEntry.sizeKnown {
		sz, err := req.Content.Size(dstCtx, req.Destination)
		if err != nil {
			return Score{}, err
		}
		dstEntry = s.storeSize(dstKey, dstCacheable, sz)
	}

	// 2. Check size admissibility before reading either blob's content.
	if !SizeAdmissible(srcEntry.size, dstEntry.size, req.MinimumScore) {
		return GitScore(0), nil
	}

	// 3. Populate chunk spectrums only for size-admissible candidates.
	if !srcEntry.spectrumKnown {
		data, err := req.Content.Read(srcCtx, req.Source)
		if err != nil {
			return Score{}, err
		}
		isBin, err := ClassifyScoringBinaryWithClassifier(ctx, req.Source.Path, data, s.opts.Binary, s.opts.BinaryClassifier)
		if err != nil {
			return Score{}, err
		}
		srcEntry = s.storeSpectrum(srcKey, srcCacheable, srcEntry.size, ComputeSpectrum(data, isBin))
	}
	if !dstEntry.spectrumKnown {
		data, err := req.Content.Read(dstCtx, req.Destination)
		if err != nil {
			return Score{}, err
		}
		isBin, err := ClassifyScoringBinaryWithClassifier(ctx, req.Destination.Path, data, s.opts.Binary, s.opts.BinaryClassifier)
		if err != nil {
			return Score{}, err
		}
		dstEntry = s.storeSpectrum(dstKey, dstCacheable, dstEntry.size, ComputeSpectrum(data, isBin))
	}

	srcCopied, _ := CompareSpectrums(srcEntry.spectrum, dstEntry.spectrum)
	val := ScoreValue(srcCopied, srcEntry.size, dstEntry.size)
	return GitScore(val), nil
}
