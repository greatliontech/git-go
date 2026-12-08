# Shallow Object History

This specification defines how an object store represents, reads, and updates a
shallow commit boundary and `info/grafts` parent overrides. See
[store.md](store.md), [removal.md](removal.md), and
[translation.md](translation.md) for the surrounding store contracts.

## Shallow History Model

**shallow boundary** (term): the set of commit IDs recorded by an object store
whose recorded parent links are exempt from reachability closure.

**REQ-shallow-states** (invariant): An object store MUST operate as either a
complete repository with an empty shallow boundary or a shallow repository with
a non-empty set of commit IDs in its shallow boundary.

**REQ-shallow-guarantee** (behavior): A bounded shallow-boundary update MUST
transition the store's shallow boundary atomically while ensuring that every
object reachable from a boundary commit without crossing its recorded parent
links is held in the store (even when ancestors across those boundary parent
links are absent).

**REQ-shallow-closed** (invariant): Shallow-boundary commit decorators MUST
return an empty parent list when resolving parents for every commit in the
active shallow boundary while preserving the commit's raw payload bytes and
object ID, evaluating the active shallow boundary lazily during parent lookup,
and propagating the decorator across multi-hop parent commit handles.

| State | Boundary Set | Reachability Guarantee |
| :--- | :--- | :--- |
| Complete | Empty | Every object reachable from any root is present (or promised). |
| Shallow | Non-empty commit IDs | Objects reachable without crossing a boundary commit's parent links are present; parents of boundary commits are truncated during traversal. |

## Grafts Format and Parent Overlay

**REQ-shallow-grafts-format** (wire): Grafts parsing and formatting MUST accept
blank lines and `#`-prefixed comments, parse each remaining line as
`<commit-hex>` followed by zero or more space-separated `<parent-hex>` tokens
in the store's hash format while skipping malformed lines without failing,
keep the first record when a commit appears on multiple lines, and serialize
overrides in sorted commit-ID order.

**REQ-shallow-grafts-overlay** (behavior): Grafts and parent-override
decorators MUST replace the resolved parent list for any commit present in the
override map (or shallow boundary) with the overridden parent list while
preserving the commit's raw payload bytes, object ID, and non-parent metadata.

## `.git/shallow` Wire Format

**REQ-shallow-file** (wire): Shallow-file parsing and formatting MUST treat an
absent or zero-byte `shallow` file as an empty boundary, parse each line as
`<hex>\n` (or a final `<hex>` without trailing LF) for a non-null object ID in
the store's hash format, reject any blank line, wrong-length hex token, invalid
hex, or null ID as corrupt, and format validated boundary IDs in sorted
deduplicated lowercase `<hex>\n` order.

## Boundary Updates and Admission

**REQ-shallow-inputs** (behavior): Shallow-boundary input admission and updates
MUST reject any expected boundary ID, replacement boundary ID, or incoming
object in the wrong hash format as a format mismatch before checking for absent
or null boundary IDs (invalid shallow change) and before observing context
cancellation.

**REQ-shallow-change** (behavior): A shallow-boundary update MUST acquire
exclusive shallow-update serialization, hold a shared maintenance lock while
persisting any incoming objects (supplied directly or through the target
persister callback) under the union of the current and replacement shallow sets
before switching the live boundary, and atomically publish the sorted
deduplicated replacement boundary (or clear the boundary when empty; realised
via `shallow.lock`, atomic rename/unlink, and parent-directory sync on
directory stores under [directory storage](directory.md)).

**REQ-shallow-conflict** (behavior): A shallow-boundary update MUST fail as
shallow locked (without breaking an active holder's lock) if shallow-update
serialization contention exceeds the wait bound, and after acquiring
serialization abort without modifying the live boundary with a shallow conflict
error if the live boundary differs from the sorted deduplicated expected set or
with an invalid shallow change error if any replacement ID is not held in the
store as a commit object.

**REQ-shallow-cancel** (behavior): If the operation is cancelled before the
boundary switch commits, the update MUST release its shallow-update lock
cleanly, leave the live shallow boundary unchanged, and report cancellation.

**REQ-shallow-cleanup** (behavior): When a shallow-boundary update fails before
committing the boundary switch, it MUST release and clean up any staging lock
state (or report a storage failure carrying the prior cause if cleanup fails)
and report an unknown outcome if post-switch durability synchronization fails.

## Physical Verification

**REQ-shallow-verify** (behavior): Shallow verification MUST parse `shallow`
and verify that every boundary ID resolves in the store to a valid commit
object, reporting corrupt, not found, or unexpected object type on any
violation.

| Error Condition | Trigger |
| :--- | :--- |
| Shallow conflict | Live `shallow` boundary does not match the expected boundary set. |
| Invalid shallow change | Absent or null boundary ID, missing replacement object, or non-commit replacement object. |
| Shallow locked | `shallow.lock` contention exceeds the configured wait bound. |
