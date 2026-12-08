# Pack Wire Format and Streaming Ingestion

This specification defines the `.pack` version 2 and version 3 binary wire
format, the Git binary delta instruction stream (`OFS_DELTA` and `REF_DELTA`),
indexed random-access pack reading (with context-aware range reads, coalesced
entry spans, bounded byte-budget LRU delta-base caching, flat byte-view `.idx`
and `.rev` lookups, and pack-offset order iteration), streaming pack ingestion,
thin-pack completion, bounded-memory workspace reconstruction, and damaged-pack
salvage. See [store.md](store.md) and [pack-writing.md](pack-writing.md) for
the surrounding contracts.

## `.pack` Wire Framing

| Section | Layout | Constraints |
| :--- | :--- | :--- |
| Header | `PACK` (`0x50 0x41 0x43 0x4b`) + 4-byte big-endian version + 4-byte big-endian entry count | 12 bytes; version is `2` or `3`. |
| Entries | `N` concatenated entry frames | Variable length; no padding between entries. |
| Trailer | `H`-byte cryptographic hash (`20` bytes for `sha1`, `32` bytes for `sha256`) | Computed over all pack bytes preceding the trailer. |

1. **Variable-length entry header:**
   - Byte 0: bit `7` continuation flag (`0x80`); bits `6..4` 3-bit wire entry type (`1` = commit, `2` = tree, `3` = blob, `4` = tag, `6` = offset delta, `7` = reference delta); bits `3..0` low 4 bits of uncompressed payload size.
   - Bytes `1..k` (up to 9 total header bytes while the previous byte had bit `7` set): bit `7` continuation flag; bits `6..0` shifted left by `4 + 7*(i-1)` and combined into the uncompressed payload size (at most `(1 << 60) - 1`).
2. **Delta base reference** (delta entries only):
   - Offset delta (`6`): variable-length negative byte offset from the current entry's header start to the base entry's header start in the same pack. Byte 0 contributes `b0 & 0x7f`; each subsequent byte while the prior byte had bit `7` set updates `offset = ((offset + 1) << 7) | (bi & 0x7f)`.
   - Reference delta (`7`): `H` raw bytes encoding the base object ID in the active hash format.
3. **Compressed payload:** an RFC 1950 zlib stream whose inflated byte length equals the entry header's uncompressed size. For entry types `1..4`, the inflated bytes are the canonical object payload; for entry types `6..7`, the inflated bytes are the binary delta instruction stream.

**REQ-pack-header** (wire): A pack header MUST be 12 bytes consisting of magic
`"PACK"`, big-endian version `2` or `3`, and a big-endian 32-bit entry count
`N`, failing as an invalid pack on truncated headers, mismatched magic, or any
other version number.

**REQ-pack-entry-header** (wire): Each pack entry header MUST encode a wire
type in `{1, 2, 3, 4, 6, 7}` and a base-128 uncompressed size in at most 9
bytes (at most `(1 << 60) - 1`), failing as an invalid pack on wire types `0`,
`5`, or greater than `7`, truncated variable-length integers, or headers
exceeding 9 bytes.

**REQ-pack-ofs-delta** (wire): An offset-delta base reference MUST decode via
the `+1` big-endian continuation rule without overflowing a 64-bit unsigned
integer, satisfy `0 < delta_offset <= current_entry_offset`, and point to the
exact byte offset of an earlier entry in the same pack
(`base_offset = current_entry_offset - delta_offset`), failing as an invalid
pack on any violation.

**REQ-pack-ref-delta** (wire): A reference-delta base reference MUST consist of
`H` raw digest bytes in the active hash format immediately following the entry
header, failing as an invalid pack if the stream ends before `H` bytes are
read.

**REQ-pack-zlib** (wire): Each entry payload MUST be inflated as a valid RFC
1950 zlib stream using a byte-exact reader that does not consume bytes
belonging to subsequent entries or the trailer, failing as an invalid pack if
the inflated length differs from the entry header's declared size or if the
zlib header, deflate stream, or Adler-32 checksum is corrupt.

**REQ-pack-trailer** (wire): After `N` entries are read, the stream MUST
contain an `H`-byte trailer equal to the active format's cryptographic hash
over all preceding pack bytes (from `"PACK"` through the last byte of entry
`N`), recording the total consumed byte count immediately after the `H`-byte
trailer and failing as an invalid pack on short trailers or checksum
mismatches.

## Binary Delta Stream

An inflated delta payload (at least 4 bytes) begins with two little-endian
base-128 variable-length integers (`base_size` and `result_size`), followed by
copy and insert opcodes:

- **Opcode `0x00`:** reserved and invalid.
- **Insert (bit `7` clear, non-zero opcode byte `cmd`):** appends the next `n = cmd & 0x7f` literal bytes from the delta stream to the target output.
- **Copy (bit `7` set in opcode byte `cmd`):** reads little-endian `offset` bytes for each set bit in `cmd & 0x0f` (`0x01`, `0x02`, `0x04`, `0x08` at shifts `0, 8, 16, 24`) and little-endian `size` bytes for each set bit in `cmd & 0x70` (`0x10`, `0x20`, `0x40` at shifts `0, 8, 16`, with decoded `size` zero denoting `0x10000`), then copies `base[offset : offset+size]` to the target output.

**REQ-pack-delta-header** (wire): Delta size inspection and delta application
MUST decode `base_size` and `result_size` as base-128 little-endian 64-bit
unsigned variable-length integers (accepting redundant zero groups and allowing
a zero `result_size` varint to end at the end of the delta stream), failing as
an invalid pack on payloads shorter than 4 bytes, unterminated non-zero
varints, 64-bit overflow, or a base buffer whose byte length differs from
`base_size`.

**REQ-pack-delta-ops** (wire): Delta application MUST reject opcode `0x00`,
truncated literal or copy parameter bytes, copy ranges where
`offset + size > base_size`, output overrun past `result_size`, final output
shorter than `result_size`, or unconsumed trailing delta bytes as an invalid
pack.

## Streaming Pack Ingestion, Thin Completion, and Salvage

**REQ-pack-index** (behavior): For every ingested entry, pack ingestion MUST
record an entry summary with its resolved object ID, object kind, uncompressed
logical byte size, pack byte offset, encoded frame byte length, IEEE CRC-32
checksum over the raw entry frame (header, optional delta base reference, and
compressed zlib bytes), wire entry type, delta indicator, and any in-pack base
byte offset or referenced base object ID.

**REQ-pack-delta-resolve** (behavior): Non-delta entries (`1..4`) and delta
entries (`6..7`) MUST compute their object ID over the canonical loose object
envelope (`<kind> <size>\x00<payload>`), with delta entries inheriting their
resolved base entry's object kind and reconstructing `<payload>` by applying
the delta instruction stream.

**REQ-pack-cycle** (behavior): Pack ingestion MUST detect and reject in-pack
reference-delta dependency cycles as an invalid pack, reject external
reference-delta bases when thin packs are disallowed as a refused base, and
reject missing external bases (when no base source is supplied or the base is
not found) as an unresolved base while propagating any other lookup error from
the base source.

**REQ-pack-thin** (behavior): When thin packs are allowed and reference-delta
entries reference bases absent from the pack, pack ingestion MUST resolve each
external base from the base source, verify its canonical digest, and when
thin-pack completion is requested append the missing bases as compressed
non-delta pack entries after the original `N` entries (either in memory or
directly into random-access staging storage without retaining full-pack bytes
in memory), rewrite the 12-byte header entry count to `N + M`, and recompute
the trailing pack checksum over the completed pack bytes.

**REQ-pack-thin-dup** (behavior): When multiple delta entries or multi-step
delta chains depend on the same external base ID, thin-pack completion MUST
record and append that external base at most once in the external-base list and
produce a self-contained completed pack in which every delta resolves to an
entry present in the completed pack.

**REQ-pack-collision** (behavior): If two entries in the same pack (or a pack
entry and an existing store object during persistence) resolve to the same
object ID with differing object kind or uncompressed payload bytes, pack
ingestion MUST fail with an ID collision.

**REQ-pack-validate** (behavior): When admission validation is configured (or
default object structural validation is active), pack ingestion MUST validate
every reconstructed pack object and every resolved external thin base before
persisting or returning success, propagating validation errors immediately.

**REQ-pack-limits** (behavior): Pack ingestion and damaged-pack salvage MUST
reject negative limit options as invalid pack options and fail with a pack
limit exceeded error whenever input bytes exceed the maximum input byte limit,
a whole object payload exceeds the maximum whole-object byte limit, a delta
target exceeds the maximum delta-result byte limit, or a delta chain exceeds
the maximum delta-chain depth.

**REQ-pack-memory** (behavior): When a positive workspace memory limit is
configured, pack ingestion MUST bound retained workspace bytes to that ceiling
unless backing storage is provided to spill evicted workspace payloads,
resetting the backing storage before ingestion or salvage returns on all exit
paths.

**REQ-pack-persist** (behavior): When a target object persister is provided,
pack ingestion and damaged-pack salvage MUST persist reconstructed objects to
that persister, propagating any persistence error immediately.

**REQ-pack-recover** (behavior): Damaged-pack salvage MUST scan a damaged or
truncated `.pack` stream without trusting the header entry count or trailer
checksum, recording per-entry salvage outcomes (`published`, `rejected`,
`unresolved`, `unattempted`, or `outcome unknown`) in pack order while
reconstructing, validating, and persisting all whole entries and delta entries
whose base chain is intact.

**REQ-pack-end** (behavior): Pack ingestion MUST process valid standard and
thin `.pack` streams containing commits, trees, blobs, tags, offset deltas, and
reference deltas, returning the verified pack checksum, the ingested entry
records in pack order, any resolved external base IDs, any completed thin-pack
bytes or staged byte count, and the exact consumed byte count.
