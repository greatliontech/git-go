# Object Hash Format Translation

This specification defines cross-hash object conversion (`sha1` ↔ `sha256`),
bidirectional object-ID mapping tables, the `# loose-object-idx` wire codec,
dual-format commit and tag signing, and translating reader and store
decorators. See [store.md](store.md), [shallow.md](shallow.md), and
[promised.md](promised.md).

## History Admission and Format Consistency

**compatibility format** (term): the opposite hash format (`sha256` when
native storage is `sha1`, or `sha1` when native storage is `sha256`).

**REQ-object-translate-history-admission** (invariant): Opening a translating reader or
translating store MUST verify that the underlying store has an empty shallow
boundary and zero promisor provenance (no promisor-marked objects, promised
IDs, or promisor sidecar evidence), failing as translation unavailable if
either is present.

**REQ-object-translate-format-consistency** (invariant): Constructing a translating reader or
translating store MUST verify that the configured native format matches the
underlying store's hash format (failing as a format mismatch otherwise) and
that the bidirectional mapping table's storage and compatibility formats match
the store's native format and its opposite compatibility format (failing as
inconsistent parts otherwise).

| Storage Format | Compatibility Format (repository format version `1`) | Read and Lookup Formats | Write and Persist Behavior |
| :--- | :--- | :--- | :--- |
| `sha1` | `sha256` | Both `sha1` and `sha256` | Derives `sha256` counterparts bottom-up, updates the mapping table, then persists native `sha1` objects. |
| `sha256` | `sha1` | Both `sha256` and `sha1` | Derives `sha1` counterparts bottom-up, updates the mapping table, then persists native `sha256` objects. |

## Cross-Format Object Conversion

**REQ-object-translate-convert-inputs** (behavior): Cross-format object conversion MUST
validate the source hash format, destination hash format, and object kind
before checking for context cancellation, return an exact payload clone with
its destination-format digest when the source and destination formats are
identical or the object kind is a blob, and rewrite embedded object IDs using
the ID-mapping lookup callback when converting non-blob objects across distinct
formats.

**REQ-object-translate-convert-embedded-id** (wire): When mapping an embedded object ID from
the source format to the destination format, cross-format conversion MUST map
the source-format null ID directly to the destination-format null ID without
invoking the lookup callback, reject an absent lookup callback or unmapped ID
as an unmapped ID error (carrying the unmapped source ID and target format),
and reject a mapped ID in the wrong hash format as a format mismatch.

**REQ-object-translate-convert-tree** (wire): Tree payload conversion MUST parse each
`<octal-mode> <name>\x00<raw-id>` entry, reject malformed entry framing or
non-octal mode bytes as an untranslatable object (recording the entry's byte
offset), and rewrite each entry's `<raw-id>` to the mapped destination-format
raw digest.

**REQ-object-translate-convert-commit** (wire): Commit payload conversion MUST rewrite
`tree <hex>` and `parent <hex>` headers to their mapped destination-format hex
IDs, preserve `author `, `committer `, `encoding `, and `gpgsig` /
`gpgsig-sha256` headers (with their space-prefixed continuation lines), convert
any `mergetag` block via tag conversion and re-indent it as a `mergetag`
header, reject unknown or malformed headers as an untranslatable object unless
handled by an explicit unknown-commit-header hook, and copy the commit message
body after the blank header separator unchanged.

**REQ-object-translate-convert-tag** (wire): Tag payload conversion MUST rewrite the leading
`object <hex>\n` line to the mapped destination-format hex ID, move any
detached trailing PGP or SSH signature suffix into an in-header `gpgsig` (when
the source format is `sha1`) or `gpgsig-sha256` (when the source format is
`sha256`) header before the message separator, move any in-header signature
matching the destination format (`gpgsig` for `sha1` or `gpgsig-sha256` for
`sha256`) to a detached trailing signature suffix while stripping other
`gpgsig*` headers, and reject malformed `object ` lines or truncated signature
markers as an untranslatable object.

| Object Kind | Rewritten Fields | Signature Handling Across `sha1` ↔ `sha256` |
| :--- | :--- | :--- |
| Blob | None (raw bytes unchanged) | N/A |
| Tree | Entry `<raw-id>` (20 bytes ↔ 32 bytes) | N/A |
| Commit | `tree <hex>`, `parent <hex>`, `mergetag` embedded tag | `gpgsig` and `gpgsig-sha256` headers preserved in place. |
| Tag | Leading `object <hex>` | Detached source-format trailer folds into `gpgsig` / `gpgsig-sha256` header; in-header destination-format signature unfolds to detached trailer. |

## Bidirectional Mapping Tables and Codecs

**REQ-object-translate-constant-pairs** (invariant): Constant mapping-pair derivation for a
native storage format MUST return the canonical `(storage_id, compat_id)` pairs
for the empty blob and empty tree, and every mapping table implementation
pre-populates and preserves those two constant pairs even when empty on
storage.

**REQ-object-translate-validate-pairs** (invariant): Mapping-pair validation MUST verify that
every pair has valid non-null storage and compatibility IDs in their respective
hash formats, deduplicate identical pairs, sort pairs by storage ID, and reject
any one-to-many or many-to-one mapping conflict (including conflicts with the
empty-blob and empty-tree constant pairs) as a translation conflict.

**REQ-object-translate-loose-idx-codec** (wire): Formatting and parsing of the
`# loose-object-idx` text format MUST emit and require the header line
`# loose-object-idx\n` followed by `<storage-hex> <compat-hex>\n` lines,
rejecting missing headers, NUL bytes, non-lowercase hexadecimal characters,
wrong token counts, or conflicting pairs as corrupt or translation conflict.

**REQ-object-translate-table-operations** (behavior): Bidirectional mapping tables MUST
support storage-to-compatibility and compatibility-to-storage lookups (failing
with an unmapped ID error on a miss), compatibility hex-prefix enumeration, and
atomic pair union and optional full-table replacement updates (coordinating via
`loose-object-idx.lock` with a bounded wait, temporary-file write, file sync,
atomic rename, and parent-directory sync on file-backed stores).

## Translating Reader and Store Operations

**REQ-object-translate-native-methods** (behavior): Existence checks, hex-prefix resolution,
full-store ID scans, raw stored-entry reads, and object deletions on a
translating reader or store MUST operate strictly in the native storage format
(rejecting compatibility-format IDs as a format mismatch) while preserving
underlying native capabilities through decorator unwrapping and
write-capability interception.

**REQ-object-translate-read-object** (behavior): Object, typed-view, header, and stream
lookups on a translating reader MUST serve native-format IDs directly from the
underlying reader and serve compatibility-format IDs by resolving the mapped
native ID from the mapping table, verifying the stored native object's digest
(failing as corrupt on mismatch), converting its payload to the compatibility
format, verifying that the converted digest matches the requested compatibility
ID (failing as a translation conflict on mismatch), and attaching the
translated native ID to any read or conversion error.

**REQ-object-translate-map-id** (behavior): Explicit ID mapping on a translating reader MUST
validate the target hash format and the input ID's hash format, map null IDs to
the target format's null ID, return the input ID unchanged when its format
already matches the target format, and otherwise resolve the counterpart ID
through the bidirectional mapping table.

**REQ-object-translate-persist-and-ingest** (behavior): Object persistence, pack ingestion,
and shallow-boundary updates carrying incoming objects on a translating store
MUST walk the incoming native object closure, verify native digests and detect
ID collisions, derive compatibility IDs bottom-up across the incoming batch and
existing store (failing as an untranslatable object on dependency cycles or as
an unmapped ID on missing dependencies), atomically union the derived pairs
into the mapping table, and only then publish the native objects to the
underlying store.

**REQ-object-translate-shallow-promisor-guards** (invariant): On a translating store, a
shallow-boundary update with a non-empty replacement boundary, promisor object
persistence, or promisor-marked pack ingestion MUST fail as translation
unavailable before mutating the store or mapping table.

## Dual-Format Commit and Tag Signing

**REQ-object-translate-sign** (behavior): Dual-format commit and tag signing MUST refuse
already-signed base inputs (`existingSignature` under `REQ-signature-sign-existing`),
convert the unsigned native payload to the compatibility format using the
ID-mapping lookup callback and active signature format set, invoke the signer
on both the native and compatibility unsigned payloads, embed both signatures
into the resulting native and compatibility objects (`gpgsig` and
`gpgsig-sha256` headers on commits; detached native signature trailer and
in-header compatibility signature on tags), and return both signed objects
together with their `(native_id, compat_id)` mapping pair.

| Error Condition | Trigger |
| :--- | :--- |
| Unmapped ID | Lookup or conversion references an object ID absent from the mapping table. |
| Translation unavailable | Shallow boundary or promisor provenance present at open or requested on a translating store. |
| Untranslatable object | Malformed tree, commit, or tag framing or conversion dependency cycle. |
| Translation conflict | One-to-many or many-to-one mapping conflict or converted digest mismatch. |
| Inconsistent parts | Mapping table hash formats disagree with the reader or store hash formats. |
