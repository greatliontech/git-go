package shallow

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

type (
	// GraftRecord represents one parsed commit parent-override line from an info/grafts file.
	GraftRecord struct {
		Line    int
		Commit  object.ID
		Parents []object.ID
	}
	// ParentOverrideSource is implemented by [WithParentOverrides] readers so
	// callers walking a reader decorator chain step-by-step can detect active
	// parent overrides and inspect overridden parent lists by commit ID.
	ParentOverrideSource interface {
		HasParentOverrides() bool
		LookupParentOverride(id object.ID) ([]object.ID, bool)
	}
	parentOverrideReader struct {
		object.ReaderDecorator
		overrides map[object.ID][]object.ID
		src       Source
	}
	overriddenCommit struct {
		object.Commit
		ov     *parentOverrideReader
		reader object.Reader
	}
)

var (
	_ ParentOverrideSource       = (*parentOverrideReader)(nil)
	_ object.BoundReaderProvider = (*overriddenCommit)(nil)
)

// ParseGrafts parses valid commit parent-override records from an info/grafts byte slice.
func ParseGrafts(format object.Format, data []byte) ([]GraftRecord, error) {
	if err := validateFormatIDs(format, nil); err != nil {
		return nil, err
	}
	var records []GraftRecord
	hexLen, lineLenMod := format.HexSize(), format.HexSize()+1
	for idx, rawLine := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		lineNum, line := idx+1, strings.TrimSuffix(rawLine, "\r")
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		tokens := strings.Split(line, " ")
		var parsed []object.ID
		if (len(line)+1)%lineLenMod == 0 && len(tokens) == (len(line)+1)/lineLenMod {
			for _, tok := range tokens {
				if id, err := object.ParseID(format, strings.ToLower(tok)); len(tok) == hexLen && err == nil {
					parsed = append(parsed, id)
				}
			}
		}
		if len(parsed) == len(tokens) && len(parsed) > 0 {
			records = append(records, GraftRecord{Line: lineNum, Commit: parsed[0], Parents: parsed[1:]})
		}
	}
	return records, nil
}

// ApplyGraftsOverlay collapses parsed [GraftRecord] entries into a first-entry-wins parent-override map.
func ApplyGraftsOverlay(records []GraftRecord) map[object.ID][]object.ID {
	overrides := make(map[object.ID][]object.ID, len(records))
	for _, r := range records {
		if _, exists := overrides[r.Commit]; !exists {
			overrides[r.Commit] = slices.Clone(r.Parents)
		}
	}
	return overrides
}

// ParseGraftsFile parses an info/grafts file into a commit-to-parents override map.
func ParseGraftsFile(format object.Format, data []byte) (map[object.ID][]object.ID, error) {
	recs, err := ParseGrafts(format, data)
	if err != nil {
		return nil, err
	}
	return ApplyGraftsOverlay(recs), nil
}

// FormatGraftsFile encodes a commit-to-parents override map into sorted info/grafts lines.
func FormatGraftsFile(format object.Format, overrides map[object.ID][]object.ID) ([]byte, error) {
	if err := validateFormatIDs(format, nil); err != nil || len(overrides) == 0 {
		return nil, err
	}
	keys := make([]object.ID, 0, len(overrides))
	for commitID, parents := range overrides {
		if err := validateFormatIDs(format, append([]object.ID{commitID}, parents...)); err != nil {
			return nil, err
		}
		keys = append(keys, commitID)
	}
	object.SortIDs(keys)
	var buf bytes.Buffer
	for _, commitID := range keys {
		buf.WriteString(commitID.String())
		for _, p := range overrides[commitID] {
			buf.WriteString(" " + p.String())
		}
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// WithParentOverrides wraps base so commit lookups substitute parent lists according to overrides.
func WithParentOverrides(base object.Reader, overrides map[object.ID][]object.ID) object.Reader {
	if base == nil {
		panic("shallow: nil Reader in WithParentOverrides is misuse")
	}
	cloned := make(map[object.ID][]object.ID, len(overrides))
	for k, v := range overrides {
		cloned[k] = slices.Clone(v)
	}
	return &parentOverrideReader{ReaderDecorator: object.ReaderDecorator{Base: base}, overrides: cloned}
}

func (r *parentOverrideReader) objectBoundTo(ctx context.Context, id object.ID, self object.Reader) (object.Object, error) {
	obj, err := r.Base.Object(ctx, id)
	if err != nil {
		return nil, object.AttachSourceErrorID(id, err)
	}
	bound := object.BindReader(obj, self)
	if c, ok := bound.(object.Commit); ok {
		return r.wrapCommit(c, self), nil
	}
	return bound, nil
}

func (r *parentOverrideReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.objectBoundTo(ctx, id, r)
}

func (r *parentOverrideReader) HasParentOverrides() bool {
	return r != nil && len(r.overrides) > 0
}

func (r *parentOverrideReader) LookupParentOverride(id object.ID) ([]object.ID, bool) {
	if r == nil {
		return nil, false
	}
	parentIDs, ok := r.overrides[id]
	if !ok {
		return nil, false
	}
	return slices.Clone(parentIDs), true
}

// HasParentOverride reports whether id has an active parent override in r's
// decorator chain that is not shadowed by an outer [ActiveSource]
// boundary containing id.
func HasParentOverride(ctx context.Context, r object.Reader, id object.ID) (bool, error) {
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	if r == nil || isUnsetOrNullID(id) {
		return false, nil
	}
	targetFmt := id.Format()
	cur := any(r)
	for range maxCapabilityChainDepth {
		if cur == nil {
			break
		}
		if pos, ok := cur.(ParentOverrideSource); ok {
			if _, overridden := pos.LookupParentOverride(id); overridden {
				return true, nil
			}
		}
		if ass, ok := cur.(ActiveSource); ok {
			b, err := ass.LookupActiveShallowBoundary(ctx)
			if err != nil {
				return false, err
			}
			if slices.Contains(b, id) {
				return false, nil
			}
		}
		checkIntercepted := func(val any, mask object.CapabilityRestriction) (bool, bool, error) {
			if val == nil || mask&object.RestrictAll != 0 {
				return false, false, nil
			}
			if pos, ok := val.(ParentOverrideSource); ok {
				if _, overridden := pos.LookupParentOverride(id); overridden {
					return true, true, nil
				}
			}
			if ass, ok := val.(ActiveSource); ok {
				b, err := ass.LookupActiveShallowBoundary(ctx)
				if err != nil {
					return false, true, err
				}
				if slices.Contains(b, id) {
					return false, true, nil
				}
			}
			return false, false, nil
		}
		if gci, ok := cur.(object.GuardedCapabilityInterceptor); ok {
			for _, gc := range gci.GuardedInterceptedCapabilities() {
				val, mask := object.UnwrapGuardedCapability(gc)
				if res, done, err := checkIntercepted(val, mask); done {
					return res, err
				}
			}
		} else if ci, ok := cur.(object.CapabilityInterceptor); ok {
			for _, capVal := range ci.InterceptedCapabilities() {
				val, mask := object.UnwrapGuardedCapability(capVal)
				if res, done, err := checkIntercepted(val, mask); done {
					return res, err
				}
			}
		}
		if cr, hasRestrictor := cur.(object.CapabilityRestrictor); hasRestrictor {
			if cr.CapabilityRestrictions()&object.RestrictAll != 0 {
				break
			}
		}
		var next any
		if au, ok := cur.(object.AnyUnwrapper); ok {
			next = au.UnwrapDecorator()
		}
		if next == nil {
			if nextR := object.UnwrapStore(cur); nextR != nil {
				next = nextR
			}
		}
		if next == nil {
			break
		}
		if targetFmt.Valid() {
			if f, ok := next.(object.Formatter); ok && f.Format().Valid() && f.Format() != targetFmt {
				break
			}
		}
		cur = next
	}
	return false, nil
}

func (r *parentOverrideReader) wrapCommit(c object.Commit, boundReader object.Reader) object.Commit {
	if oc, ok := c.(*overriddenCommit); ok && oc.ov == r {
		c = oc.Commit
	}
	return &overriddenCommit{Commit: c, ov: r, reader: boundReader}
}

func (c *overriddenCommit) UnwrapObject() object.Object {
	if c == nil {
		return nil
	}
	return c.Commit
}

func (c *overriddenCommit) OpenSized(ctx context.Context) (io.ReadCloser, uint64, error) {
	return object.OpenContentSized(ctx, c.Commit)
}

func (c *overriddenCommit) BoundReader() object.Reader {
	if c == nil {
		return nil
	}
	if c.reader != nil {
		return c.reader
	}
	return object.BoundReader(c.Commit)
}

func (c *overriddenCommit) BindReader(r object.Reader) object.Object {
	bound, _ := object.BindReader(c.Commit, r).(object.Commit)
	return &overriddenCommit{Commit: bound, ov: c.ov, reader: r}
}

func (c *overriddenCommit) Parents(ctx context.Context) ([]object.Commit, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if c.ov != nil {
		if parentIDs, ok := c.ov.overrides[c.ID()]; ok {
			return c.lazyParentsFromIDs(parentIDs)
		}
		if c.ov.src != nil {
			if boundary, err := ReadBoundaryCached(ctx, c.ov.src); err != nil || slices.Contains(boundary, c.ID()) {
				return []object.Commit{}, object.AttachSourceErrorID(c.ID(), err)
			}
		}
	}
	baseParents, err := c.Commit.Parents(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]object.Commit, len(baseParents))
	for i, p := range baseParents {
		if c.reader != nil {
			p, _ = object.BindReader(p, c.reader).(object.Commit)
		}
		if c.ov != nil {
			p = c.ov.wrapCommit(p, c.reader)
		}
		out[i] = p
	}
	return out, nil
}

func (c *overriddenCommit) lazyParentsFromIDs(parentIDs []object.ID) ([]object.Commit, error) {
	out := make([]object.Commit, len(parentIDs))
	for i, pid := range parentIDs {
		if !pid.Format().Valid() {
			return nil, &object.InvalidIDError{Format: pid.Format()}
		} else if pid.Format() != c.Format() {
			return nil, &object.FormatMismatchError{Expected: c.Format(), Actual: pid.Format(), ID: pid}
		}
		p, _ := object.NewLazyObject(pid, object.KindCommit, nil, c.reader)
		out[i] = c.ov.wrapCommit(p.(object.Commit), c.reader)
	}
	return out, nil
}
