package pack

import (
	"context"
	"errors"
	"io"

	"github.com/greatliontech/git-go/object"
)

// ChunkOptions configures contiguous pack-chunk planning on a [ChunkSource].
type ChunkOptions struct {
	AllowThin      bool
	ReceiverHasIDs []object.ID
}

// DefaultChunkOptions returns standard [ChunkOptions] requiring self-contained chunks.
func DefaultChunkOptions() ChunkOptions {
	return ChunkOptions{}
}

// ChunkSpan describes a planned contiguous byte range [StartOffset, EndOffset)
// covering offset ranks [StartRank, EndRank) in a version-2-indexed packfile
// whose raw entry frames (including internal OFS_DELTA backward distances) can
// be spliced verbatim into an output pack stream.
type ChunkSpan struct {
	PackID                 string
	StartOffset, EndOffset uint64
	StartRank, EndRank     int
	ObjectIDs              []object.ID
}

// ByteLen returns the byte length (EndOffset - StartOffset) of s.
func (s ChunkSpan) ByteLen() uint64 {
	if s.EndOffset <= s.StartOffset {
		return 0
	}
	return s.EndOffset - s.StartOffset
}

// EntryCount returns the number of contiguous pack entries (EndRank - StartRank) in s.
func (s ChunkSpan) EntryCount() int {
	if s.EndRank <= s.StartRank {
		return 0
	}
	return s.EndRank - s.StartRank
}

// Chunk holds an opened raw pack-slice stream and optional pin for a [ChunkSpan].
type Chunk struct {
	Span   ChunkSpan
	Stream io.ReadCloser
	Pin    EntryPin
}

// Close closes c.Stream and releases c.Pin if present.
func (c *Chunk) Close() error {
	if c == nil {
		return nil
	}
	var err error
	if c.Stream != nil {
		err = c.Stream.Close()
	}
	if c.Pin != nil {
		err = errors.Join(err, c.Pin.Release())
	}
	return err
}

// ChunkSource is implemented by pack-backed object readers that can plan and
// stream verbatim contiguous entry spans from a preferred version-2-indexed packfile.
type ChunkSource interface {
	object.Formatter
	PlanPackChunks(ctx context.Context, wanted []object.ID, opts ChunkOptions) (spans []ChunkSpan, remaining []object.ID, err error)
	OpenPackChunk(ctx context.Context, span ChunkSpan) (Chunk, error)
}

// ResolveChunkSource unwraps src (stopping at verifying, replacing, translating,
// or capability-filtering decorators that disallow raw pack slice reuse) and
// returns an underlying [ChunkSource] when available.
func ResolveChunkSource(ctx context.Context, src object.Reader) (ChunkSource, bool, error) {
	if src == nil {
		panic("pack: nil object.Reader in ResolveChunkSource is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, false, err
	}
	return resolveChunkSourceBounded(ctx, src, 0)
}

func resolveChunkSourceBounded(ctx context.Context, src object.Reader, depth int) (ChunkSource, bool, error) {
	if depth > maxStoredEntryUnwrapDepth {
		return nil, false, nil
	}
	if vr, ok := src.(interface{ IsVerifyingReader() bool }); ok && vr.IsVerifyingReader() {
		return nil, false, nil
	}
	if cs, ok := src.(ChunkSource); ok {
		return cs, true, nil
	}
	if rd, ok := src.(interface {
		ResolveChunkSourceDelegate() (object.Reader, bool)
	}); ok {
		next, allow := rd.ResolveChunkSourceDelegate()
		if !allow || next == nil || object.SameReader(next, src) {
			return nil, false, nil
		}
		return resolveChunkSourceBounded(ctx, next, depth+1)
	}
	const chunkMask = object.RestrictRawPackAccess | object.RestrictAccelerators | object.RestrictAll
	if gci, ok := src.(object.GuardedCapabilityInterceptor); ok {
		for _, gc := range gci.GuardedInterceptedCapabilities() {
			val, mask := object.UnwrapGuardedCapability(gc)
			if val == nil || mask&chunkMask != 0 {
				continue
			}
			if cs, ok := val.(ChunkSource); ok {
				return cs, true, nil
			}
		}
	} else if ci, ok := src.(object.CapabilityInterceptor); ok {
		for _, capVal := range ci.InterceptedCapabilities() {
			val, mask := object.UnwrapGuardedCapability(capVal)
			if val == nil || mask&chunkMask != 0 {
				continue
			}
			if cs, ok := val.(ChunkSource); ok {
				return cs, true, nil
			}
		}
	}
	if cr, hasRestrictor := src.(object.CapabilityRestrictor); hasRestrictor {
		if cr.CapabilityRestrictions()&chunkMask != 0 {
			return nil, false, nil
		}
	}
	if au, ok := src.(object.AnyUnwrapper); ok {
		if next, ok := au.UnwrapDecorator().(object.Reader); ok && next != nil && !object.SameReader(next, src) {
			return resolveChunkSourceBounded(ctx, next, depth+1)
		}
	}
	var (
		members   []object.Reader
		isMulti   bool
		memberErr error
	)
	if cmu, ok := src.(object.ContextMemberReaderProvider); ok {
		isMulti = true
		members, memberErr = cmu.MemberReadersContext(ctx)
	} else if mu, ok := src.(object.MemberReaderProvider); ok {
		isMulti = true
		members = mu.MemberReaders()
	}
	if isMulti {
		if memberErr != nil {
			return nil, false, memberErr
		}
		for _, m := range members {
			if m == nil {
				continue
			}
			cs, ok, err := resolveChunkSourceBounded(ctx, m, depth+1)
			if err != nil {
				return nil, false, err
			}
			if ok {
				return cs, true, nil
			}
		}
		return nil, false, nil
	}
	if u, ok := src.(object.StoreUnwrapper); ok {
		if inner := u.UnwrapStore(); inner != nil && !object.SameReader(inner, src) {
			return resolveChunkSourceBounded(ctx, inner, depth+1)
		}
	}
	return nil, false, nil
}

// ValidateChunkOptions validates format, wanted IDs, receiver-has IDs, and ctx,
// returning deduplicated wanted IDs in first-seen order and the active thin-pack
// receiver-has set.
func ValidateChunkOptions(ctx context.Context, format object.Format, wanted []object.ID, opts ChunkOptions) ([]object.ID, map[object.ID]bool, error) {
	if !format.Valid() {
		return nil, nil, &object.InvalidIDError{Format: format}
	}
	for _, list := range [][]object.ID{wanted, opts.ReceiverHasIDs} {
		for _, id := range list {
			if id.IsSet() && id.Format() != format {
				return nil, nil, &object.FormatMismatchError{Expected: format, Actual: id.Format(), ID: id}
			}
		}
	}
	for _, id := range wanted {
		if !id.IsSet() || id.IsNull() {
			return nil, nil, &object.MissingObjectError{ID: id}
		}
	}
	for _, id := range opts.ReceiverHasIDs {
		if !id.IsSet() || id.IsNull() {
			return nil, nil, &InvalidOptionsError{Field: "ReceiverHasIDs", Value: id.String(), Reason: "receiver-has set contains absent object ID"}
		}
	}
	if err := checkContext(ctx); err != nil {
		return nil, nil, err
	}
	seen := make(map[object.ID]bool, len(wanted))
	dedup := make([]object.ID, 0, len(wanted))
	for _, id := range wanted {
		if !seen[id] {
			seen[id] = true
			dedup = append(dedup, id)
		}
	}
	var receiverHas map[object.ID]bool
	if opts.AllowThin && len(opts.ReceiverHasIDs) > 0 {
		receiverHas = make(map[object.ID]bool, len(opts.ReceiverHasIDs))
		for _, id := range opts.ReceiverHasIDs {
			receiverHas[id] = true
		}
	}
	if len(dedup) == 0 {
		dedup = nil
	}
	return dedup, receiverHas, nil
}
