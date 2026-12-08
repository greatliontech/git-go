# Operations

This document defines the calling, cancellation, resource-lifetime, immutability,
and error-handling conventions shared across the library.

## Explicit inputs and isolation

**REQ-operations-no-implicit** (invariant): Library operations MUST take all repository
handles, configuration options, environment callbacks, clocks, and cancellation
signals as explicit parameters or option values, never reading ambient process
working directories, environment variables, user configuration files, or global
mutable state unless invoked through an explicit host environment adapter.

**REQ-operations-nothing-outlives** (invariant): An operation that returns MUST NOT
leave background workers, open file descriptors, or unreleased locks outliving
the call unless ownership of an explicit closer, lock handle, staging file
handle, or confined tree handle is returned to the caller, nor retain owned file
descriptors, memory mappings, retired child handles, or nested directory handles
past an owning handle's close (reporting a closed-resource error on subsequent
calls to closed stateful handles and permitting immediate removal of any
underlying directory tree).

**REQ-operations-immutable** (invariant): Domain value types (object identifiers,
headers, person identities, and object, blob, tree, tree-entry, commit, and tag
views) and errors returned by library operations MUST treat caller-supplied and
returned byte buffers as immutable, defensively copying buffers at construction
or return boundaries so caller mutation cannot corrupt library state.

**REQ-operations-program-output** (invariant): Serialized wire bytes, pack streams,
index files, and formatted payloads produced by library codecs MUST be
deterministic functions of their inputs, never depending on hash-map iteration
order.

## Mutation guarantees and outcomes

**REQ-operations-guarantee-named** (structural): Every mutating operation specification
MUST state whether its observable state transition is:
1. **Atomic**: readers observe either the complete state before the call or the
   complete state after the call (for example, single-file publication by
   rename).
2. **Multi-step**: the operation advances through a sequence of individually
   atomic phases (for example, writing pack files before updating `info/packs`
   or pruning superseded packs), leaving a valid state after each phase.
3. **Best-effort**: the operation reports partial progress alongside any error.

**REQ-operations-ends** (behavior): Every operation MUST terminate with either success
and its documented result or a failure matching its documented error category.

**REQ-operations-record** (behavior): Operations that return structured outcome summaries
or diagnostic reports MUST populate all entries completed before termination,
including when failing during a multi-step or best-effort phase.

## Cancellation and concurrency

**REQ-operations-cancel-before** (behavior): When a cancellation signal is observed
before a mutating operation reaches its atomic publication step (such as
renaming or linking a staged file into place), the operation MUST abort, clean
up any temporary or lock files it created, leave the target state unchanged, and
report the standard cancellation or deadline-exceeded error.

**REQ-operations-cancel-after** (behavior): Once an atomic publication step (renaming
or linking a staged file into place) has completed, the operation MUST finish
its required post-publication durability sync on the containing directory and
report success (or an outcome-unknown error if the durability sync fails) even
if cancellation is signalled after publication.

**REQ-operations-cross-process** (behavior): Concurrent readers and writers
targeting the same on-disk resource MUST coordinate without assuming
single-process exclusivity: writers synchronize through explicit lockfiles
(`.lock`, `<stem>~<pid>.lock`, or `gc.pid`) or atomic create-only publication,
readers open live repository files with delete-sharing enabled so concurrent
rename replacement and unlinking succeed, and artifact removal verifies file
identity and clears read-only attributes where required by the host filesystem.
