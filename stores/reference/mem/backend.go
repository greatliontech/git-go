package refmem

import (
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// MemBackend is a concurrency-safe in-memory [reflog.Backend] with wait-free
// snapshot reads and defensive slice/pointer cloning.
type MemBackend struct {
	format  object.Format
	props   reflog.Properties
	writeMu sync.Mutex
	logs    atomic.Pointer[map[string][]reflog.Entry]
}

var (
	_ reflog.Backend      = (*MemBackend)(nil)
	_ reference.Formatter = (*MemBackend)(nil)
)

// DefaultBackendProperties returns standard [reflog.Properties] for [NewMemBackend]
// with [reflog.RetentionSurvivesAllDeletes].
func DefaultBackendProperties() reflog.Properties {
	return reflog.Properties{
		Retention: reflog.RetentionSurvivesAllDeletes,
	}
}

// NewMemBackend constructs an empty in-memory [MemBackend] for format and props.
// Zero-value fields on props carry literal semantics (including
// [reflog.RetentionNone]); pass [DefaultBackendProperties] for standard
// retention.
func NewMemBackend(format object.Format, props reflog.Properties) (*MemBackend, error) {
	if !format.Valid() {
		return nil, &object.InvalidIDError{Format: format}
	}

	b := &MemBackend{
		format: format,
		props:  props,
	}
	initLogs := make(map[string][]reflog.Entry)
	b.logs.Store(&initLogs)
	return b, nil
}

// Format returns the repository object hash format of b.
func (b *MemBackend) Format() object.Format {
	return b.format
}

// ReflogProperties reports the reflog behavioral guarantees of b.
func (b *MemBackend) ReflogProperties() reflog.Properties {
	return b.props
}

// History returns name's reflog entries ordered newest-first.
func (b *MemBackend) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if ctx == nil {
		panic("refmem: nil context.Context in History is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, nil); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m := *b.logs.Load()
	entries, ok := m[name.String()]
	if !ok {
		return nil, nil
	}
	return slices.Clone(entries), nil
}

// HasHistory reports whether a reflog exists for name, even if it has zero entries.
func (b *MemBackend) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if ctx == nil {
		panic("refmem: nil context.Context in HasHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, nil); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, ok := (*b.logs.Load())[name.String()]
	return ok, nil
}

// HistoryNames returns all reference names holding a reflog in unsigned-byte Name order.
func (b *MemBackend) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if ctx == nil {
		panic("refmem: nil context.Context in HistoryNames is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m := *b.logs.Load()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]reference.Name, 0, len(keys))
	for _, k := range keys {
		n, err := reference.NewName(k)
		if err != nil {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

// SetHistory replaces the stored newest-first entries for name when exists is
// true, or deletes name's log when exists is false.
func (b *MemBackend) SetHistory(ctx context.Context, name reference.Name, newestFirst []reflog.Entry, exists bool) error {
	if ctx == nil {
		panic("refmem: nil context.Context in SetHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, nil); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cloned := slices.Clone(newestFirst)

	b.writeMu.Lock()
	defer b.writeMu.Unlock()

	cur := *b.logs.Load()
	next := maps.Clone(cur)
	if next == nil {
		next = make(map[string][]reflog.Entry)
	}
	if exists {
		next[name.String()] = cloned
	} else {
		delete(next, name.String())
	}
	b.logs.Store(&next)
	return nil
}
