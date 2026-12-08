# Object sources

An object source provides read-side access to objects by id through narrow single-method capabilities (hash-format reporting, existence checking, object reading, prefix resolution, and enumeration). In-memory stores, loose stores, pack and MIDX stores, multi-store unions, and verifying or translating reader decorators all satisfy this contract.

## Terminology

**object** (term): an object kind paired with a finite sequence of content bytes whose length is the object's size.

**object source** (term): a read-side store capability holding objects under one hash format and answering lookups, content streams, prefix resolutions and scans.

**sound** (term): said of a stored object entry that decodes cleanly with content of its declared size whose computed object id matches the id under which it is held.

**records** (term): the index, directory or table entries an object source uses to locate held object ids.

**use** (term): an operation uses an object entry or index record from lookup until the read, content stream or listing completes, fails or is closed.

**read** (term): acquiring an object capability by id (generic or typed blob/tree/commit/tag acquisition) and reading its declared kind and size (**header read**) or opening an independent closeable payload stream (**content read**).

**content stream** (term): the caller-owned stream returned when opening an object that delivers content bytes in order up to the declared size and releases underlying resources on close.

**listing** (term): resolving a hexadecimal prefix or enumerating held object ids.

**prefix** (term): zero or more case-insensitive hexadecimal characters up to the source's hex id length.

**cancellation signal** (term): the caller's cancellation/deadline signal governing a lookup, stream read, prefix resolution or scan.

**admitted** (term): a lookup given a set, non-null id of an accepted hash format, or a prefix resolution given a valid prefix, or a scan or stream read invoked while its cancellation signal is not raised.

**change** (term): concurrent addition, replacement or removal of objects in a store.

**missing** (term): the error kind reported when the source does not hold the requested object id.

**corrupt** (term): the error kind reported when an entry or index record fails framing/decompression, delivers fewer or more bytes than its declared size, disagrees across duplicate records, fails hash verification in a verifying source, or disagrees with an authoritative accelerator check.

**storage failure** (term): the error kind reported when underlying I/O fails to deliver stored bytes.

**stale** (term): the error kind reported when a concurrent removal or repack retires the backing entry of an open content stream.

**size out of range** (term): the error kind reported when an entry declares a nonnegative size exceeding 2^64 - 1.

**cancelled** (term): the standard cancellation or deadline-exceeded error reported when the operation's cancellation signal is raised before completion.

**invalid prefix** (term): the error kind reported when prefix resolution is given text outside the source's valid hex prefix domain (or an ambiguous prefix in single-id prefix resolution).

**unexpected object type** (term): the error kind reported when a typed acquisition or traversal encounters an actual object kind different from the expected kind.

**union** (term): a composite object source formed over an ordered sequence of member sources sharing a hash format.

**verifying source** (term): a reader decorator that recomputes the cryptographic object id as a content stream is read to EOF.

## Acquisition and content streams

**REQ-object-source-typed-acquisition** (structural): An object source MUST expose narrow single-method read capabilities (format reporting, existence checking, reading, prefix resolution, and enumeration) together with typed domain object acquisition (blob, tree, commit, and tag) that binds synchronous format, kind, and id upfront, defers payload I/O until size, stream opening, or a domain accessor is called, enforces the expected kind when backing metadata or content is accessed, and binds child navigation (tree, parents, target, and entries) to the reader with zero upfront child I/O.

**REQ-object-source-completion-cores** (structural, refines REQ-architecture-completion-cores): The library MUST provide unified lazy object construction and reader-binding helpers turning a backend's stream/size callbacks into full typed domain objects (blobs, trees, commits, and tags) without backend-specific parser duplication.

**REQ-object-source-size-domain** (behavior): Source size handling MUST admit declared sizes from 0 through 2^64 - 1 and reject larger decoded nonnegative sizes as size out of range before content access (carrying the decimal size digits and maximum bound), while negative or malformed size encodings fail as corrupt.

**REQ-object-source-header** (behavior): A successful header read (kind and size) MUST return the object kind and declared byte size of the held object entry.

**REQ-object-source-content** (behavior): A successful content read (opening the stream) MUST establish the object's declared kind and size and return an independent content stream.

**REQ-object-source-stream** (invariant): Each byte delivered by a content stream MUST equal the decoded payload byte at that offset of the held object entry.

**REQ-object-source-stream-end** (invariant): A content stream MUST report end-of-file only when the underlying entry decoded cleanly to its end and delivered the exact declared size.

**REQ-object-source-stream-length** (invariant): A content stream MUST deliver exactly the declared number of bytes before end-of-file and never deliver bytes past that count.

**REQ-object-source-header-lazy** (behavior): A header or size query on a source (other than a translating source translating a compatibility-format id) MUST NOT read storage proportional to the object's payload size.

## Error taxonomy, precedence, and concurrency

**REQ-object-source-kinds** (behavior): The missing, corrupt, storage failure, stale, unexpected object type, cancelled, format mismatch, invalid lookup argument, invalid prefix, collision detected, length out of range, size out of range and invalid object kind errors MUST each be mutually distinguishable as distinct error kinds/types.

**REQ-object-source-error-id** (behavior): Every non-cancellation error returned by a lookup or content stream read MUST carry the requested object id.

**REQ-object-source-corrupt-type** (behavior): A corrupt error caused by a stored type spelling outside the four logical kinds MUST carry the raw declared type bytes and storage location when recoverable, without inventing a valid kind.

**REQ-object-source-list-failure** (behavior): A prefix resolution or scan that encounters a record corruption, storage error or callback error MUST return that error rather than succeeding with partial results.

**REQ-object-source-format** (behavior, refines REQ-object-id-format-mismatch): A lookup given a set object id of another hash format (including a null id of that format) MUST fail with format mismatch ahead of cancellation, unless handled by a translating source.

**REQ-object-source-absent** (behavior, refines REQ-object-id-absent-lookup): A lookup given the unset id or a same-format null id MUST fail with invalid lookup argument before storage access and ahead of cancellation.

**REQ-object-source-prefix-invalid** (behavior): Prefix resolution given non-hex text, a prefix shorter than minimum length, or a prefix exceeding the format's hex length MUST fail with invalid prefix ahead of cancellation.

**REQ-object-source-cancel-call** (behavior): An admitted lookup, prefix resolution or scan begun with cancellation raised MUST fail with the cancelled error.

**REQ-object-source-cancel-request** (behavior): Reading from a content stream whose opening cancellation signal is raised MUST fail with the cancelled error.

**REQ-object-source-handle-lifetime** (behavior): A content stream MUST release owned resources on terminal end-of-file, error or explicit close without draining unread bytes on close, execute cleanup at most once across repeated close calls, preserve cleanup errors alongside read errors, and borrow rather than close the parent source.

**REQ-object-source-concurrent** (invariant): An object source MUST be safe for concurrent lookups, listings and independent content streams across concurrent callers.

## Listing, unions, and verification

**REQ-object-source-list-match** (invariant): Every object id matched by prefix resolution MUST begin with the requested hex prefix and be held by the source during the call.

**REQ-object-source-list-once** (invariant): Prefix resolution and scanning MUST deduplicate held object ids so no id is visited or counted twice in one call.

**REQ-object-source-list-complete** (invariant): A prefix resolution or scan that succeeds MUST visit every matching object id held continuously throughout the call.

**REQ-object-source-list-lazy** (invariant): Prefix resolution and scanning MUST inspect only index/directory records without decoding object payload streams.

**REQ-object-source-enumerate** (behavior): Object-store enumeration MUST visit every held object id once, stopping immediately and returning the callback's error if the callback returns an error.

**REQ-object-source-union-format** (behavior): Constructing a multi-store union with a member of a different hash format MUST fail with format mismatch.

**REQ-object-source-union-read** (behavior): An admitted read on a union MUST be answered by the first member in union order that succeeds.

**REQ-object-source-union-error** (behavior): An admitted read on a union where every member fails MUST return cancelled if any member failed with cancellation, missing if every member failed with missing, and otherwise the first non-missing member error in union order.

**REQ-object-source-union-stream** (behavior): Once a union opens a content stream from a member, any subsequent stream read error MUST be reported directly without failing over mid-stream to another member.

**REQ-object-source-union-list** (behavior): A prefix resolution or scan on a union where all members succeed MUST yield the deduplicated union of the members' matching object ids.

**REQ-object-source-union-list-failure** (behavior): A prefix resolution or scan on a union MUST fail with the member's error if any member fails.

**REQ-object-source-verify-stream** (behavior): A content stream from a verifying source MUST fail with a corrupt-object error instead of end-of-file when the digest computed over `<kind> <size>\x00<payload>` differs from the requested id.

**REQ-object-source-verify-attack** (behavior): A content stream from a verifying source MUST fail with collision detected instead of end-of-file when `sha1` id computation detects a collision attack.

**REQ-object-source-verify-length** (behavior): Opening a content stream through a verifying source MUST fail upfront with length out of range when the declared size exceeds the FIPS 180-4 hashable bound.
