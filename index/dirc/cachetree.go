package dirc

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
)

// EncodeCacheTree serializes root into the `TREE` extension payload wire format.
// If root is nil, returns nil, nil.
func EncodeCacheTree(root *index.CacheTree, format object.Format) ([]byte, error) {
	if !format.Valid() {
		return nil, &index.InvalidOptionError{Field: "Format", Reason: "invalid object format for TREE encoding", Err: &object.InvalidIDError{Format: format}}
	}
	if root == nil {
		return nil, nil
	}
	var buf bytes.Buffer
	if err := encodeCacheTreeNode(&buf, root, "", format); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodeCacheTreeNode(buf *bytes.Buffer, node *index.CacheTree, name string, format object.Format) error {
	if node == nil {
		return &index.InvalidEntryError{Path: name, Reason: "nil CacheTree node"}
	}
	if strings.IndexByte(name, 0) >= 0 || strings.IndexByte(name, '/') >= 0 {
		return &index.InvalidEntryError{Path: name, Reason: "invalid CacheTree subtree component name"}
	}
	entryCount := node.EntryCount
	if entryCount >= 0 {
		if !node.ID.IsSet() || node.ID.IsAbsent() {
			return &index.InvalidEntryError{Path: name, Reason: "valid CacheTree node has zero object ID"}
		}
		if node.ID.Format() != format {
			return &index.InvalidEntryError{
				Path:   name,
				Reason: fmt.Sprintf("CacheTree object ID format %v does not match index format %v", node.ID.Format(), format),
			}
		}
	} else {
		entryCount = -1
	}

	subtrees := slices.Clone(node.Subtrees)
	slices.SortFunc(subtrees, func(a, b index.CacheTreeSubtree) int {
		return index.CompareSubtreeName(a.Name, b.Name)
	})
	for i, sub := range subtrees {
		if sub.Name == "" || sub.Name == "." || sub.Name == ".." || strings.IndexByte(sub.Name, '/') >= 0 || strings.IndexByte(sub.Name, 0) >= 0 {
			return &index.InvalidEntryError{Path: sub.Name, Reason: "invalid CacheTree subtree name"}
		}
		if i > 0 && sub.Name == subtrees[i-1].Name {
			return &index.InvalidEntryError{Path: sub.Name, Reason: "duplicate CacheTree subtree name"}
		}
		if sub.Tree == nil {
			return &index.InvalidEntryError{Path: sub.Name, Reason: "nil child CacheTree"}
		}
	}

	buf.WriteString(name)
	buf.WriteByte(0)
	buf.WriteString(strconv.Itoa(entryCount))
	buf.WriteByte(' ')
	buf.WriteString(strconv.Itoa(len(subtrees)))
	buf.WriteByte('\n')
	if entryCount >= 0 {
		var rawBuf [object.SHA256RawSize]byte
		buf.Write(node.ID.AppendRawBytes(rawBuf[:0]))
	}
	for _, sub := range subtrees {
		if err := encodeCacheTreeNode(buf, sub.Tree, sub.Name, format); err != nil {
			return err
		}
	}
	return nil
}

// DecodeCacheTree parses a `TREE` extension payload into an [*index.CacheTree]
// hierarchy. An empty payload returns (nil, nil).
func DecodeCacheTree(data []byte, format object.Format) (*index.CacheTree, error) {
	if !format.Valid() {
		return nil, &index.InvalidOptionError{Field: "Format", Reason: "invalid object format for TREE decoding", Err: &object.InvalidIDError{Format: format}}
	}
	if len(data) == 0 {
		return nil, nil
	}
	if data[0] != 0 {
		return nil, &index.CorruptError{
			Offset: 0,
			Reason: "root TREE cache-tree record must start with empty NUL-terminated path",
		}
	}
	offset := int64(0)
	root, _, err := decodeCacheTreeNode(data, &offset, format, true)
	if err != nil {
		return nil, err
	}
	if int(offset) != len(data) {
		return nil, &index.CorruptError{
			Offset: offset,
			Reason: fmt.Sprintf("trailing %d bytes after TREE cache-tree payload", len(data)-int(offset)),
		}
	}
	return root, nil
}

func decodeCacheTreeNode(data []byte, offset *int64, format object.Format, isRoot bool) (*index.CacheTree, string, error) {
	startOff := *offset
	rem := data[*offset:]
	nulIdx := bytes.IndexByte(rem, 0)
	if nulIdx < 0 {
		return nil, "", &index.CorruptError{Offset: startOff, Reason: "truncated path in TREE extension"}
	}
	name := string(rem[:nulIdx])
	if isRoot {
		if name != "" {
			return nil, "", &index.CorruptError{Offset: startOff, Reason: "non-empty root path in TREE extension"}
		}
	} else if name == "" || name == "." || name == ".." || strings.IndexByte(name, '/') >= 0 {
		return nil, "", &index.CorruptError{
			Offset: startOff,
			Reason: fmt.Sprintf("invalid subtree component %q in TREE extension", name),
		}
	}
	*offset += int64(nulIdx + 1)
	rem = data[*offset:]

	nlIdx := bytes.IndexByte(rem, '\n')
	if nlIdx < 0 {
		return nil, "", &index.CorruptError{Offset: *offset, Reason: "missing newline after counts in TREE extension"}
	}
	headerLine := string(rem[:nlIdx])
	spIdx := strings.IndexByte(headerLine, ' ')
	if spIdx <= 0 || spIdx+1 >= len(headerLine) {
		return nil, "", &index.CorruptError{Offset: *offset, Reason: "malformed entry/subtree counts in TREE extension"}
	}
	entryCount, err := strconv.Atoi(headerLine[:spIdx])
	if err != nil {
		return nil, "", &index.CorruptError{Offset: *offset, Reason: "invalid entry_count in TREE extension", Err: err}
	}
	subtreeCount, err := strconv.Atoi(headerLine[spIdx+1:])
	if err != nil || subtreeCount < 0 {
		return nil, "", &index.CorruptError{Offset: *offset, Reason: "invalid subtree_nr in TREE extension", Err: err}
	}
	*offset += int64(nlIdx + 1)

	node := &index.CacheTree{
		EntryCount: entryCount,
	}
	if entryCount >= 0 {
		rawSz := format.RawSize()
		if len(data)-int(*offset) < rawSz {
			return nil, "", &index.CorruptError{Offset: *offset, Reason: "truncated tree OID in TREE extension"}
		}
		id, err := object.IDFromRawBytes(format, data[*offset:int(*offset)+rawSz])
		if err != nil || id.IsAbsent() {
			return nil, "", &index.CorruptError{Offset: *offset, Reason: "invalid or zero tree OID in TREE extension", Err: err}
		}
		node.ID = id
		*offset += int64(rawSz)
	} else {
		node.EntryCount = -1
	}

	if subtreeCount > 0 {
		const minSubtreeRecordBytes = 6 // "x\x00-1 0\n"
		if subtreeCount > (len(data)-int(*offset))/minSubtreeRecordBytes {
			return nil, "", &index.CorruptError{
				Offset: *offset,
				Reason: fmt.Sprintf("subtree_nr %d exceeds remaining TREE payload (%d bytes)", subtreeCount, len(data)-int(*offset)),
			}
		}
		node.Subtrees = make([]index.CacheTreeSubtree, 0, subtreeCount)
		for i := range subtreeCount {
			subOff := *offset
			subTree, subName, err := decodeCacheTreeNode(data, offset, format, false)
			if err != nil {
				return nil, "", err
			}
			pos, found := slices.BinarySearchFunc(node.Subtrees, subName, func(s index.CacheTreeSubtree, target string) int {
				return index.CompareSubtreeName(s.Name, target)
			})
			if found {
				return nil, "", &index.CorruptError{
					Offset: subOff,
					Reason: fmt.Sprintf("duplicate subtree %q at index %d in TREE extension", subName, i),
				}
			}
			node.Subtrees = slices.Insert(node.Subtrees, pos, index.CacheTreeSubtree{
				Name: subName,
				Tree: subTree,
			})
		}
	}
	return node, name, nil
}
