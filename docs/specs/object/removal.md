# Object Store Maintenance, Repack, and Removal

This specification defines reachability roots, object age tracking, maintenance
locks, pack pins, reachability closure, pack rewrite selections, and safe
object removal rounds. See [store.md](store.md), [packs.md](packs.md),
[pack-writing.md](pack-writing.md), [shallow.md](shallow.md), and
[promised.md](promised.md).

## Physical Capabilities, Roots, and Object Ages

**removal round** (term): an exclusive store maintenance execution that
computes reachability closure, writes replacement packs or loose objects, and
retires superseded packs or expired unreachable objects.

**REQ-object-removal-capabilities** (structural): Stores, maintenance hosts, and
decorators MUST expose optional maintenance, deletion, loose-object,
pin-deferral, modification-time, and physical capabilities through narrow
capability interfaces discoverable via capability unwrapping (and optional host
capabilities over a minimal pack-maintenance host) and reject maintenance or
collection operations requiring an unsupported capability as capability
unavailable.

**REQ-object-removal-roots** (behavior): Reachability root lookup, enumeration, and age
refresh ID admission MUST reject wrong-format object IDs as a format mismatch
before checking for unset or null object IDs (failing as invalid lookup
argument) and before observing context cancellation.

**REQ-object-removal-root-durable** (invariant): Explicit root sets and configured root and
shallow-boundary sources (such as reference, shallow, and promisor root sources)
supplied to a removal round MUST be evaluated during the round so every object
reachable from any live root is protected from removal.

**REQ-object-removal-age-refresh** (behavior): Object age refresh MUST advance an object's
recorded modification time to `max(now, previous_age + step)` using at least a
1-nanosecond clock step so repeated refreshes strictly advance the recorded age
even under coarse filesystem timestamps.

**REQ-object-removal-age-kept** (invariant): Kept-age calculation across a removal round
switch time MUST preserve `previous_age` for unreachable objects (advancing by
`step` if `previous_age` falls inside `(switch_time, switch_time + step)`) and
return `max(previous_age, switch_time)` for reachable objects.

## Maintenance Locks, Fencing, and Pack Pins

**REQ-object-removal-maint-hold** (structural): Maintenance lock acquisition MUST
coordinate shared holds (for concurrent graph and object writers) and exclusive
holds (for removal and repack rounds) with a non-negative wait bound, rejecting
negative wait bounds or invalid lock modes as invalid configuration, context
cancellation as cancelled, and contention past the wait bound as lock held.

**REQ-object-removal-no-nest** (structural): Maintenance lock acquisition MUST track active
holds in the operation context and reject any nested lock acquisition on the
same locker within that context as lock held instead of deadlocking.

**REQ-object-removal-maint-hold-use** (behavior): Exclusive maintenance-hold validation
MUST verify that the hold is present, belongs to the expected store owner, is
currently active, and holds exclusive mode, failing as capability unavailable
for absent, wrong-owner, released, or shared holds.

**REQ-object-removal-maint-hold-live** (invariant): When a maintenance locker's fence epoch
is invalidated (for example, when a file-backed `gc.pid` lock is superseded),
any in-flight maintenance hold from an earlier fence epoch MUST fail
exclusive-hold and graph-write-hold validation as lock held.

**REQ-object-removal-graph-hold-input** (behavior): Graph-write maintenance-hold validation
MUST accept an active shared or exclusive hold owned by the expected store
(failing as capability unavailable for absent, wrong-owner, or released holds
and as lock held if fenced).

**REQ-object-removal-gc-pid** (behavior): When configured with a cross-process maintenance fence (required on directory object stores via `gc.pid` lockfile acquisition with stale local-PID fencing and grace-window recovery under [REQ-object-directory-round-generation](directory.md)), exclusive maintenance rounds MUST acquire that fence so concurrent processes cannot run overlapping removal rounds.

**REQ-object-removal-pack-pins** (invariant): Pack-pin tracking MUST maintain
reference-counted pins by pack stem, reject empty stems as an invalid lookup
argument, and prevent removal rounds from deleting any pack stem that is
currently pinned or carries a keep mark.

## Reachability Closure and Safety Guards

**REQ-object-removal-closure** (invariant): Reachability closure computation MUST traverse
outgoing links from live roots and recent writes (stopping parent traversal at
shallow boundaries per [REQ-shallow-guarantee](shallow.md) and
[REQ-shallow-closed](shallow.md) and permitting absent targets referenced
directly by promisor objects per [REQ-promisor-walk](promised.md)) and record an
absent edge whenever any reachable non-promisor object references an absent
target so the removal round fails as removal refused.

**REQ-object-removal-precious** (invariant): When precious-objects protection
(`extensions.preciousObjects`) is enabled on the store, any removal round that
would prune, expire, evict, or delete loose or packed objects without retaining
all objects MUST fail as removal refused before deleting any artifact.

**REQ-object-removal-prior-durable** (invariant): Before retiring any source pack or loose
object, a removal round MUST ensure all replacement packs, indexes (including
reverse-index, cruft per-entry age, multi-pack-index, and bitmap metadata), and
loosened objects are durably published and synced by the host.

**REQ-object-removal-staged** (invariant): A removal round MUST ignore in-progress staging
artifacts as reachability inputs while preserving active staging artifacts
younger than the grace cutoff during stale-artifact reclamation.

**REQ-object-removal-announce** (invariant): When a removal round publishes new packs or
updates multi-pack indexes or pack advertisements, it MUST publish the new
packs and indexes before retiring superseded source packs so concurrent readers
always observe a complete object set.

## Rewrite Selections and Option Validation

**REQ-object-removal-rewrite-invalid** (behavior): Removal-round option validation MUST
reject unknown retention modes or rewrite selections, incompatible retention
and rewrite combinations (including keeping redundant forms outside retain-all
retention), a geometric split factor of `1` or less for geometric repacking,
negative bounds or negative blob-size thresholds, or a missing filter predicate
or destination for filter-out or promisor-eviction rewrites as an invalid
rewrite selection.

**REQ-object-removal-pack-options-invalid** (behavior): Removal-round option validation
MUST validate embedded pack-writer options (window size, max depth, compression
level, and worker count) and reject requesting a bitmap
index without also writing a multi-pack index as invalid pack options.

**REQ-object-removal-retain-all** (invariant): Retain-all retention mode MUST retain every
held object in the store regardless of reachability.

**REQ-object-removal-rewrite-inputs** (behavior): A removal round MUST inventory local
packs (excluding alternate object stores and respecting `.keep` marks and active
pack pins) and local loose objects as candidate inputs according to the
selected rewrite mode.

**REQ-object-removal-rewrite-output** (behavior): Each rewritten pack emitted by a removal
round MUST be durably indexed with its requested sidecar metadata (reverse-index
order and cruft per-entry ages when applicable) through the host and recorded in
the round's written-pack list.

**REQ-object-removal-rewrite-geometric** (behavior): Geometric pack splitting and geometric
repacking MUST order non-`.keep`, non-cruft packs by ascending object count,
find the split boundary where each remaining pack has at least the geometric
factor times the object count of its predecessor, and roll all packs below the
boundary into a single replacement pack.

**REQ-object-removal-rewrite-extend** (behavior): When rolling a subset of packs during a
rewrite (all-into-one, geometric, or retire-covered), any unrolled `.keep` or
pinned pack's objects MUST be excluded from duplicate emission when already
covered by a surviving pack unless copying kept objects is explicitly
requested.

**REQ-object-removal-rewrite-loose** (behavior): When rewriting loose objects into packs
(loose-into-one, all-into-one, or loose-batch), kept loose objects MUST be
packed into the replacement pack and their loose shard files retired after the
replacement pack is durably published.

**REQ-object-removal-rewrite-pack-loose** (behavior): Packing unreachable loose objects
under retain-all mode MUST pack unreachable loose objects into a new pack
without rewriting existing packs, then retire the packed loose files.

**REQ-object-removal-rewrite-loosen** (behavior): Loosening unreachable packed objects MUST
write unreachable packed objects whose effective age is newer than the loosen
cutoff as loose objects with their preserved age before their source pack is
retired.

**REQ-object-removal-cruft** (behavior): When separate cruft-pack generation or expiry into
a cruft prefix is configured, unreachable objects retained within the grace
window MUST be packed into a cruft pack recording each object's effective
modification time.

**REQ-object-removal-rewrite-keep-unreachable** (behavior): Keep-unreachable repacking
under retain-all mode MUST pack unreachable objects alongside reachable objects
into the replacement pack rather than deleting or loosening them.

**REQ-object-removal-rewrite-filter** (behavior): Filter-out repacking MUST partition
candidate objects using the supplied filter predicate into a kept main pack and
a separate filtered-out pack.

**REQ-object-removal-rewrite-evict** (behavior): Promisor-eviction repacking MUST evict
filter-excluded objects only when promisor boundary rules
([REQ-promisor-evict-boundary](promised.md)) are satisfied and rewrite surviving
packs while preserving `.promisor` sidecars
([REQ-promisor-evict-compose](promised.md)).

**REQ-object-removal-rewrite-exclusions** (invariant): Packs marked with `.keep`, listed in
explicit pack exclusions, or pinned in the pack-pin registry, as well as
objects residing only in alternates, MUST NOT be deleted or retired by a
removal round.

## Retirement Ordering, Crash Recovery, and Outcomes

**REQ-object-removal-only-rounds** (structural): Destructive retirement of superseded packs,
indexes, multi-pack indexes, bitmaps, and pruned loose objects MUST occur only
inside an exclusive removal round.

**REQ-object-removal-retire-order** (invariant): When retiring a pack stem, the host MUST
retire referring multi-pack indexes first, delist the pack index before removing
its pack payload (under [directory storage](directory.md) on file-backed stores),
and refresh any configured pack advertisement so no active index references a
removed pack.

**REQ-object-removal-removes** (behavior): A completed removal round MUST accurately report
the counts and identifiers of retained, removed, and evicted objects, written
packs, retired packs, deferred pinned packs, and loosened object IDs.

**REQ-object-removal-live-round** (behavior): Concurrent readers and shared-lock object
writers MUST remain safe while a removal round stages replacement artifacts,
aborting the round as abandoned without deleting source data if concurrent
activity invalidates round preconditions or exceeds the exclusive hold bound
before retirement.

**REQ-object-removal-crash** (invariant): If a process crashes or a round fails at any
point before source pack or loose-object retirement completes, every previously
reachable object MUST remain readable in the store on reopen.

**REQ-object-removal-outcomes** (behavior): Every removal round MUST terminate in one of
three outcomes: (1) full success returning the removal-round summary, (2)
pre-retirement refusal or abandonment (removal refused, round abandoned,
cancelled, or invalid rewrite selection) leaving all prior objects intact, or
(3) post-publication storage failure (storage failure or outcome unknown) after
replacement packs are already durable.

| Error Condition | Trigger |
| :--- | :--- |
| Invalid rewrite selection | Invalid retention mode, rewrite mode, geometric factor, filter predicate, or expiration combination. |
| Removal refused | Broken reachable link, precious-objects protection enabled, or non-promisor dependency on an evicted object. |
| Round abandoned | Concurrent modification or exclusive hold bound exceeded before retirement. |
