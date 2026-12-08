package object

import (
	"context"
	"errors"
	"strings"
)

func validateObjectAs(obj Object, expected Kind, objs Reader) error {
	if obj == nil {
		return &UnexpectedObjectTypeError{Expected: expected}
	}
	if obj.Kind() != expected {
		return &UnexpectedObjectTypeError{
			ID:       obj.ID(),
			Expected: expected,
			Actual:   obj.Kind(),
		}
	}
	if objs != nil {
		if f, ok := UnwrapAs[Formatter](objs); ok && f != nil {
			if rFmt := f.Format(); rFmt.Valid() && obj.ID().IsSet() && obj.ID().Format() != rFmt {
				return &FormatMismatchError{
					Expected: rFmt,
					Actual:   obj.ID().Format(),
					ID:       obj.ID(),
				}
			}
		}
	}
	return nil
}

// AsTree returns obj bound to objs as a [Tree] when obj has kind [KindTree],
// wrapping raw [Object] values in a lazy [Tree] view when needed.
func AsTree(obj Object, objs Reader) (Tree, error) {
	if err := validateObjectAs(obj, KindTree, objs); err != nil {
		return nil, err
	}
	if objs != nil {
		obj = BindReader(obj, objs)
	}
	if t, ok := obj.(Tree); ok {
		return t, nil
	}
	lazy, err := NewLazyObject(obj.ID(), KindTree, obj, objs)
	if err != nil {
		return nil, err
	}
	return lazy.(Tree), nil
}

// AsBlob returns obj bound to objs as a [Blob] when obj has kind [KindBlob],
// wrapping raw [Object] values in a lazy [Blob] view when needed.
func AsBlob(obj Object, objs Reader) (Blob, error) {
	if err := validateObjectAs(obj, KindBlob, objs); err != nil {
		return nil, err
	}
	if objs != nil {
		obj = BindReader(obj, objs)
	}
	return obj, nil
}

// AsCommit returns obj bound to objs as a [Commit] when obj has kind
// [KindCommit], wrapping raw [Object] values in a lazy [Commit] view when
// needed.
func AsCommit(obj Object, objs Reader) (Commit, error) {
	if err := validateObjectAs(obj, KindCommit, objs); err != nil {
		return nil, err
	}
	if objs != nil {
		obj = BindReader(obj, objs)
	}
	if c, ok := obj.(Commit); ok {
		return c, nil
	}
	lazy, err := NewLazyObject(obj.ID(), KindCommit, obj, objs)
	if err != nil {
		return nil, err
	}
	return lazy.(Commit), nil
}

// AsTag returns obj bound to objs as a [Tag] when obj has kind [KindTag],
// wrapping raw [Object] values in a lazy [Tag] view when needed.
func AsTag(obj Object, objs Reader) (Tag, error) {
	if err := validateObjectAs(obj, KindTag, objs); err != nil {
		return nil, err
	}
	if objs != nil {
		obj = BindReader(obj, objs)
	}
	if t, ok := obj.(Tag); ok {
		return t, nil
	}
	lazy, err := NewLazyObject(obj.ID(), KindTag, obj, objs)
	if err != nil {
		return nil, err
	}
	return lazy.(Tag), nil
}

// LookupTreeBlob resolves a slash-separated relative file path inside root to a
// non-directory, non-gitlink [Blob], loading lazy subtrees and leaf blobs from
// objs (or root's bound reader) when needed.
//
// Missing entries, non-directory intermediate entries, directory/gitlink leaves,
// and non-blob leaf targets return `(nil, false, nil)`. Unbound lazy entries
// when objs is nil fail with [*CapabilityUnavailableError].
func LookupTreeBlob(ctx context.Context, root Tree, objs Reader, relPath, subject string) (Blob, bool, error) {
	if ctx == nil {
		panic("object: nil context.Context in LookupTreeBlob is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if root == nil || relPath == "" {
		return nil, false, nil
	}
	if objs == nil {
		objs = BoundReader(root)
	}
	parts := strings.Split(relPath, "/")
	cur := root
	if objs != nil {
		if bound := BindReader(cur, objs); bound != nil {
			if bt, ok := bound.(Tree); ok {
				cur = bt
			}
		}
	}

	for _, comp := range parts[:len(parts)-1] {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if comp == "" {
			return nil, false, nil
		}
		entry, err := cur.Entry(ctx, comp)
		if err != nil {
			if errors.Is(err, ErrMissingField) {
				return nil, false, nil
			}
			return nil, false, err
		}
		if entry.Mode() != ModeDir {
			return nil, false, nil
		}
		subObj, hasObj := entry.Object()
		if !hasObj || subObj == nil {
			if objs == nil {
				return nil, false, &CapabilityUnavailableError{
					Capability: "object.Reader",
					Subject:    subject,
				}
			}
			loaded, lErr := objs.Object(ctx, entry.TargetID())
			if lErr != nil {
				return nil, false, lErr
			}
			subObj = loaded
		}
		if subObj.Kind() != KindTree {
			return nil, false, nil
		}
		nextTree, err := AsTree(subObj, objs)
		if err != nil {
			return nil, false, err
		}
		cur = nextTree
	}

	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	leaf := parts[len(parts)-1]
	if leaf == "" {
		return nil, false, nil
	}
	entry, err := cur.Entry(ctx, leaf)
	if err != nil {
		if errors.Is(err, ErrMissingField) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if entry.Mode() == ModeDir || entry.Mode() == ModeGitlink {
		return nil, false, nil
	}
	leafObj, hasObj := entry.Object()
	if !hasObj || leafObj == nil {
		if objs == nil {
			return nil, false, &CapabilityUnavailableError{
				Capability: "object.Reader",
				Subject:    subject,
			}
		}
		loaded, lErr := objs.Object(ctx, entry.TargetID())
		if lErr != nil {
			return nil, false, lErr
		}
		leafObj = loaded
	}
	if leafObj.Kind() != KindBlob {
		return nil, false, nil
	}
	blob, err := AsBlob(leafObj, objs)
	if err != nil {
		return nil, false, err
	}
	return blob, true, nil
}
