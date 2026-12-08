# Object stores and storage capabilities

An object store provides content lookup and mutation through six baseline single-method capabilities (format reporting, existence checking, object reading, prefix resolution, enumeration, and persistence, composed as a full object store) plus the optional single-method deletion capability, and persists unpersisted object subgraphs bottom-up. [Sources](source.md), [removal](removal.md), [shallow history](shallow.md), [promised objects](promised.md), [packs](packs.md), [pack writing](pack-writing.md) and [directory storage](directory.md) specify the read, maintenance, codec and layout contracts.

## Semantic state and capability interfaces

**store membership** (term): the set of object ids publicly held by an object store, excluding unpersisted in-memory objects and uncommitted quarantine staging.

**object metadata** (term): a held object's mtime age and promisor provenance, together with the store's shallow boundary and promise records.

**id collision** (term): the error kind caused by persisting an object whose id is already held by the store with a different declared kind or payload bytes.

**object storage provider** (term): an implementation of one or more of the seven single-method object-store capabilities:
- **format reporting**: returns the store's hash format;
- **existence checking**: reports whether an object id is held;
- **reading**: acquires a lazy domain object by id;
- **prefix resolution**: resolves a hexadecimal prefix to a unique held id;
- **enumeration**: visits every held object id via a caller callback;
- **persistence**: persists one or more domain objects bottom-up;
- **deletion**: removes one or more specified object ids.

**pack inventory** (term): the physical-storage inspection surface describing kept packs and loose objects, their entries, keep, promisor, and cruft marks, effective ages, and sidecar metadata (realised on disk under [directory storage](directory.md)).

**REQ-object-store-assembly** (structural): The library MUST decompose object storage into six baseline single-method capability interfaces (format reporting, existence checking, reading, prefix resolution, enumeration, and persistence, composed as a full object store) plus the optional single-method deletion capability, composable with decorators via store-unwrapping and capability-interception hooks without stripping optional capabilities from the mutable primary store, leaking read-only fallback union tiers, or requiring a filesystem directory.

**REQ-object-store-substitute** (structural): Repository assembly, persistence, transfer receipt and garbage collection MUST accept any object store satisfying the narrow capability interfaces their work requires without assuming pack files or filesystem paths.

**REQ-object-store-membership** (invariant): A store MUST report an object id as held if and only if it belongs to public store membership, excluding unpersisted in-memory objects and uncommitted quarantine staging and deduplicating physical copies.

**REQ-object-store-metadata** (invariant): A store MUST preserve object metadata and provenance across representation changes (such as loose-to-pack repacking).

## Persistence and retention coordination

**REQ-object-store-collision-no-store** (invariant): Content whose `sha1` object id computation fails with `collision detected` MUST NOT be persisted or become readable from the store.

**REQ-object-store-persist-compare** (invariant): Persisting an object whose id is already held MUST succeed when its kind and payload match the held object (or when fast-path existence checks skip byte comparison), and fail with `id collision` without overwriting the held object when verification detects differing kind or payload bytes.

**REQ-object-store-provider-staging** (structural): Quarantined batch ingestion MUST stage incoming objects in an isolated overlay (such as a temporary quarantine directory or in-memory store paired with the base store via a multi-store union) and verify complete connectivity and policy before migrating objects into the target persister, discarding uncommitted staging cleanly on failure.

**REQ-object-store-provider-switch** (invariant): Persisting objects or migrating a quarantine batch MUST publish each object's content and membership atomically (via temp-file write, `fsync` and rename on file-backed stores).

**REQ-object-store-provider-order** (invariant): Object persistence MUST persist referenced child objects before parent objects that refer to them, and complete object persistence before any reference or index update exposes the new ids.

**REQ-object-store-provider-fence** (invariant): A store coordinating concurrent updates and maintenance MUST use narrow maintenance-hold and pin fences (and on a directory store, standard Git `.lock`, `.keep`, and `gc.pid` files under [directory storage](directory.md) rather than custom lock sidecars).

**REQ-object-store-mtime-grace** (behavior): During maintenance or pruning, a store supporting age-based retention MUST track effective object and pack ages and keep marks (realised via file mtimes and `.mtimes` / `.keep` sidecars on directory stores) to protect objects written or refreshed within the grace window.

**REQ-object-store-concurrent-safety** (behavior): Concurrent additions protected by keep marks, active pins, or the age grace window during a maintenance round MUST be preserved rather than removed when superseded storage is retired.

**REQ-object-store-removal-announcement** (invariant): A maintenance round that deletes or rewrites objects MUST acquire exclusive maintenance fencing (including standard Git `gc.pid`, `.keep`, and `.lock` files on directory stores under [directory storage](directory.md)) before its first destructive retirement.

**REQ-object-store-collection** (structural): A store implementing optional deletion MUST support removing specified object ids under the [removal](removal.md) contract.

**REQ-object-store-retirement** (invariant): When retiring loose objects or old packs superseded by a repack, the store MUST write, sync and index the replacement pack before unlinking superseded files so concurrent readers never observe a gap in membership.
