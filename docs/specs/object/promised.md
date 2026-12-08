# Promised Objects and Partial Clones

This specification defines how an object store represents promisor provenance,
`.promisor` sidecars, promised boundary discovery, on-demand fetching, and
promisor object eviction. See [store.md](store.md), [packs.md](packs.md), and
[removal.md](removal.md) for the surrounding store contracts.

## Partial Store Model and `.promisor` Sidecars

**promisor object** (term): an object held in the store with promisor
provenance (from a `.promisor`-marked pack or promisor persistence) whose
outgoing links to absent objects are treated as promised rather than missing.

**promised id** (term): an absent object ID directly referenced by a held
promisor object.

**REQ-promisor-states** (invariant): A promisor-capable source MUST report the
sorted deduplicated IDs of held objects with promisor provenance and the sorted
deduplicated IDs of absent objects directly referenced by held promisor
objects.

**REQ-promisor-file** (wire): `.promisor` sidecar formatting and parsing MUST
format each promisor reference record as `<hex> <refname>\n`, reject unset or
null IDs, hash format mismatches, or reference names containing `\x00`, `\r`,
or `\n` as an invalid promisor reference, and extract valid `<hex> <refname>`
lines while ignoring unparseable comment or metadata lines.

**REQ-promisor-walk** (invariant): Promised boundary discovery and history walks
MUST inspect the outgoing object links of every held promisor object without
recursing into absent targets, classifying any outgoing target not held in the
store as a promised object rather than a corrupt or missing link.

| Classification | Condition | Read Behavior |
| :--- | :--- | :--- |
| Ordinary held object | Present in non-promisor storage | Returned directly on object lookup. |
| Held promisor object | Present in a pack with a `.promisor` sidecar (or persisted with promisor provenance) | Returned directly; outgoing absent links are promised. |
| Promised object | Absent from storage, directly referenced by a held promisor object | Reports promised object (or triggers on-demand fetch when decorated). |
| Missing object | Absent from storage and not referenced by any held promisor object | Reports not found. |

## On-Demand Fetch Decorator and Promisor Persistence

**REQ-promisor-fetch** (behavior): Promisor fetch-on-miss reading, batch prefetching, and batch size resolution MUST return held objects and sizes directly and, for absent promised IDs, invoke the configured fetch or size-query callback in deduplicated batches (propagating promised object when no callback is configured or when a target remains absent after fetching).

**REQ-promisor-persist** (behavior): Promisor object persistence (via a store-agnostic provenance decorator or promisor-marked pack ingestion with a `<pack-stem>.promisor` sidecar on file-backed stores) MUST record promisor provenance for persisted objects so their outgoing absent links are recognized as promised.

## Promisor Eviction and Verification

**REQ-promisor-evict-inputs** (structural): Promisor eviction MUST validate its
target object store, reachability root sources, and eviction filter criteria
(requiring a positive maximum blob size threshold or a candidate predicate, and
rejecting a missing store, negative size threshold, or absent filter criteria
as an invalid rewrite selection) before mutating the store.

**REQ-promisor-evict-boundary** (invariant): Promisor eviction MUST compute
reachability closure from the supplied root sources and evict only unreachable
promisor-backed objects matching the configured maximum blob size threshold or
candidate predicate while retaining all reachable objects and non-promisor
objects.

**REQ-promisor-evict-compose** (behavior): Promisor eviction MUST rewrite affected
promisor packs (or delete promisor packs whose entries are all evicted) while
preserving `.promisor` sidecar provenance on surviving promisor packs and
removing any duplicate loose copies of evicted objects.

**REQ-promisor-verify** (invariant): Store connectivity and physical verification
MUST treat absent targets directly referenced by held promisor objects as valid
promised boundaries rather than broken links, while still reporting not found
for absent targets referenced by non-promisor objects.

| Error Condition | Trigger |
| :--- | :--- |
| Promised object | Lookup targets a known promised object that is not held locally. |
| Invalid promisor reference | `.promisor` entry has an unset or null ID, wrong hash format, or control bytes in its reference name. |
