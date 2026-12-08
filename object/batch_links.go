package object

import (
	"bytes"
	"context"
	"errors"
)

// Link represents an outgoing reference from one Git object to another.
type Link struct {
	ID           ID
	ExpectedKind Kind
}

func parseHexHeaderID(format Format, content []byte, off int, pfx, field string) (ID, error) {
	end := off + len(pfx) + format.HexSize()
	if len(content) <= end || !bytes.HasPrefix(content[off:], []byte(pfx)) || content[end] != '\n' {
		return ID{}, &MalformedObjectError{Field: field, Offset: uint64(off)}
	}
	id, err := ParseIDBytes(format, content[off+len(pfx):end])
	if err != nil {
		return ID{}, &MalformedObjectError{Field: field, Offset: uint64(off)}
	}
	return id, nil
}

// ReadLinks extracts all outgoing object links from raw wire content of kind under format.
func ReadLinks(format Format, kind Kind, content []byte) ([]Link, error) {
	if !format.Valid() {
		return nil, &InvalidIDError{Format: format}
	}
	if err := ValidateKind(kind); err != nil {
		return nil, err
	}
	malErr := func(field string, off int) ([]Link, error) {
		return nil, &MalformedObjectError{Field: field, Offset: uint64(off)}
	}
	switch kind {
	case KindBlob:
		return nil, nil
	case KindTree:
		var links []Link
		estCap := max(1, len(content)/(format.RawSize()+12))
		cur := NewTreeCursor(format, content)
		for cur.Next() {
			switch cur.ClassifiedMode() {
			case ModeDir:
				if links == nil {
					links = make([]Link, 0, estCap)
				}
				links = append(links, Link{ID: cur.ID(), ExpectedKind: KindTree})
			case ModeRegular, ModeExecutable, ModeSymlink:
				if links == nil {
					links = make([]Link, 0, estCap)
				}
				links = append(links, Link{ID: cur.ID(), ExpectedKind: KindBlob})
			}
		}
		if err := cur.Err(); err != nil {
			return nil, err
		}
		return links, nil
	case KindCommit:
		hexSize := format.HexSize()
		treeID, err := parseHexHeaderID(format, content, 0, "tree ", "tree")
		if err != nil {
			return nil, err
		}
		links := make([]Link, 1, 2)
		links[0] = Link{ID: treeID, ExpectedKind: KindTree}
		for off := 6 + hexSize; bytes.HasPrefix(content[off:], []byte("parent ")); off += 8 + hexSize {
			pid, pErr := parseHexHeaderID(format, content, off, "parent ", "parent")
			if pErr != nil {
				return nil, pErr
			}
			links = append(links, Link{ID: pid, ExpectedKind: KindCommit})
		}
		return links, nil
	default:
		hexSize := format.HexSize()
		objEnd := 7 + hexSize
		if len(content) <= objEnd || !bytes.HasPrefix(content, []byte("object ")) || content[objEnd] != '\n' {
			return malErr("object", 0)
		}
		targetID, err := ParseIDBytes(format, content[7:objEnd])
		if err != nil {
			return malErr("object", 0)
		}
		typeOff := objEnd + 1
		if !bytes.HasPrefix(content[typeOff:], []byte("type ")) {
			return malErr("type", typeOff)
		}
		rawType, afterTypeLine, hasTypeLF := bytes.Cut(content[typeOff+5:], []byte{'\n'})
		if !hasTypeLF {
			return malErr("type", typeOff)
		}
		declaredKind, err := ParseKind(string(rawType))
		if err != nil {
			return malErr("type", typeOff)
		}
		tagOff := typeOff + 5 + len(rawType) + 1
		if !bytes.HasPrefix(afterTypeLine, []byte("tag ")) || bytes.IndexByte(afterTypeLine[4:], '\n') < 0 {
			return malErr("tag", tagOff)
		}
		return []Link{{ID: targetID, ExpectedKind: declaredKind}}, nil
	}
}

// Links reads raw wire bytes from obj and extracts all outgoing object links,
// attaching obj.ID() to any resulting [*MalformedObjectError] whose ID is unset.
func Links(ctx context.Context, obj Object) ([]Link, error) {
	if obj == nil {
		panic("object: nil Object in Links is misuse")
	}
	raw, err := ReadAll(ctx, obj)
	if err != nil {
		return nil, err
	}
	links, err := ReadLinks(obj.Format(), obj.Kind(), raw)
	if mal := (*MalformedObjectError)(nil); errors.As(err, &mal) && !mal.ID.IsSet() {
		mal.ID = obj.ID()
	}
	return links, err
}
