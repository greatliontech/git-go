# Domain objects, outgoing links, and semantic interpretation

Domain object capabilities (generic objects, commits, trees, tags, tree entries, zero-allocation tree cursors, read-only filesystem projections, tag peeling and header records) expose lazy, result-scoped semantic interpretations and relationships over stored or constructed objects without silently rebuilding or normalizing content. Object kinds and ids follow [object identity](identity.md); [sources](source.md) provide acquisition.

## Terminology

**domain object** (term): a read-only logical object capability (generic object, commit, tree or tag) with a bound hash format and lazy, cancellation-aware operations for identity, kind, size, content streaming, semantic fields and related objects.

**canonical tree** (term): a readable tree with unique entry names in directory-suffixed byte order and mode bytes `100644`, `100755`, `120000`, `40000` or `160000`.

**person identity** (term): byte-preserving person name and email strings with a recorded timestamp (signed 64-bit Unix seconds and signed UTC offset in minutes).

**duplicate field** (term): the error kind caused by requesting a singleton semantic header (`author`, `committer`, `encoding`, `tree`, `object`, `type`, `tag` or `tagger`) when more than one matching physical header exists.

**link** (term): a reference from one object to another, carrying its target object id and expected object kind.

**malformed** (term): the error kind reported when content cannot be parsed as an object of its declared kind.

**declared type** (term): the logical object kind named by a tag's `type` header value.

**hex id** (term): the exact number of hexadecimal characters of an object id's text form under a hash format.

**tree entry** (term): one item of a tree (mode, name and target object id).

**mode value** (term): the octal number a tree entry's mode characters denote, reduced to its lowest 16 bits.

**entry kind** (term): one of regular file, executable file, symbolic link, directory or submodule.

## Domain objects and lazy evaluation

**REQ-object-view-lazy-handles** (behavior): Capability creation and hash-format inspection MUST perform no content or metadata reads, return domain capabilities when navigating from a commit (to tree and parents), tree (to entries and entry targets) or tag (to target) without eagerly reading target content, and refuse to implicitly resolve gitlink entries (`160000`) through the containing tree's store (failing with capability unavailable when resolved without submodule context).

**REQ-object-view-lazy-content** (invariant): Domain object capabilities MUST represent stable logical values across repeated streaming, metadata and field requests, return caller-owned copies and byte buffers, and remain usable after failed or cancelled calls.

**REQ-object-view-lazy-effects** (behavior): Fallible domain operations MUST observe cancellation after checking invalid arguments, preserve source admission precedence and requested-ID provenance, retain acquisition failure causes, complete stream cleanup before returning materialized results, reject incompatible backing kinds before semantic interpretation, keep hash format, object kind, and object id synchronous, and perform no implicit hash or signature verification.

**REQ-object-view-headers** (behavior): Header inspection and extra-header extraction MUST expose framed headers in stored order as name/value header records with exact case-sensitive names (preserving repeated and unknown headers), fail extra-header extraction if header framing or the header/message boundary is malformed, and expose commit/tag messages as body content streams.

**REQ-object-view-bytes** (invariant): Opening an object's content stream MUST yield the object's exact logical content byte for byte, including all separators, trailing bytes and uninterpreted fields.

**REQ-object-view-id** (behavior): Requesting an object's id MUST return the bound requested id on lookup-derived objects without recomputing from damaged bytes, and return the upfront computed id on constructed objects.

**REQ-object-view-types** (structural, refines REQ-kind-values): Every valid object kind MUST be one of `commit`, `tree`, `blob` or `tag`.

**REQ-object-view-readable** (behavior): Semantic operations on a commit, tree or tag MUST validate only the framing and field grammar required for the requested result: full tree entry enumeration validates all entries under five-mode admission; single-name tree entry lookup requires reliable tree framing and interprets only the uniquely matched entry's mode; commit parent enumeration parses all physical `parent` headers in stored order with repeats kept; and singleton field accessors validate header framing and unique selection of that header without failing on unrelated malformed headers.

**REQ-object-view-fields** (behavior): Optional singleton headers (commit `encoding` and tag `tagger`) MUST report established absence without error when absent from a well-framed header region, and fail when malformed or duplicated.

## Trees

**REQ-object-view-tree-stream** (behavior): Raw tree entry scanning MUST expose every framed record (`<octal-mode> <non-empty-non-NUL-name>\x00<digest>`) in stored order with its byte offset, mode, name and target id (failing as malformed on any framing violation), while semantic tree entry enumeration exposes the ordered collection of interpreted tree entries (each carrying name, mode, target id, and lazy target object resolution).

**REQ-object-view-tree-mode** (behavior): Standard semantic entry interpretation MUST admit only the five Git entry modes `100644` (regular file), `100755` (executable file), `120000` (symbolic link), `040000` (directory, including `40000` and leading octal zeros) and `160000` (gitlink), while mode classification under the 16-bit octal mask `170000` maps `100000` to regular/executable file (by bit `0100`), `120000` to symbolic link, `040000` to directory and any other bits to gitlink (`160000`).

**REQ-object-view-tree-lookup** (behavior): Single-name tree entry lookup MUST scan the tree's framed records, fail with missing-field when no record matches, fail with duplicate-field when multiple records match (even if one has an invalid mode), and otherwise interpret the sole matching record.

## Headers and messages

**REQ-object-view-header-region** (wire): Commit and tag header parsing MUST delimit headers at the first empty LF-terminated line, exposing all subsequent bytes as the message body (or reporting no message separator when content ends first).

**REQ-object-view-header-access** (behavior): Header parsing MUST expose physical headers in stored order, splitting each non-continuation line at its first space into name and value and attaching immediately following space-led continuation lines.

**REQ-object-view-header-unfold** (wire): An unfolded header value MUST retain each line's bytes and LF while removing the header name and first separating space on line one and one leading space on each continuation line, with the parsed header value omitting the structural terminal LF.

**REQ-object-view-header-odd** (behavior): A header-region line without a separating space or an orphan leading-space continuation MUST fail header parsing as malformed while remaining inspectable through the raw content stream.

**REQ-object-view-message** (behavior): Reading a commit's or tag's message MUST return a content stream for the exact bytes after the empty header separator line without transcoding, newline adjustment or signature removal, and report established absence when no separator line exists.

**REQ-object-view-encoding** (behavior): Reading a commit's encoding MUST select the `encoding` header under unique selection, strip its structural terminal LF, and return the value when present, established absence when absent, or an error when duplicated or containing NUL or LF.

## Commits, identities, tags, blobs, and links

**REQ-object-view-commit-links** (behavior): Commit relationship access MUST select the `tree` header under unique selection, parse its full hex id under the commit's hash format to return the bound tree capability, and extract all physical `parent` headers in stored order (repeats kept) to return bound commit capabilities.

**REQ-object-view-commit-people** (behavior): Commit author and committer access MUST select the `author` and `committer` headers under unique selection and parse each into a person identity, failing with missing-field, duplicate-field or malformed-field as applicable.

**REQ-object-view-author-duplicates** (behavior): Under unique header selection, multiple physical headers with the requested name MUST fail with duplicate-field carrying the field name and occurrence offsets, even when identical or malformed, without invalidating unrelated fields.

**REQ-object-view-ident-person** (behavior): Person-identity parsing MUST split at the first `<` and following `>`, rejecting additional `<` or `>`, NUL or LF in name or email, and stripping trailing spaces/tabs before `<` as separator syntax while preserving all other name and email bytes.

**REQ-object-view-ident-date-tokens** (behavior): Identity timestamp parsing MUST require one or more ASCII spaces/tabs after `>`, parse the timestamp token as signed 64-bit decimal Unix seconds, and require one or more spaces/tabs followed by `+HHMM` or `-HHMM` (hours `00`..`99`, minutes `00`..`59`) through the end of the line.

**REQ-object-view-ident-date** (behavior): Converting a recorded timestamp to a host calendar time MUST use a fixed-offset zone matching the recorded offset minutes, failing when outside the host time type's representable domain.

**REQ-object-view-ident-zone** (invariant): Original zone and timestamp spellings MUST remain preserved in the object's raw content stream.

**REQ-object-view-tag-target** (behavior): Reading a tag's target MUST select the `object` and `type` headers under unique selection, parse the target id and declared object kind (`commit`, `tree`, `blob` or `tag`), and return the bound target object capability without eagerly reading target content.

**REQ-object-view-tag-name** (behavior): Reading a tag's name MUST select the `tag` header under unique selection and return its single-line value without its terminal LF, failing if absent, duplicated or containing NUL or LF.

**REQ-object-view-tag-tagger** (behavior): Reading a tag's tagger MUST select the `tagger` header under unique selection, returning established absence when absent, the parsed person identity when valid, or an error when duplicated or malformed.

**REQ-object-view-blob** (behavior): A blob capability MUST be represented by the generic object capability, exposing its raw bytes without assigning an encoding or outgoing links.

**REQ-object-view-links** (behavior): Outgoing link extraction (from in-memory bytes or a content stream) MUST depend only on hash format, object kind and content, returning no links for blobs; non-gitlink entries in stored order for trees (expecting `tree` for directories and `blob` for files/symlinks under 16-bit mask `170000`, failing as malformed on bad framing); the `tree` link followed by all `parent` links in stored order for commits; and the single `object` link with its declared `type` for tags (failing as malformed if required link headers or framing are invalid).

## Walking a path

**REQ-object-view-path-walk** (behavior): Given a root tree and a slash-separated relative path, path lookup MUST split on `/`, look up each component by single-name tree lookup, descend intermediate directory entries, and return the final tree entry or a missing-field error if a component is absent or an intermediate entry is not a directory.

**REQ-object-view-path-no-follow** (invariant): Path walking MUST NOT follow symbolic links or gitlinks, or read the final non-directory target.

**REQ-object-view-path-input** (behavior): Any path component that is empty, contains NUL or `/`, or equals `.` or `..` MUST fail path walking as outside root before any read or cancellation check.

**REQ-object-view-path-type** (behavior): A required intermediate directory target whose stored object kind is not `tree` MUST fail path walking with unexpected object type.
