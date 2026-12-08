package shallow_test

import (
	"context"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
)

func walkCommitsFrom(ctx context.Context, r object.Reader, root object.ID, fn func(object.Commit) error) error {
	seen := make(map[object.ID]bool)
	queue := []object.ID{root}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		obj, err := r.Object(ctx, id)
		if err != nil {
			return err
		}
		c := obj.(object.Commit)
		if fn != nil {
			if err := fn(c); err != nil {
				return err
			}
		}
		parents, err := c.Parents(ctx)
		if err != nil {
			return err
		}
		for _, p := range parents {
			if !seen[p.ID()] {
				queue = append(queue, p.ID())
			}
		}
	}
	return nil
}

func mustCommit(t *testing.T, ctx context.Context, format object.Format, msg string, parents ...object.Commit) object.Commit {
	t.Helper()
	b, err := object.NewBlob(ctx, format, object.NewBytesContent([]byte(msg)))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	entry, err := object.NewEntry("f", object.ModeRegular, b)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	tr, err := object.NewTree(ctx, format, []object.Entry{entry})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	ident := object.Identity{Name: "Test", Email: "test@example.com", When: object.RecordedTime{Seconds: 1700000000}}
	c, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg + "\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	return c
}

type mapReader struct {
	format  object.Format
	objects map[object.ID]object.Object
}

func (m *mapReader) Format() object.Format { return m.format }
func (m *mapReader) Has(_ context.Context, _ object.ID) (bool, error) {
	return false, nil
}
func (m *mapReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	o, ok := m.objects[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return o, nil
}

type sliceShallowSource struct {
	boundary []object.ID
	err      error
}

func (s *sliceShallowSource) ShallowBoundary(_ context.Context) ([]object.ID, error) {
	if s.err != nil {
		return nil, s.err
	}
	return slices.Clone(s.boundary), nil
}

type compositeUnwrapReader struct {
	primary object.Reader
	members []object.Reader
}

func (c *compositeUnwrapReader) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](c.primary); ok {
		return f.Format()
	}
	return object.FormatUnset
}

func (c *compositeUnwrapReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return c.primary.Object(ctx, id)
}

func (c *compositeUnwrapReader) UnwrapStore() object.Reader     { return c.primary }
func (c *compositeUnwrapReader) MemberReaders() []object.Reader { return c.members }

type interceptShallowReader struct {
	object.ReaderDecorator
	caps []any
}

func (r *interceptShallowReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.Base.Object(ctx, id)
}

func (r *interceptShallowReader) InterceptedCapabilities() []any {
	return r.caps
}
