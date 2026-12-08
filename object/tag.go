package object

import (
	"context"
	"reflect"
)

// PeelTag peels zero or more annotated Tag layers until reaching a non-Tag object capability.
func PeelTag(ctx context.Context, obj Object) (Object, error) {
	if ctx == nil {
		panic("object: nil context.Context is misuse")
	}
	if obj == nil {
		panic("object: nil Object in PeelTag is misuse")
	}
	seenIDs := map[ID]bool{}
	var seenPtrs map[any]bool
	for cur := obj; ; {
		tag, ok := cur.(Tag)
		if !ok {
			return cur, nil
		}
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if id := cur.ID(); id.IsSet() {
			if seenIDs[id] {
				return nil, &MalformedObjectError{ID: id, Field: "object"}
			}
			seenIDs[id] = true
		} else if reflect.ValueOf(cur).Comparable() {
			if seenPtrs == nil {
				seenPtrs = map[any]bool{}
			}
			if seenPtrs[cur] {
				return nil, &MalformedObjectError{Field: "object"}
			}
			seenPtrs[cur] = true
		}
		var err error
		if cur, err = tag.Target(ctx); err != nil {
			return nil, err
		}
		if cur == nil {
			return nil, &MalformedObjectError{Field: "object"}
		}
	}
}
