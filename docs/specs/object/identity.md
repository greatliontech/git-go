# Object identity

An object id names a git object by a digest of its content under one of two digest algorithms. This document defines hash formats, object kinds, object ids, text and binary forms, total ordering, and object id computation.

## Terminology

**hash format** (term): one of the two digest algorithms (`sha1` or `sha256`) used to name git objects, with an unset default value that names no format.

**digest** (term): the fixed-length byte string a hash format produces for an input.

**object id** (term): either a hash format paired with a digest of that format (including its all-zero null id), or the unset id.

**unset id** (term): the uninitialized default value of the object id type, naming no object and belonging to no hash format.

**null id** (term): a digest-length run of zero bytes (`0` pairs in text) within a specific hash format, reporting as set and null.

**absent id** (term): either the unset id or the null id of the applicable hash format where an id slot omits a target.

**object kind** (term, also **object type**): one of the four logical kinds of object: `blob`, `tree`, `commit` and `tag`.

**invalid object kind** (term): the error kind caused by a programmatic numeric kind outside the four logical object kinds.

**invalid id** (term): the error kind reported when text or bytes cannot be parsed or decoded as an object id under the given hash format.

**format mismatch** (term): the error kind reported when an object id of one hash format is used where only another is accepted.

**collision detected** (term): the error kind reported when a `sha1` digest computation detects a collision attack in its input.

**declared length** (term): the content length stated ahead of an object id computation.

**length out of range** (term): the error kind reported when a declared length cannot be hashed under FIPS 180-4.

**length mismatch** (term): the error kind reported when content ends before its declared length.

## Hash formats and kinds

**REQ-object-id-formats** (wire): There MUST be exactly two hash formats, `sha1` (20-byte digest) and `sha256` (32-byte digest), named by those lowercase strings (`extensions.objectFormat`).

**REQ-kind-values** (wire): Logical object kinds MUST use the numeric identifiers commit = 1, tree = 2, blob = 3 and tag = 4, treating every other value (including zero and pack-delta codes) as invalid; their textual rendering is the lowercase Git spelling for valid kinds and `unknown` otherwise.

**REQ-kind-admission** (behavior): Lazy raw-object construction, object identity computation and typed reader acquisition MUST reject an invalid object kind with the invalid object kind error and no result before dependency access, content consumption or cancellation handling.

**REQ-kind-zero** (invariant): The uninitialized default value of the object kind type MUST retain an invalid zero kind rather than describe an empty blob, remaining safe to inspect but failing generic interpretation as invalid object kind.

## Object id value, text, binary, and order

**REQ-object-id-value** (invariant): Every object id MUST be either the unset id or a supported hash format paired with a digest of that format's exact length.

**REQ-object-id-equality** (invariant): Two object ids MUST be equal under the language equality operator (and usable as map keys) exactly when both are the unset id or both share the same hash format and digest.

**REQ-object-id-unset-null** (invariant): Object id state classification MUST report the unset id as unset, non-null and without a hash format, while reporting an all-zero digest with a format as set and null.

**REQ-object-id-zero-value** (invariant): The uninitialized default value of the id type MUST be the unset id.

**REQ-object-id-parse** (behavior): Parsing text into an object id MUST take an explicit hash format and succeed exactly when the text consists of that format's exact count of case-insensitive hexadecimal characters, preserving the format for non-zero and null digests.

**REQ-object-id-decode** (behavior): Decoding bytes into an object id MUST take an explicit hash format and succeed when given that format's exact byte count, copying the bytes and preserving the format for non-zero and null digests.

**REQ-object-id-invalid** (behavior): Parsing or decoding input with an unset or unsupported hash format, wrong length, non-hexadecimal characters or surrounding whitespace MUST fail with the invalid id error.

**REQ-object-id-accessors** (behavior): Reading hexadecimal text or digest bytes of an object id MUST return lowercase hexadecimal text and an owned digest copy when set, and an empty string and absent byte buffer on the unset id.

**REQ-object-id-order** (invariant): Object ids MUST be totally ordered with the unset id first, then every `sha1` id before every `sha256` id, and within a format by unsigned byte-by-byte digest comparison.

**REQ-object-id-format-mismatch** (behavior): An operation on a repository or object source given a set object id of an unsupported hash format MUST fail with the format mismatch error, distinct from missing and invalid-argument errors.

**REQ-object-id-absent-lookup** (behavior): An operation looking up a stored object by id given the unset id or a formatted null id MUST reject it as an invalid lookup argument before storage access, distinct from missing and format mismatch.

## Computing an id

**REQ-hash-object-id** (wire): The object id under a hash format MUST be that format's digest of: `<object-type> <decimal-byte-length>\x00<content>`.

**REQ-hash-length** (behavior): Computing an object id MUST admit any nonnegative declared length whose total framed byte count (`<type> <length>\x00` plus content) is less than 2^61 (the FIPS 180-4 limit).

**REQ-hash-length-limit** (behavior): Computing an object id for a negative declared length or one where total framed bytes reach 2^61 or more MUST fail with length out of range before reading content.

**REQ-hash-length-mismatch** (behavior): Computing an object id from content that ends before an admitted declared length MUST fail with length mismatch and yield no id.

**REQ-hash-length-exact** (behavior): Computing an object id for an admitted declared length MUST NOT read more content bytes than that length.

**REQ-hash-content-failure** (behavior): Computing an object id from content whose reader fails MUST return that read failure, never length mismatch, and yield no id.

**REQ-hash-sha256** (wire): A `sha256` digest MUST be the FIPS 180-4 SHA-256 value of its input.

**REQ-hash-sha1-value** (wire): A `sha1` digest of an input with no collision attack detected MUST be the FIPS 180-4 SHA-1 value of that input.

**REQ-hash-sha1-detection** (behavior): `sha1` object id computation MUST detect collision attacks on the exact inputs flagged by the SHA-1DC reference detector (32 disturbance vectors, unavoidable-bit-condition filtering on, reduced-round detection off).

**REQ-hash-collision-fails** (behavior): On detecting a `sha1` collision attack, id computation MUST fail with the collision detected error and yield no id.

**REQ-hash-collision-value** (behavior): The collision detected error MUST carry the input's FIPS 180-4 SHA-1 value.
