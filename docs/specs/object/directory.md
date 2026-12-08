# Objects in a directory

This document defines the directory assembly of an object store. Its files are readable and writable by the pinned Git oracle under either hash format. The directory realises [store membership and metadata](store.md), [object identity](identity.md), [object sources](source.md), [object views and links](views.md), [removal](removal.md), [pack writing](pack-writing.md) and [object packs](packs.md).

## Terminology

**directory store** (term): an object store whose inventory and stored forms are git's files under one object directory, conventionally `.git/objects`, with the repository's shared `shallow` file supplied alongside it.

**loose file** (term): a file that holds one loose object, named by its object id below the object directory.

**cruft pack** (term): a kept pack with a matching `.mtimes` file that records one age per entry in index order.

**shallow set** (term): the set of commit ids recorded in `shallow`, which is the directory store's shallow boundary as [shallow history](shallow.md) defines it.

**shallow change** (term): an operation given incoming objects or a pack receipt, an expected shallow set, a replacement shallow set and a cancellation signal, persisting those objects between widening and narrowing the directory's shallow set.

**shallow locked** (term): the error kind caused by an existing `shallow.lock` preventing a shallow change from acquiring that lock.

**invalid MIDX options** (term): the error kind caused by a requested preferred pack outside the selected kept packs or with no objects, no kept packs or no indexed objects for writing, a supplied pack subset naming no present kept pack, a negative batch size, an invalid compaction range, split factor below two or new-layer threshold below one, a selected count or offset not representable by the MIDX or reverse-index format, or an expiry or batch-repack request over a chain with multiple layers.

**alternate conflict** (term): the error kind caused by an alternates edit finding that the current decoded entry list differs from its supplied expected list, carrying both lists.

## Files and inventory membership

**REQ-object-directory-layout** (wire): A directory store MUST read and write loose files in the 256 directories `00/` through `ff/`, and packs and their side files in `pack/`.

**REQ-object-directory-listing** (invariant, refines REQ-object-store-membership): The inventory listing of a directory store MUST consist exactly of its loose files and the packs named by the `.idx` files present in `pack/`, with marks read from the corresponding side files.

**REQ-object-directory-unlisted** (invariant): A pack without its matching `.idx`, a temporary file, and a file outside the loose and pack naming forms MUST NOT contribute objects to the store's inventory listing.

**REQ-object-directory-index-damage** (behavior): A read or listing that needs an index that does not decode, including a fanout table that disagrees with its digest table, MUST report corrupt rather than treat that index's objects as absent, subject to the [object sources](source.md) success rules.

**REQ-object-directory-pack-loss** (behavior): A read finding a listed pack absent MUST rescan the pack inventory, reporting storage failure if its index remains listed but its bytes cannot be delivered. Reads over an already-open pack handle need not re-stat the pack path before each access; pack loss is reported on open, rescan, or read failure when the pack's bytes cannot be delivered.

## Loose objects

**REQ-object-directory-loose-name** (wire): A loose file's path MUST be the first two hexadecimal characters of its object's id, `/`, and the remaining 38 characters for sha1 or 62 for sha256, with every hexadecimal character lowercase.

**REQ-object-directory-loose-bytes** (wire): A loose file MUST encode exactly one zlib stream, without a preset dictionary, inflating to the object type, one space, the content byte count in canonical decimal, one zero byte, and exactly that many content bytes, with the Adler-32 check valid and no bytes following the zlib stream.

**REQ-object-directory-loose-read** (behavior): Reading a loose file MUST interpret its header and content according to REQ-object-directory-loose-bytes, with the header-only and streaming behaviours of object sources.

## Pack names and indexes

**REQ-object-directory-pack-name** (wire): A pack written into the directory MUST have the name `pack/pack-<checksum>.pack`, where `<checksum>` is the lowercase hexadecimal encoding of the pack trailer, with `.idx`, `.rev`, `.mtimes`, `.promisor` and `.keep` side files sharing that stem.

**REQ-object-directory-pack-self-contained** (invariant): Every pack the directory store lists through this library MUST resolve all its delta bases within that same pack.

**REQ-object-directory-pack-versions** (wire): The directory store MUST read pack versions 2 and 3 and write version 2, with the entry and trailer rules of [object packs](packs.md).

**REQ-object-directory-index-versions** (wire): The directory store MUST read pack index versions 1 and 2 in either hash format and write only version 2.

**REQ-object-directory-index-fanout** (wire): An index's fanout table MUST contain 256 unsigned four-byte big-endian integers, entry `i` being the number of indexed ids whose first digest byte is at most `i`.

**REQ-object-directory-index-v1** (wire): A version-1 index MUST consist of the fanout table, one record per entry sorted by unsigned digest bytes, then the index trailer; each record is a four-byte big-endian pack offset followed by one digest of the store's hash format.

**REQ-object-directory-index-v2** (wire): A version-2 index MUST consist, in order, of bytes `ff 74 4f 63`, the four-byte big-endian integer 2, the fanout table, the sorted digest table, one four-byte CRC-32 per digest, one four-byte offset word per digest, the large-offset table, and the index trailer, with the large-offset table containing exactly the offsets of 2^31 or more in their corresponding digests' order.

**REQ-object-directory-index-offsets** (wire): A version-2 offset word MUST denote the pack offset directly with bit 31 clear for offsets below 2^31, and otherwise have bit 31 set and its low 31 bits denote a zero-based position in the table of eight-byte big-endian offsets.

**REQ-object-directory-index-crc** (wire): Each version-2 CRC-32 MUST be the zlib CRC-32 of the corresponding original pack entry's header, base reference if any, and compressed payload, stored in big-endian order.

**REQ-object-directory-index-trailer** (wire): An index trailer MUST contain the pack trailer's digest followed by a digest, under the store's hash format, of every preceding byte of the index.

**REQ-object-directory-index-trust** (behavior): Ordinary reads through an index the library did not build MUST use its id-to-entry association without recomputing the object's id, just as through an index the library built.

**REQ-object-directory-entry-check** (behavior, refines REQ-pack-write-entry-check): An entry
stream served from a version-2 index MUST check the recorded CRC-32 over
the original entry bytes before reporting its end.

**REQ-object-directory-entry-v1** (behavior): A stored-entry read answered from a
version-1 index or a loose file MUST answer unavailable when its header
read succeeds.

**REQ-object-directory-index-standalone** (behavior): Standalone indexing MUST take
a pack file path, a hash format, an index path defaulting to the pack
path with its `.pack` suffix replaced by `.idx`, a reverse-index
choice and cancellation; check the pack under
[object packs](packs.md) with every delta base inside the pack; write
a version-2 index at the index path and, when chosen, a `.rev` named
from the index path beside it; and return the pack checksum, without
listing the pack in any store inventory or reading an object store.

**REQ-object-directory-index-standalone-endings** (behavior): Standalone indexing
MUST succeed when the pack decodes with every delta resolved and the
writes succeed, otherwise ending only in invalid pack options for a
pack path without a `.pack` suffix when no index path is given,
invalid pack, unresolved base, storage failure or cancelled, leaving no
partial file at the index or reverse-index path.

## Reverse indexes and per-object times

**REQ-object-directory-reverse-format** (wire): A `.rev` file MUST consist of the four bytes `RIDX`, four-byte big-endian version 1, four-byte big-endian hash identifier 1 for sha1 or 2 for sha256, one four-byte big-endian index position per pack entry in increasing pack-offset order, the pack trailer, and the hash-format digest of all preceding file bytes.

**REQ-object-directory-reverse-use** (behavior): A directory store MUST read version-1 reverse indexes and, when writing a reverse index, write that format, deriving the order in memory from the index if the reverse index is absent or unusable.

**REQ-object-directory-mtimes-format** (wire): A `.mtimes` file MUST consist of the four bytes `MTME`, four-byte big-endian version 1, four-byte big-endian hash identifier 1 for sha1 or 2 for sha256, one unsigned four-byte big-endian epoch-seconds value per indexed entry in digest order, the pack trailer, and the hash-format digest of all preceding file bytes.

**REQ-object-directory-mtimes-use** (behavior): A directory store MUST read and write version-1 `.mtimes` files as authoritative per-object ages, rather than substitute the pack's file time for an unreadable times table.

**REQ-object-directory-mtimes-rounding** (behavior, refines REQ-object-removal-age-kept): An
unreachable object's age copied into a cruft pack MUST be rounded to
the least whole epoch second not earlier than that age, subject to
REQ-object-directory-mtimes-range.

**REQ-object-directory-mtimes-range** (behavior, refines REQ-object-removal-age-kept): An age outside the `.mtimes` range MUST be written as epoch second zero when earlier than zero, or as epoch second 2^32 - 1 when later than that second.

## Multi-pack indexes and advertisements

Multi-pack index decoding supports both materialized entry tables and flat
read-only byte views, and multi-pack lookup operates over abstract pack handles
without requiring filesystem pack paths so cloud and in-memory multi-pack
stores share the same layer-resolution semantics as directory stores.

**REQ-object-directory-midx-versions** (wire): A directory store MUST read multi-pack-index versions 1 and 2 and write version 1 for ordinary indexes and appended layers, version 2 for compacted layers, with nonincremental output at `pack/multi-pack-index`.

**REQ-object-directory-midx-header** (wire): A multi-pack index MUST begin with `MIDX`, one-byte version, one-byte hash identifier 1 for sha1 or 2 for sha256, one-byte chunk count, one zero byte, and a four-byte big-endian pack count.

**REQ-object-directory-midx-chunks** (wire): Its header MUST be followed by one twelve-byte table entry per chunk and a terminating entry, each holding a four-byte chunk id and eight-byte big-endian file offset, in file order, with terminating id zero and offset at the body's end.

**REQ-object-directory-midx-written-chunks** (wire): A written multi-pack index MUST carry exactly `PNAM`, `OIDF`, `OIDL` and `OOFF`, plus `LOFF` when any selected pack offset is at least 2^32.

**REQ-object-directory-midx-names** (wire): Its `PNAM` chunk MUST contain the pack index basenames as zero-terminated strings, followed by zero padding to four-byte alignment, with names strictly lexicographically ordered in version 1 and in any order in version 2.

**REQ-object-directory-midx-ids** (wire): Its `OIDF` and `OIDL` chunks MUST contain, respectively, the 256-entry fanout table and the strictly sorted digests of distinct indexed objects, with one selected location per id.

**REQ-object-directory-midx-offsets** (wire): Its `OOFF` chunk MUST contain, for each digest, a four-byte big-endian pack position and offset word, the offset word being an unsigned offset if `LOFF` is absent or bit 31 is clear, and otherwise a low-31-bit position in `LOFF`'s eight-byte big-endian offset table.

**REQ-object-directory-midx-trailer** (wire): A multi-pack index MUST end with the hash-format digest of all preceding bytes.

**REQ-object-directory-midx-chain** (wire): The directory store MUST read an incremental chain from `pack/multi-pack-index.d/multi-pack-index-chain` as 40-byte sha1 or 64-byte sha256 hexadecimal checksums followed by one LF each, lowercase when written, in oldest-layer-first order, naming `multi-pack-index-<checksum>.midx` in that directory, with a non-incremental index taking precedence when both exist and an empty or absent chain denoting no layers.

**REQ-object-directory-midx-layer-format** (wire): Each layer MUST use the header, chunks and trailer above, with header byte seven zero, `PNAM` and `OOFF` pack positions local to that layer, `OIDF`/`OIDL` containing only ids not indexed in earlier layers, and its filename checksum equal to its trailer; an encountered `BASE` chunk is skipped as unknown.

**REQ-object-directory-midx-layer-lookup** (behavior): Chain lookup MUST search layers newest first using each layer's fanout and digest table, resolve the selected local pack position through that layer's `PNAM`, and, on an invalid or missing layer, keep using the valid older layers already loaded and apply REQ-object-directory-midx-fallback for dropped layers and uncovered packs.

**REQ-object-directory-midx-optional** (behavior): Object lookup through a multi-pack index MUST pass over optional `RIDX`, `BTMP` and unknown chunks and associated bitmap files without requiring their use.

**REQ-object-directory-midx-authority** (invariant): Using, writing or discarding a multi-pack index MUST leave store inventory membership, marks, ages, recorded entry checksums and the availability of duplicate stored forms determined by the individual indexes and loose files.

**REQ-object-directory-midx-fallback** (behavior): An absent, invalid, wrong-format or stale multi-pack index MUST cause lookup through the individual indexes rather than conceal a listed pack or require a disk repair. An already-loaded in-memory multi-pack index snapshot remains active until invalidated, refreshed, or reopened.

**REQ-object-directory-midx-retire** (invariant): A round delisting a pack MUST first durably replace or invalidate any active multi-pack index or chain that refers to it, retiring inactive checksum-associated `.rev` and `.bitmap` files under REQ-object-directory-midx-cleanup.

**REQ-object-directory-round-midx-lock** (invariant): A round that will delist packs MUST acquire `pack/multi-pack-index.lock` after acquiring its decision hold and before its switch and first delisting, durably replace or invalidate every active MIDX referring to a candidate before either, and retain that lock through its last delisting before releasing it ahead of its decision hold.

**REQ-object-directory-midx-inputs** (structural): MIDX writing MUST take the directory store, append-layer or nonincremental mode, optional compaction range, split factor and new-layer threshold, optional preferred pack, reverse-index and bitmap choices, any requested bitmap writer inputs, cancellation and finite maintenance and lock wait bounds, accepting a supplied maintenance hold or MIDX lock when provided.

**REQ-object-directory-midx-write** (behavior): Explicit MIDX writing MUST read the store's kept packs and their individual indexes, select one valid indexed location per distinct id, and write the selected format above, including keep-marked, promisor and cruft packs but excluding loose forms and unlisted or alternate packs.

**REQ-object-directory-midx-write-subset** (behavior): Writing given a set of pack index basenames MUST select only the store's kept packs named in the set, ignoring absent names and failing with invalid MIDX options before publication when no named pack is present, with an incremental write omitting ids indexed by the retained base chain.

**REQ-object-directory-midx-selection** (behavior): Writing MUST choose the supplied nonempty preferred pack, or, when a reverse index or bitmap is requested without one, the nonempty pack with oldest mtime (breaking ties by lexical index basename), selecting every object of that pack from that pack and breaking other duplicate ids by newest-mtime pack then lowest lexical pack position.

**REQ-object-directory-midx-nonempty** (behavior): Writing with no kept packs, no indexed objects or an empty supplied preferred pack MUST fail with invalid MIDX options before publication, naming the empty selection or pack.

**REQ-object-directory-midx-hold** (invariant): MIDX writing MUST hold the store's maintenance coordination lock shared from before selecting packs through durable publication, or borrow a caller-supplied shared or exclusive hold without nesting or releasing it.

**REQ-object-directory-midx-lock** (behavior): A MIDX writer or invalidator MUST exclusively create `pack/multi-pack-index.lock` under its maintenance lock hold, or borrow a caller-supplied lock, retaining it through publication or abandonment and returning lock held with its path when the wait bound expires.

**REQ-object-directory-midx-chain-lock** (invariant): Chain writing, conversion, compaction and invalidation MUST additionally acquire `pack/multi-pack-index.d/multi-pack-index-chain.lock` after the MIDX lock within the supplied wait bound, keep both through the last publication or retirement, and release the chain lock first.

**REQ-object-directory-midx-layer-write** (behavior): Incremental writing MUST index local packs not named in the retained base chain, omit ids already indexed by that base, choose duplicate locations by REQ-object-directory-midx-selection within the new layer, and return unchanged when no new pack is selected.

**REQ-object-directory-midx-chain-publish** (invariant, refines REQ-operations-guarantee-named): Replacing a chain MUST be atomic over its ordered layer list, writing, syncing and renaming each new layer to its checksum-derived name and syncing its directory before writing, syncing and renaming the complete chain file and syncing its directory.

**REQ-object-directory-midx-chain-convert** (behavior): Conversion MUST preserve lookup coverage throughout: nonincremental-to-chain installs the old index as the oldest checksum-named layer and publishes the new chain durably before unlinking the nonincremental index; chain-to-nonincremental publishes the complete index first before retiring the old chain.

**REQ-object-directory-midx-compact** (behavior): Compaction MUST replace a contiguous layer range with one version-2 layer preserving the range's pack set, selected object locations and pseudo-pack order, remapping local pack positions and fanout/digest rows, retaining base and later layers, and publishing the replacement chain before retiring old layers and sidecars.

**REQ-object-directory-midx-layer-geometry** (behavior): Incremental geometric repacking MUST leave older layers' packs out of its eligible pack set and admit newest-layer packs only when that layer has at least the new-layer threshold, appending otherwise and replacing a rewritten tip with a layer covering new output and the tip's unrewritten packs.

**REQ-object-directory-midx-layer-compaction** (behavior): After forming that new tip, geometric chain writing MUST merge successive older layers while the proposed object count is at least `floor(older layer's indexed count / split factor)`, adding that indexed count on each merge, with split factor at least two (default 2) and new-layer threshold at least one (default 8).

**REQ-object-directory-midx-publish** (invariant, refines REQ-operations-guarantee-named): Replacing the active nonincremental MIDX MUST be atomic over `pack/multi-pack-index`, writing complete bytes to a temporary sibling, syncing before rename and syncing `pack/` afterward.

**REQ-object-directory-midx-reverse** (wire): An explicitly requested MIDX reverse index MUST be named `pack/multi-pack-index-<checksum>.rev` (or `pack/multi-pack-index.d/multi-pack-index-<checksum>.rev` for a layer), using REQ-object-directory-reverse-format with the MIDX checksum in place of the pack trailer and mapping pseudo-pack order to MIDX id positions.

**REQ-object-directory-midx-layer-reverse** (wire): Layer reverse mappings MUST add the total indexed object count of preceding layers to each local digest position, with one row per object in this layer, rewriting affected checksum-associated mappings on compaction before retiring old chain files.

**REQ-object-directory-midx-sidecars** (behavior): MIDX writing with a reverse index or bitmap requested MUST publish the MIDX, its checksum-associated reverse mapping, and then its bitmap in ordered phases, each atomic by durable temporary-file rename, writing the reverse mapping whenever a bitmap is requested.

**REQ-object-directory-midx-cleanup** (behavior): Superseded MIDX retirement MUST perform ordered durable unlinks of inactive index or chain files and their associated `.rev` and `.bitmap` files under the maintenance and MIDX locks after replacement or invalidation is durable, preserving every file used by the active checksum or chain.

**REQ-object-directory-midx-expire** (behavior): Explicit MIDX expiry MUST run a retain-all removal round selecting only local kept packs named by the validated current MIDX to which no MIDX object entry points, excluding keep-marked and cruft packs, with an absent MIDX selecting no packs.

**REQ-object-directory-midx-expire-coverage** (invariant): An expiry candidate MUST be retired only after its individual index's every object is checked under the round's decision hold to have a durable kept copy at the MIDX's selected location in another nonretiring pack, with required marks and ages preserved and pinned packs deferred under REQ-object-directory-pin-skip.

**REQ-object-directory-midx-expire-authority** (invariant): MIDX expiry MUST retain REQ-object-directory-delist-round, REQ-object-directory-midx-retire and all round guarantees, removing pack files rather than objects, with no authority to discard the last copy.

**REQ-object-directory-midx-expire-endings** (behavior): Expiry MUST retain the round's bounds, outcome summary and error precedence, returning removed, deferred and retained pack paths, refusing a multiple-layer chain as invalid MIDX options and a damaged MIDX as corrupt before any inventory change.

**REQ-object-directory-midx-verify** (behavior): Explicit MIDX verification MUST read the active MIDX or every layer of its active chain and the named individual pack indexes, checking format, trailer checksum, every id's pack selection and offset against its named pack's index, chain order, layer filename/trailer associations, local pack positions, cumulative count overflow and cross-layer duplicate ids.

**REQ-object-directory-midx-write-endings** (behavior): MIDX writing and retirement MUST return their file update results when inputs decode, lock acquisition meets its bounds, and writes and durability succeed, otherwise ending only in invalid MIDX options, corrupt, lock held, capability missing, storage failure, cancelled, outcome unknown or a requested bitmap writer's error.

**REQ-object-directory-midx-precedence** (behavior): MIDX writing MUST check an already raised cancellation signal before storage access, refuse invalid MIDX options before publication, and remove its temporaries and release its MIDX lock before releasing its own maintenance lock hold on every ending.

**REQ-object-directory-midx-repack-selection** (behavior): MIDX batch repacking MUST select nonempty local MIDX packs from the eligible pack set, excluding cruft, in oldest-mtime order with lexical basename ties, estimating each pack's contribution via exact nearest-integer rational scaling `round(selectedCount * packBytes / entryCount)` (rounding half up, using `packBytes` when `selectedCount >= entryCount` and saturating at `2^64 - 1`), skipping a pack whose estimate is at least a positive byte budget, and adding candidates until reaching or exceeding the budget (zero budget selecting all eligible packs, fewer than two producing no rewrite).

**REQ-object-directory-midx-repack** (behavior): Explicit batch repacking MUST validate the MIDX and its selected locations before changes, compose a retain-all MIDX-batch round, then write a replacement MIDX covering the new packs, returning the selected and written packs and both phases' update results.

**REQ-object-directory-midx-repack-endings** (behavior): Batch repacking MUST proceed in ordered phases across its removal round and MIDX write, return unchanged for an absent MIDX, and refuse a multiple-layer chain as invalid MIDX options or damaged selection metadata as corrupt before any store inventory change.

**REQ-object-directory-info-packs** (wire): When explicitly updating `info/packs`, the directory store MUST write one line `P ` followed by the basename of each listed pack and newline, then one final newline.

**REQ-object-directory-info-packs-read** (behavior): Local object lookup MUST ignore `info/packs` as an authority, including when it is absent or stale.

**REQ-object-directory-info-packs-order** (wire): Pack advertisement MUST preserve the last occurrence order of still-listed packs in a readable old `info/packs`, ignoring blank lines, obsolete pack names and unrecognized lines other than ones beginning `D` or `T`, then append other listed packs in lexical basename-byte order (using lexical order for all packs when the old file is absent, unreadable or contains a `D` or `T` line).

**REQ-object-directory-info-packs-force** (behavior): An advertisement-file update for `info/packs` or `info/refs` MUST compare the complete generated bytes and length with the old file when unforced and leave an equal file and its mtime untouched, with force publishing even equal bytes.

**REQ-object-directory-info-packs-publish** (invariant, refines REQ-operations-guarantee-named): An `info/packs` update MUST be atomic over that file by durable temporary-sibling rename, reading only the local pack inventory and old advertisement.

**REQ-object-directory-info-packs-endings** (behavior): Updating `info/packs` MUST succeed with its written or unchanged path when pack enumeration, generation and publication succeed, otherwise ending only in corrupt, capability missing, storage failure, cancelled or outcome unknown.

## Physical verification and measurements

**REQ-object-directory-physical-verify** (behavior): Explicit physical verification MUST enumerate every local kept pack and every loose file matching REQ-object-directory-loose-name and examine each physical copy independently, including duplicates of one id and packs with damaged indexes, also checking present reverse indexes of the active MIDX or chain under REQ-object-directory-midx-verify-reverse.

**REQ-object-directory-physical-pack** (behavior): Pack verification MUST check REQ-pack-trailer, REQ-object-directory-index-trailer and every version-2 index CRC under REQ-object-directory-index-crc, decode every pack entry through its delta bases, hash its reconstructed type and content, and compare the result and offset with its individual index's claimed id.

**REQ-object-directory-physical-sidecars** (behavior): Physical verification MUST check each present pack `.rev` and `.mtimes` against REQ-object-directory-reverse-format and REQ-object-directory-mtimes-format, including exact length, row count, hash identifier, pack association, file digest, and the reverse permutation against actual entry offsets.

**REQ-object-directory-midx-verify-reverse** (behavior): MIDX verification MUST check each present checksum-associated `.rev` for header, length, row count, association, file digest under REQ-object-directory-midx-reverse, and permutation against selected pack offsets, including the complete first-pack range required when `BTMP` is absent.

**REQ-object-directory-physical-loose** (behavior): Loose verification MUST check REQ-object-directory-loose-bytes to its end and compare the hash of the declared type and content with the id encoded by its path, preserving unknown declared type bytes under REQ-object-source-corrupt-type.

**REQ-object-directory-verify-report** (behavior): Physical and MIDX verification MUST return per-file and per-entry findings with path, pack offset or index row, claimed id where available, failed check and expected and observed values, continuing independent checks after established damage.

**REQ-object-directory-inquiry-readonly** (invariant): Directory verification and measurement inquiries MUST change no state, file time, root or lock file.

**REQ-object-directory-inquiry-endings** (behavior): Inquiries MUST check initial cancellation before reads and finish with their specified result when required reads and decoding succeed, otherwise returning storage failure, corrupt for required undecodable metadata, or cancelled.

**REQ-object-directory-verify-readonly** (invariant, refines REQ-object-directory-inquiry-readonly): Physical and MIDX verification MUST retain the common inquiry contract, identifying observed file instances without repairing damage.

**REQ-object-directory-verify-endings** (behavior, refines REQ-object-directory-inquiry-endings): Verification MUST apply the common inquiry endings with corruption, digest disagreement, collision detection and length limits reported as findings, leaving only storage failure and cancelled as operational errors.

**REQ-object-directory-measure-loose** (behavior): Loose shard counting MUST read only directory entry names in a caller-selected two-hexadecimal-digit shard directory (`00/` through `ff/`), count names matching the suffix grammar of REQ-object-directory-loose-name without opening their content, and return the exact entry count, with an absent shard directory contributing zero.

**REQ-object-directory-measure-packs** (behavior): Local non-keep pack inquiry MUST read local pack membership and corresponding `.keep` presence and return the count and names of kept packs without that mark, including cruft and promisor packs and excluding alternate storage.

**REQ-object-directory-measure-uncovered** (behavior): Uncovered-pack inquiry MUST read local pack membership and the currently usable MIDX's pack-name coverage, including active chain layers, returning the count and names outside that coverage, the MIDX identity used, and any fallback reason under REQ-object-directory-midx-fallback.

**REQ-object-directory-measure-readonly** (invariant, refines REQ-object-directory-inquiry-readonly): Measurements MUST retain the common inquiry contract, with supplied alternate directories measured separately and identified in the result.

**REQ-object-directory-measure-endings** (behavior, refines REQ-object-directory-inquiry-endings): A measurement MUST apply the common inquiry endings to its specified counts, never turning a failed directory read into a zero count.

## Marks, publication, ages and retention

**REQ-object-directory-promisor-mark** (wire): A kept pack MUST carry the promisor mark exactly when its matching `.promisor` file exists, independently of that file's contents.

**REQ-object-directory-promisor-write** (wire): A `.promisor` file written by this library MUST be either empty or contain lines of a same-format hexadecimal object id, a space, the advertised reference name and a newline.

**REQ-object-directory-keep-mark** (wire): A kept pack MUST carry the keep mark exactly when its matching `.keep` file exists, its contents being uninterpreted and written empty or as explanatory text.

**REQ-object-directory-kept-roots** (behavior): The directory assembly MUST supply as a root source the ids held through packs marked keep or promisor, for as long as those marks stand.

**REQ-object-directory-keep-retain** (invariant): A removal round MUST NOT delist a pack bearing a `.keep` file or remove that file as ordinary retirement.

**REQ-object-directory-marks-preserve** (invariant): Rewriting marked packs MUST preserve their marks on replacement forms before retiring the originals.

**REQ-object-directory-publish-unit** (invariant): A pack ingestion or batch persistence that adds forms MUST list one pack containing every persisted object, except that unmarked objects persisted individually can be listed as loose files.

**REQ-object-directory-publish-pack-bytes** (invariant): Listing a pack MUST follow making both its pack and index bytes durable.

**REQ-object-directory-publish-pack-name** (invariant): Listing a pack MUST follow installing its final pack name and making that name durable.

**REQ-object-directory-publish-pack** (behavior): Listing a pack MUST atomically rename its index into its final name, that appearance being the switch when the store publishes the pack.

**REQ-object-directory-publish-sidecars** (invariant): A pack's authoritative side files, including its promisor mark and per-object times when present, MUST be durable under their final names before its index appears.

**REQ-object-directory-publish-sidecars-own** (invariant): Before installing an unlisted pack's index, the operation listing it MUST durably make the same-stem side files exactly those of its own pack, removing every leftover side file not belonging to that listing.

**REQ-object-directory-pack-install-delete** (invariant): Where a pack file exists, installing an unlisted pack and deleting an unlisted pack's files at the same name MUST exclude each other through an exclusive lock on the current pack file, held across the identity and listing checks and all same-stem file changes.

**REQ-object-directory-pack-install-listed** (invariant): Installing a pack whose name is already listed MUST NOT take a pack-file lock.

**REQ-object-directory-publish-loose** (behavior, refines REQ-filesystem-publish-bytes): Publishing one loose file MUST make its temporary file's bytes durable before atomically renaming it to the id-derived path, that appearance being the switch.

**REQ-object-directory-publish-name-exists** (invariant): Installing a name already listed MUST NOT replace different bytes, discard a mark or lower an object's age.

**REQ-object-directory-publish-durable** (invariant): Object persistence or pack ingestion MUST NOT report success before its listing, marks, ages and all store inventory changes on which it relied would outlast a crash.

**REQ-object-directory-causal-durable** (invariant): Before its switch, object persistence or a round MUST make durable every earlier store inventory change listing a stored form of an object it relies on, syncing `pack/`, the loose subdirectories containing those forms, and the object directory itself.

**REQ-object-directory-prior-durable** (invariant, refines REQ-object-removal-prior-durable): Before its switch, a round MUST sync the files and directories changed by earlier rounds' switches so those switches would outlast a crash.

**REQ-object-directory-delisting-durable** (invariant): Deleting the pack bytes or authoritative side files of a delisted pack MUST follow making its index's removal durable.

**REQ-object-directory-no-pending** (invariant): A directory store MUST keep no instruction to finish a publication or a retirement on a later opening.

**REQ-object-directory-clock** (invariant): A directory store's store time MUST be the filesystem's clock and timestamp resolution, not the clock used to author commits.

**REQ-object-directory-file-ages** (behavior): A directory store MUST read a loose form's age from its modification time, an ordinary pack entry's age from the pack file's modification time, and a cruft entry's age from its `.mtimes` row, taking the latest age across copies.

**REQ-object-directory-refresh-time** (behavior, refines REQ-object-removal-age-refresh): A refresh recorded by changing a loose or ordinary pack file's time MUST set it to the later of current store time and the first representable moment after the object's previous age, under ordering that prevents concurrent refreshes from losing an advance.

**REQ-object-directory-refresh-shared** (behavior): A refresh of a listed loose or pack file whose link count is above one MUST first replace it by a private copy, published as its layout publishes any stored form, and change only that copy's time.

**REQ-object-directory-refresh-cruft** (behavior): Refreshing an object held only in cruft packs MUST record the refreshed age on a fresh loose copy, made durable under the hold, without changing the other cruft entries' ages.

**REQ-object-directory-retire-age** (invariant, refines REQ-object-removal-age-kept): Retiring a copy MUST preserve the object's latest age in the remaining forms, with the rounding permitted by REQ-object-removal-age-kept.

**REQ-object-directory-round-generation** (invariant, refines REQ-object-removal-announce): A directory maintenance or removal round MUST coordinate with concurrent maintenance processes through standard Git lockfiles — acquiring `gc.pid` with stale local-PID fencing and grace-window recovery alongside `.keep` and `multi-pack-index.lock` — rather than writing proprietary sidecar files.

**REQ-object-directory-round-evidence** (invariant): Reclaiming unlisted temporary packs (`tmp_pack_*`) or orphaned side files MUST preserve active `.keep`, `.promisor`, `.mtimes` and `gc.pid` files.

**REQ-object-directory-delist-round** (invariant): A pack or loose form MUST be delisted through this library only by an explicit object deletion or maintenance round.

**REQ-object-directory-pin-check** (invariant): A maintenance round delisting a pack MUST verify that the pack does not carry a `.keep` file and that replacement packs covering all retained objects are durably indexed before unlinking the superseded `.idx` and `.pack` files.

**REQ-object-directory-pin-skip** (behavior, refines REQ-pack-write-pin-skip): A pack protected by a `.keep` mark or active in-process reader pin MUST be skipped by destructive unlinking and deferred to a later round rather than unlinked while protected.

## Removal over the directory

**REQ-object-directory-round-prepare** (invariant): A directory removal round MUST make and list replacement forms only after its decision, preserving holding and closure at every preparatory inventory change.

**REQ-object-directory-round-pack-only** (structural): A directory removal round MUST list replacement forms in packs, except loose replacements selected by REQ-object-removal-rewrite-loosen, each published through REQ-object-directory-publish-loose with its preserved age durable before listing.

**REQ-object-directory-round-selection** (behavior): A directory round MUST apply rewrite selection to pack counts obtained from individual indexes, applying output size limits after selection, retaining unselected packs unless removal and deferred-retirement rules require their replacement, supplying separate ordinary and promisor geometric groups, excluding cruft packs from geometry, and assigning loose objects to the ordinary group without counting them in the geometric split.

**REQ-object-directory-round-cruft** (behavior): A directory round MUST accept an explicit choice to separate selected unreachable kept objects into a cruft output or combine them with their selected mark group's output for both all-into-one and geometric selection, using `.mtimes` for any output needing per-object ages under REQ-object-removal-age-kept and accepting a separate maximum cruft size that overrides the ordinary pack limit (zero inheriting the ordinary limit).

**REQ-object-directory-cruft-combine** (behavior): Cruft grouping MUST accept a combine-below byte threshold, with positive threshold and no explicit expiration retaining existing cruft packs at least that size and combining only smaller cruft packs with new cruft, while zero or an explicit expiration considers every otherwise eligible cruft pack.

**REQ-object-directory-evict-record** (wire): Promised-object provenance in a directory store MUST be represented through standard Git `.promisor` pack companion files, without writing proprietary sidecar files; undecodable `.promisor` pack indexes fail required reading as corrupt rather than silently losing promises.

**REQ-object-directory-evict-switch** (behavior): A directory eviction of promised blobs MUST retain `.promisor`-marked packs for the referring commits, trees or tags and write `.promisor`-marked replacement packs omitting the evicted blobs before unlinking the original packs, preserving `.keep` marks and active reader pins.

**REQ-object-directory-round-split** (invariant): Every split replacement MUST have its own pack, index, marks and required times table durable before originals retire, retaining one unsplit gathered pack as the single removal-switch carrier under REQ-object-directory-round-final-copies.

**REQ-object-directory-round-loosen** (behavior): A loosening round MUST install loose replacements before retiring source packs, preserve each object's age under REQ-object-removal-age-kept, keep marked objects in compatible packs and retain REQ-object-directory-round-gather for actual object removal.

**REQ-object-directory-export** (behavior): Explicit external pack export MUST take a destination pack prefix, selected ids, source, writer options, marks, ages and cancellation, write self-contained pack/index pairs and required sidecars with checksum suffixes, publish each index last under the pack publication rules, and make all output durable before any dependent source retirement or removal.

**REQ-object-directory-export-endings** (behavior): Export MUST proceed in ordered phases across atomic pack listings, return paths, ids and completed output summaries when all source reads, writing and durability succeed, and otherwise retain pack-writer and file-tree errors with completed and uncertain outputs.

**REQ-object-directory-round-expire-to** (behavior): A round with an expire-to destination MUST export every object it will remove, with preserved ages in cruft sidecars, under REQ-object-directory-export before its removal switch, using REQ-object-directory-export-endings for the external step.

**REQ-object-directory-round-gather** (behavior): Before retiring originals, a directory round performing ordinary collection MUST list one cruft pack gathering the unreachable objects from both loose files and packs, including the expired objects, except objects retained outside it by marks, pins or command-local exclusions and everything reachable from those objects.

**REQ-object-directory-round-kept** (invariant): Before retiring an original form, the round MUST have durably listed replacement forms for every object held only through that original, preserving its required marks and age.

**REQ-object-directory-round-retire** (behavior): Retirement of original packs MUST proceed one index unlink at a time, after replacement listing and the pin check, with the replacement-coverage check and index unlink together under the decision's exclusive maintenance lock hold before it is released, and pack and side-file deletion following delisting.

**REQ-object-directory-round-loose** (behavior): Retirement of a loose form MUST unlink its file as one inventory change under the decision's exclusive maintenance lock hold, with that hold spanning the check that another listed form holds the object and preserves its age through the unlink.

**REQ-object-directory-round-expire** (behavior): A directory round removing objects through ordinary collection MUST durably list the cruft output packs rewritten to hold every object of the gathered pack that the round keeps under REQ-object-removal-removes, then cease holding its entire removed set by unlinking the old gathered pack's index at one switch under its decision's exclusive hold.

**REQ-object-directory-round-empty** (behavior): When no object is kept in the rewritten cruft pack, the round MUST omit that empty replacement and use the old gathered pack's index unlink as its removal switch.

**REQ-object-directory-round-final-copies** (invariant): At the removal switch, every object the round removes MUST have no listed form outside the one gathered pack being delisted.

**REQ-object-directory-round-crash** (invariant, refines REQ-object-removal-crash): After a crash, the directory MUST have lost none or all of the removed set, with every earlier original-form retirement durable before the final index unlink can become durable.

**REQ-object-directory-round-orphans** (behavior): A round MUST reclaim orphaned same-stem side files whose index is absent under its decision's exclusive maintenance lock hold before it is released, on the same eligibility as unlisted packs, subject to REQ-object-removal-staged and, when the pack file exists, its exclusive pack lock.

## Shallow history and alternates

**REQ-object-directory-shallow-write** (wire): A written `shallow` file MUST contain one full lowercase hexadecimal commit id and newline per set member, without duplicates, with no file representing the empty set.

**REQ-object-directory-shallow-read** (wire): Reading `shallow` MUST accept git's same-format hexadecimal id at the start of each line, ignoring text after that id, letter case and duplicate entries, accepting an absent file, an empty file and a final line without newline.

**REQ-object-directory-shallow-bad** (behavior): A shallow line that does not begin with a full hexadecimal id of the store's hash format MUST fail its reading as corrupt.

**REQ-object-directory-shallow-drop-absent** (behavior, refines REQ-shallow-states): At its next shallow change, the directory store MUST drop previous set members whose commits are not held by either the local store or an alternate, before forming the union with the requested replacement set.

**REQ-object-directory-shallow-order** (behavior, refines REQ-shallow-guarantee): A shallow change MUST perform three ordered steps: durably widen to the union of the retained old set and replacement set; persist the incoming objects durably under that union; then durably narrow to the replacement set.

**REQ-object-directory-shallow-closed** (invariant, refines REQ-shallow-closed): Each visible and crash-surviving step of a shallow change MUST leave every parent target of a commit it takes out of the set, other than one exempt as a promised id, counted as held durably with the expected commit type.

**REQ-object-directory-shallow-lock** (invariant): Shallow changes MUST exclude other shallow writers by exclusively creating `shallow.lock` during each replacement, only while holding the maintenance lock exclusively.

**REQ-object-directory-shallow-hold** (invariant): Each step of a shallow change MUST keep its own maintenance lock hold from before its checks and refreshes through its durable completion: exclusive for widening, shared for persisting the objects, and exclusive for narrowing.

**REQ-object-directory-shallow-no-nest** (structural): A shallow change MUST use its current step's maintenance lock hold without asking for a nested hold, releasing that hold before asking for the next step's hold.

**REQ-object-directory-shallow-narrow-hold** (invariant): Narrowing the shallow set, including dropping absent entries, MUST take an exclusive maintenance lock hold from before checking the affected commits and parents until the narrowing is durable.

**REQ-object-directory-shallow-locked** (behavior, refines REQ-filesystem-lock-wait): A shallow change whose one attempt to create `shallow.lock` finds that path already exists MUST fail with shallow locked, carrying the lock's path as data.

**REQ-object-directory-shallow-serial** (invariant): Each step of a shallow change through this library MUST be serial with other shallow changes' steps, comparing the set before changing it or persisting objects and failing with shallow conflict if the set differs from the one that change last installed.

**REQ-object-directory-shallow-replace** (behavior, refines REQ-filesystem-publish-bytes): A change to a nonempty shallow set MUST write and sync `shallow.lock`, atomically rename it onto `shallow`, and sync the shared repository directory before proceeding to a step that relies on the change's durability.

**REQ-object-directory-shallow-empty** (behavior): Narrowing to the empty set MUST unlink `shallow` under its lock and make the unlink durable before reporting success.

**REQ-object-directory-shallow-interrupted** (invariant): An unsuccessful shallow change MUST leave only a prefix of its ordered steps effective, with no step taking effect after the operation ends.

**REQ-object-directory-alternates-read** (wire): The directory store MUST interpret `info/alternates` as newline-separated paths.

**REQ-object-directory-alternates-relative** (wire): Relative alternate paths MUST be resolved against the object directory containing `info/alternates`.

**REQ-object-directory-alternates-skip** (wire): Reading `info/alternates` MUST skip empty entries and lines beginning `#`.

**REQ-object-directory-alternates-quoted** (wire): A valid git C-style quoted path in `info/alternates` MUST be unquoted before resolving it.

**REQ-object-directory-alternates-literal** (wire): Malformed quoting in an `info/alternates` entry MUST be treated as literal path text.

**REQ-object-directory-alternates-order** (behavior): Alternate sources MUST follow the local store in a union, in depth-first file order, suppressing already visited canonical directories, with direct alternates at depth zero and recursion through depth five inclusive.

**REQ-object-directory-alternates-unusable** (behavior): Alternate paths that cannot be normalised, do not name directories or would exceed that recursion depth MUST be skipped without failing opening.

**REQ-object-directory-alternates-readonly** (invariant): Operations on the borrowing directory store MUST NOT write, refresh, retire or remove anything in an alternate directory; only explicit alternates editing or creation writes the borrower's own `info/alternates`.

**REQ-object-directory-alternates-write** (wire): Writing alternate entries MUST encode one path and LF per entry using the reading grammar above, git C-style quoting when literal bytes would be interpreted as a comment, quoting or a line break, with relative paths based on the final object directory and no duplicate resolved directories.

**REQ-object-directory-alternates-edit** (behavior): Explicit entry addition or removal MUST take an expected entry list, ordered edits, finite maintenance and lock wait bounds and cancellation, acquire the borrower maintenance lock exclusively then `info/alternates.lock`, compare the expected list, and publish the complete replacement by durable temporary-file rename under REQ-filesystem-publish-bytes, releasing `info/alternates.lock` before the maintenance lock.

**REQ-object-directory-alternates-edit-endings** (behavior): Editing MUST be atomic over the file, return the old and new lists and path when comparison, encoding and durable publication succeed, and otherwise return alternate conflict, lock held, capability missing, storage failure, cancelled or outcome unknown with path and offending entry.

**REQ-object-directory-dissociate** (behavior): Explicit dissociation MUST enumerate the local-first alternate union, import alternate-only objects into the local store with their required marks, then run a retain-all all-into-one round over that imported union, followed by removal of the captured alternate entries only after checking under the edit's exclusive hold that every captured object and current nonboundary root dependency has a durable local copy.

**REQ-object-directory-dissociate-endings** (behavior): Dissociation MUST proceed in ordered phases across import publications, the retain-all round and the atomic alternates edit, retain entries on any failed copy or final coverage check, use missing for absent required objects and alternate conflict for a changed list, and succeed when those dependencies succeed.

**REQ-object-directory-alternates-links** (behavior): The repository's link checks MUST accept a target supplied by an alternate with the expected type as present, without treating it as locally held store content.

## Opening, operation endings, settings and interoperation

**REQ-object-directory-open-success** (behavior): A successful open MUST yield a directory store over the supplied location and hash format, with its inventory and shallow set reflecting existing files and no recovery work performed.

**REQ-object-directory-open-readonly** (invariant): Opening a directory store MUST NOT create locks, repair indexes, refresh timestamps, remove leftovers or otherwise write storage.

**REQ-object-directory-open-outcomes** (behavior): An opening that ends MUST end in success or corrupt, storage failure or cancelled, each only when its defined cause is present in reading the directory metadata.

**REQ-object-directory-open-live** (behavior): Opening MUST succeed when the object directory exists and is readable, the store metadata and shallow file it reads decode, storage answers without failure and cancellation remains unraised, including on read-only storage and with no lock files yet present.

**REQ-object-directory-open-cancel** (behavior): Opening begun with its cancellation signal raised MUST fail with cancelled ahead of inspecting files.

**REQ-object-directory-publish-outcomes** (behavior): Directory object persistence or pack ingestion that ends MUST end only in success or an error allowed by the store persistence or pack receipt contracts with its cause present.

**REQ-object-directory-publish-live** (behavior): Directory object persistence or pack ingestion MUST succeed when its inputs are valid, storage and locks answer without failure, and cancellation remains unraised, without failing merely because the store has loose objects, version-1 indexes, marks or accelerators written by native git.

**REQ-object-directory-publish-overflow** (behavior): Directory pack ingestion not refused by an opening error rule, whose incoming objects, including any bases needed for a self-contained pack, number more than 2^32 - 1, MUST fail with pack writing overflow before any switch, leaving the store unchanged.

**REQ-object-directory-round-outcomes** (behavior): A directory round that ends MUST end only in success or an error allowed by REQ-object-removal-outcomes with its cause present, using outcome unknown after its switch if durability cannot be established.

**REQ-object-directory-round-live** (behavior): A directory round MUST succeed under REQ-object-removal-live-round's conditions, treating a pinned pack as a deferral rather than a reason to wait beyond its bound.

**REQ-object-directory-round-precedence** (behavior): A directory round MUST apply removal refused for a precious store before cancellation, and invalid rewrite selection then invalid pack options before cancellation on a non-precious store, with already raised cancellation otherwise preceding file inspection or changes.

**REQ-object-directory-shallow-outcomes** (behavior): A shallow change that ends MUST end in success or shallow conflict, shallow locked, invalid shallow change, format mismatch, or an error from object persistence or pack ingestion, each only when its defined cause is present in the inputs or a step it performed.

**REQ-object-directory-shallow-live** (behavior): A shallow change MUST succeed when its expected set matches, its input sets have non-absent same-format ids, each replacement entry will name a held commit, the object persistence step meets its success conditions, every parent exposed by narrowing is held with commit type or exempt as a promised object, storage and locks answer without failure, no writer or crash leftover prevents acquiring `shallow.lock`, and cancellation remains unraised.

**REQ-object-directory-shallow-precedence** (behavior, refines REQ-shallow-cancel): A shallow change MUST apply these opening errors in order: format mismatch for an id of the other hash format; invalid shallow change for an absent id; cancelled for an already raised signal; shallow conflict after reading the actual set, all before changing the set or persisting objects.

**REQ-object-directory-shallow-kinds** (behavior): The shallow locked error MUST be distinguishable from every error kind defined by the other object specifications.

**REQ-object-directory-ends** (behavior): Opening or a shallow change MUST end when its finite inputs are available, every storage and lock demand is answered and, from some moment on, the records and forms it uses stop being replaced by other operations.

**REQ-object-directory-shared-permission** (behavior): A directory store given a shared-permission choice other than umask MUST set, on each file and directory it creates, the resolved shared permission mode: group adds octal 0660 and everybody octal 0664 to the created mode, an exact octal mode replaces the created permission bits (`0777`) by that mode masked to octal 0666, with write bits (`0222`) dropped when the owner has no write bit (`0200`), read bits (`0444`) copied to execute bits (`0111`) on directories and when the owner has execute (`0100`), and the set-group-id bit (`02000`) set on directories where supported when group read or write access (`0060`) is granted.

**REQ-object-directory-git-read** (wire): Every native-format file written by the directory store MUST be readable by the pinned Git oracle in a repository of the same hash format, subject to git's separately applied object-content and repository-extension checks.

**REQ-object-directory-git-write** (behavior): The directory store MUST read the native files the pinned Git oracle writes in the forms specified here, including version-1 indexes, keep and promisor side files, cruft packs and bitmap-bearing or incremental multi-pack indexes.

**REQ-object-directory-private-files** (invariant): The directory store MUST use only standard Git object, pack, index, sidecar (`.keep`, `.promisor`, `.mtimes`, `.rev`, `.bitmap`, `multi-pack-index`, `loose-object-idx`) and lock (`.lock`, `tmp_pack_*`, `tmp_obj_*`, `incoming-XXXXXX`) filenames, never writing proprietary sidecar files into the object directory.
