package diff

import (
	"bytes"
	"cmp"
	"context"
	"math/bits"
	"slices"
)

const (
	// maxSpectrumChunkBytes is the maximum number of counted bytes per hashed
	// content chunk before forcing a chunk boundary.
	maxSpectrumChunkBytes = 64

	// Standard 64-bit FNV-1a parameters.
	fnv64Offset uint64 = 14695981039346656037
	fnv64Prime  uint64 = 1099511628211
)

// ChunkCount records the total counted bytes of content chunks sharing Hash.
type ChunkCount struct {
	Hash  uint64
	Count uint64
}

// Spectrum is the sparse, hash-sorted chunk spectrum of a blob's content.
type Spectrum struct {
	Entries []ChunkCount
}

// ComputeSpectrum hashes data into a 64-bit FNV-1a chunk spectrum over the
// entire slice. Chunks end at '\n' or 64 counted bytes, whichever comes first,
// with any final short chunk included. When isBinary is false, '\r' immediately
// before '\n' is omitted without advancing the chunk byte count or hash state.
func ComputeSpectrum(data []byte, isBinary bool) Spectrum {
	if len(data) == 0 {
		return Spectrum{}
	}

	raw := make([]ChunkCount, 0, len(data)/32+1)
	h := fnv64Offset
	var chunkBytes uint64

	for i := 0; i < len(data); i++ {
		c := data[i]
		if !isBinary && c == '\r' && i+1 < len(data) && data[i+1] == '\n' {
			continue
		}
		h ^= uint64(c)
		h *= fnv64Prime
		chunkBytes++
		if chunkBytes == maxSpectrumChunkBytes || c == '\n' {
			raw = append(raw, ChunkCount{Hash: h, Count: chunkBytes})
			h = fnv64Offset
			chunkBytes = 0
		}
	}
	if chunkBytes > 0 {
		raw = append(raw, ChunkCount{Hash: h, Count: chunkBytes})
	}

	slices.SortFunc(raw, func(a, b ChunkCount) int {
		return cmp.Compare(a.Hash, b.Hash)
	})

	// Coalesce identical chunk hashes by summing their counted byte lengths.
	merged := raw[:1]
	for _, entry := range raw[1:] {
		last := &merged[len(merged)-1]
		if last.Hash == entry.Hash {
			last.Count += entry.Count
		} else {
			merged = append(merged, entry)
		}
	}
	return Spectrum{Entries: merged}
}

// CompareSpectrums compares src and dst chunk counts, returning srcCopied (sum
// over matching hashes of min(src, dst)) and literalAdded (sum over hashes of
// max(0, dst - src)).
func CompareSpectrums(src, dst Spectrum) (srcCopied, literalAdded uint64) {
	sEntries := src.Entries
	dEntries := dst.Entries
	i, j := 0, 0
	for i < len(sEntries) && j < len(dEntries) {
		se := sEntries[i]
		de := dEntries[j]
		switch {
		case se.Hash < de.Hash:
			i++
		case de.Hash < se.Hash:
			literalAdded += de.Count
			j++
		default:
			if se.Count < de.Count {
				srcCopied += se.Count
				literalAdded += de.Count - se.Count
			} else {
				srcCopied += de.Count
			}
			i++
			j++
		}
	}
	for ; j < len(dEntries); j++ {
		literalAdded += dEntries[j].Count
	}
	return srcCopied, literalAdded
}

// ScoreValue computes the inexact rename/copy similarity score in 0..60000:
// `floor(srcCopied * 60000 / max(oldSize, newSize))`, or 0 when newSize == 0.
func ScoreValue(srcCopied, oldSize, newSize uint64) int {
	if newSize == 0 {
		return 0
	}
	maxSize := max(oldSize, newSize)
	if srcCopied >= maxSize {
		return MaxGitScore
	}
	hi, lo := bits.Mul64(srcCopied, uint64(MaxGitScore))
	q, _ := bits.Div64(hi, lo, maxSize)
	return int(q)
}

// SizeAdmissible reports whether oldSize and newSize can possibly reach
// minScore in SchemeGit60000: `max_size * (60000 - minScore) >= abs(oldSize -
// newSize) * 60000`.
func SizeAdmissible(oldSize, newSize uint64, minScore int) bool {
	if minScore <= 0 {
		return true
	}
	if minScore > MaxGitScore {
		return false
	}
	maxSize := max(oldSize, newSize)
	minSize := min(oldSize, newSize)
	diffSize := maxSize - minSize
	lhsHi, lhsLo := bits.Mul64(maxSize, uint64(MaxGitScore-minScore))
	rhsHi, rhsLo := bits.Mul64(diffSize, uint64(MaxGitScore))
	return lhsHi > rhsHi || (lhsHi == rhsHi && lhsLo >= rhsLo)
}

// BinaryResolver resolves per-path text/binary scoring modes from caller
// attribute or driver rules before automatic NUL-byte prefix scanning.
type BinaryResolver interface {
	ResolveBinaryMode(ctx context.Context, path string) (BinaryMode, error)
}

// BinaryResolverFunc adapts an ordinary function to BinaryResolver.
type BinaryResolverFunc func(ctx context.Context, path string) (BinaryMode, error)

// ResolveBinaryMode implements BinaryResolver.
func (f BinaryResolverFunc) ResolveBinaryMode(ctx context.Context, path string) (BinaryMode, error) {
	if ctx == nil {
		panic("diff: nil context.Context in ResolveBinaryMode is misuse")
	}
	if f == nil {
		return BinaryAuto, ctx.Err()
	}
	return f(ctx, path)
}

// ClassifyScoringBinary classifies content at path as text or binary for
// chunk-spectrum scoring: it consults resolver first when non-nil (propagating
// any error without falling back to the built-in NUL scan), and when resolver
// is nil or returns [BinaryAuto], tests whether the first 8000 bytes contain a
// NUL byte.
func ClassifyScoringBinary(
	ctx context.Context,
	path string,
	content []byte,
	resolver BinaryResolver,
) (bool, error) {
	return ClassifyScoringBinaryWithClassifier(ctx, path, content, resolver, nil)
}

// ClassifyScoringBinaryWithClassifier classifies content at path as text or
// binary for chunk-spectrum scoring: it consults resolver first when non-nil
// (propagating any error without falling back to automatic classification), and
// when resolver is nil or returns [BinaryAuto], bounds prefix to the first 8000
// bytes ([BinaryPrefixScanLen]) and consults classifier when non-nil or tests
// whether prefix contains a NUL byte otherwise.
func ClassifyScoringBinaryWithClassifier(
	ctx context.Context,
	path string,
	content []byte,
	resolver BinaryResolver,
	classifier BinaryClassifier,
) (bool, error) {
	if ctx == nil {
		panic("diff: nil context.Context in ClassifyScoringBinaryWithClassifier is misuse")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if resolver != nil {
		mode, err := resolver.ResolveBinaryMode(ctx, path)
		if err != nil {
			return false, err
		}
		switch mode {
		case BinaryText:
			return false, nil
		case BinaryBinary:
			return true, nil
		}
	}
	prefix := content[:min(len(content), BinaryPrefixScanLen)]
	if fn, ok := classifier.(BinaryClassifierFunc); ok && fn == nil {
		classifier = nil
	}
	if classifier != nil {
		return classifier.IsBinary(ctx, uint64(len(content)), prefix)
	}
	return bytes.IndexByte(prefix, 0) >= 0, nil
}
