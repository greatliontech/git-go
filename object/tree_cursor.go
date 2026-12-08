package object

import "bytes"

// TreeCursor iterates sequentially over raw Git tree wire records
// ("<octal-mode> <non-empty-non-NUL-name>\x00<raw-digest>") without heap
// allocations on valid records.
type TreeCursor struct {
	format  Format
	data    []byte
	pos     int
	offset  uint64
	rawMode []byte
	mode16  uint16
	name    []byte
	id      ID
	err     error
}

// NewTreeCursor constructs a [TreeCursor] over raw tree payload bytes for format.
// If format is invalid, [TreeCursor.Next] returns false and [TreeCursor.Err]
// returns [*InvalidIDError].
func NewTreeCursor(format Format, data []byte) TreeCursor {
	if !format.Valid() {
		return TreeCursor{
			format: format,
			data:   data,
			err:    &InvalidIDError{Format: format},
		}
	}
	return TreeCursor{
		format: format,
		data:   data,
	}
}

// Next advances the cursor to the next tree record, returning false at EOF or
// on the first framing error (retrievable via [TreeCursor.Err]).
func (c *TreeCursor) Next() bool {
	if c.err != nil || c.pos >= len(c.data) {
		return false
	}
	recOffset := uint64(c.pos)
	rem := c.data[c.pos:]
	nulIdx := bytes.IndexByte(rem, 0)
	beforeNul := rem
	if nulIdx >= 0 {
		beforeNul = rem[:nulIdx]
	}
	spIdx := bytes.IndexByte(beforeNul, ' ')
	if spIdx <= 0 {
		c.fail("mode", recOffset)
		return false
	}
	modeBytes := beforeNul[:spIdx]
	var accum uint16
	for _, b := range modeBytes {
		if b < '0' || b > '7' {
			c.fail("mode", recOffset)
			return false
		}
		accum = (accum << 3) | uint16(b-'0')
	}
	nameBytes := beforeNul[spIdx+1:]
	if nulIdx < 0 || len(nameBytes) == 0 {
		c.fail("name", recOffset)
		return false
	}
	afterNul := rem[nulIdx+1:]
	rawSize := c.format.RawSize()
	if len(afterNul) < rawSize {
		c.fail("id", recOffset)
		return false
	}
	c.offset = recOffset
	c.rawMode = modeBytes
	c.mode16 = accum
	c.name = nameBytes
	c.id = ID{format: c.format}
	copy(c.id.digest[:rawSize], afterNul[:rawSize])
	c.pos += nulIdx + 1 + rawSize
	return true
}

func (c *TreeCursor) fail(field string, offset uint64) {
	c.rawMode = nil
	c.mode16 = 0
	c.name = nil
	c.id = ID{}
	c.err = &MalformedObjectError{Field: field, Offset: offset}
}

// Err returns the terminal error encountered during [TreeCursor.Next], or nil
// if iteration has not failed.
func (c *TreeCursor) Err() error { return c.err }

// Offset returns the byte offset in the tree payload where the current record begins.
func (c *TreeCursor) Offset() uint64 { return c.offset }

// RawMode returns the borrowed ASCII octal mode slice of the current record.
func (c *TreeCursor) RawMode() []byte { return c.rawMode }

// Mode16 returns the 16-bit truncated octal mode value of the current record.
func (c *TreeCursor) Mode16() uint16 { return c.mode16 }

// ClassifiedMode classifies the current record's 16-bit mode using the high
// 4-bit (0o170000) file-type mask without rejecting non-canonical permission bits.
func (c *TreeCursor) ClassifiedMode() Mode {
	switch c.mode16 & 0o170000 {
	case 0o040000:
		return ModeDir
	case 0o120000:
		return ModeSymlink
	case 0o100000:
		if c.mode16&0o100 != 0 {
			return ModeExecutable
		}
		return ModeRegular
	default:
		return ModeGitlink
	}
}

// Mode performs strict semantic tree-entry mode admission on the current record,
// returning the normalized [Mode], whether the wire mode was non-canonical
// (leading '0' or deprecated 0100664), or [*MalformedObjectError] at the record offset.
func (c *TreeCursor) Mode() (Mode, bool, error) {
	return parseModeAt(c.rawMode, c.offset)
}

// NameBytes returns the borrowed entry name slice of the current record.
func (c *TreeCursor) NameBytes() []byte { return c.name }

// Name returns the entry name of the current record as a string.
func (c *TreeCursor) Name() string { return string(c.name) }

// ID returns the target [ID] of the current record.
func (c *TreeCursor) ID() ID { return c.id }
