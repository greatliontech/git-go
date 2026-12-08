# Programmatic capabilities and compatibility

git-go is a Go library of Git capabilities. Its public API is independent
of go-git's API and of Git's command-line syntax. Git's object and wire
encodings remain interoperability contracts. Git-compatible policy and
configuration translation are compositions over programmatic capabilities,
not the definition of every caller's behavior. [Operations](operations.md)
governs effects and ownership; [conformance](conformance.md) governs
evidence.

## Responsibilities

**programmatic capability** (term): a publicly usable operation or value
whose meaning is expressed without serializing the caller's intent into
a Git command, revision expression, pathspec or refspec grammar.
Names, paths, content and a deliberately selected pattern language remain
data, not command syntax the caller must manufacture.

**compatibility profile** (term): an explicitly selected interpretation
of Git behavior, identified by Git version and the relevant build,
platform, locale and provider semantics. It specifies admission, policy,
ordering, results and observable effects, including defined quirks of that
profile. It does not prescribe Git's implementation or undefined behavior.

**provider** (term): a caller-supplied implementation of a capability,
such as matching, encoding conversion, storage, transport or signing,
governed by that capability's semantic and lifecycle contract.

**capability unavailable** (term): the error kind caused by an explicitly
requested capability or compatibility profile needing a provider that was
not supplied or cannot provide its declared semantics, carrying the
capability, requested semantics and available provider identities.

**callback failed** (term): the error kind caused by a supplied function
reporting failure where its consumer defines no more specific callback
error kind, carrying the callback role, subject and original cause.

**REQ-architecture-responsibilities** (structural): The library MUST separate
responsibilities across five composable tiers:
1. **Standalone non-Git primitives (`lib/*`)**: general-purpose binary varint,
   bounded zlib and idle-deadline stream framing, EWAH bitmaps, atomic
   filesystem/lockfile/confined file-tree primitives, base85, quoting,
   whitespace rules, plain-value optional/tri-state option primitives, and
   diagnostic severity catalogs with zero Git domain, store, or policy
   dependencies.
2. **Pure core domains, engines, symmetric protocols, helper IPC, and repository
   assembly**: matching contracts and opt-in engines (`pattern`,
   `pattern/wildmatch`, `regex`, `regex/stdlib`), immutable content-addressed
   objects (blobs, trees, commits, and tags) and typed references (direct and
   symbolic) with fail-fast structural framing and synchronous identity
   (format, kind, and identifier), copy-on-write graph modifiers, narrow
   single-method store capability interfaces (format reporting, existence
   checking, reading, prefix resolution, scanning, persistence, deletion, and
   transactional updates), standalone stream and wire codecs (loose objects,
   binary deltas, packs, pack/multi-pack indexes, reftable, `DIRC` index,
   commit-graph, reachability bitmaps, LFS pointers, `SSHSIG` envelopes,
   pkt-line, credential IPC, filter-server IPC, custom LFS transfer-agent IPC,
   remote-helper IPC, bundle, fast-import, and archives), store-free and
   narrow-capability domain engines (`revision`, `diff`, `merge`, `worktree`,
   symmetric client+server `transport` and `lfs` protocols), and `repository`
   relational assembly (unheld-target, checked-out-branch, and
   reachability-root queries) — with zero ambient state, zero implicit
   native-Git policy defaults, and zero dependencies on concrete storage
   realizations, `.git` directory layout, `.gitconfig` files, or host ambience.
3. **Single-mechanism storage bricks and `.git` directory layout (`stores/*`,
   `gitdir`)**: orthogonal domain-store and workspace implementations
   (`stores/{object,reference,index,lfs,worktree}/*`) using standard Git wire
   formats and lockfiles, and top-level `gitdir` owning on-disk `.git` layout
   resolution, upward discovery, opening, initialization, and linked-worktree
   registration returning an assembled `repository` — enforcing physical `.git`
   directory layout invariants (`<commondir>/config` `[core]`/`[extensions]`
   format header via a narrow dependency on pure `config` wire decoding,
   non-ref `.git` metadata file exclusion, and `<worktreeGitDir>` vs.
   `<commonDir>` per-worktree ref routing, while keeping every `stores/*` brick
   free of `config/*`) and keeping all native-Git policy, file-rule,
   configuration-preference, and host inputs explicitly opt-in.
4. **Opt-in native-Git compatibility, policies, syntax, file rules, host
   ambience, and porcelain (`config/*`, `policy/*`, `syntax/*`, `rules/*`,
   `host`, `porcelain/*`)**: `.gitconfig` file persistence, includes, URL
   matching, and per-domain configuration-view translators (`config/*`),
   admission and `fsck` catalogs (`policy/*`), CLI expression grammars
   (`syntax/*`), `.gitattributes`/`.gitignore`/`.gitmodules`/`.mailmap`
   file-rule engines (`rules/*`), ambient OS environment/path/subprocess
   boundaries (`host`), and multi-subsystem workflows (`porcelain/*`, including
   `porcelain/clone` and `porcelain/remotesync`) — keeping `policy/*`,
   `syntax/*`, and `rules/*` free of `gitdir`, `host`, and `config/*`
   dependencies (except `.gitmodules` pure INI parsing in `rules/submodule`).
5. **Module-root repository-acquisition and replication facade (`package git`)**:
   top-level convenience entry points exclusively for acquiring, initializing,
   cloning, and replicating repositories (open, discover, initialize, clone,
   clone-into, and copy) over hermetic pure-Go defaults with explicit host and
   configuration opt-in, zero type-alias re-exports, and zero post-open
   porcelain sprawl.

**REQ-architecture-root-facade** (structural, refines REQ-architecture-responsibilities):
The module root (`package git`) MUST expose only the closed repository-acquisition
and replication operations (open, discover, initialize, clone, clone-into, and
copy) and their dedicated option and result types, defining zero type-alias
re-exports of subpackage types and reading no ambient configuration files,
environment variables, or external helper programs under
REQ-architecture-no-implicit-bundle unless explicitly supplied by the caller.

**REQ-architecture-completion-cores** (structural): Where a domain object or store
combines synchronous identity (format, kind, and identifier) with deferred payload
inspection and navigable graph links, the library MUST provide unified lazy
object constructors and reader-binding helpers so storage backends can supply
only their native byte-stream, indexed-lookup, or persistence capabilities
without reimplementing object framing, parsing, or lazy relationship wiring.

**REQ-architecture-high-level** (structural): A programmatic composition MUST NOT
require command parsing, ambient discovery, a Git-compatible policy, or a
monolithic repository or worktree structure beyond the narrowest capability
contracts (such as store-free domain objects, single-method object and reference
capabilities, or a workspace abstraction) that its selected work uses.

**REQ-architecture-dependency-direction** (structural, refines REQ-architecture-responsibilities):
Package dependencies across production and test files MUST obey the strict
five-tier direction without upward, cross-brick, or ambient edges:
- `lib/*` stays free of all Git domain, codec, storage, configuration, policy,
  rule, host, porcelain, and module-root packages;
- pure core domains, codecs, protocols, and repository assembly stay free of
  host OS/filesystem packages (`os`, `os/exec`, `path/filepath`, `syscall`,
  outside native-Git CLI oracle harnesses and `GODEBUG` runtime-mode
  self-reexec tests), `lib` filesystem/lockfile primitives, concrete `stores/*`
  and `gitdir` realizations, `config/*`, `policy/*`, `syntax/*`, `rules/*`,
  `host`, `porcelain/*`, and the module root (with `pattern` carrying zero
  intra-module dependencies and `regex` depending at most on plain-value option
  primitives);
- `stores/*` bricks stay free of sibling store bricks (except brick test suites
  using their own domain's `stores/*/mem` reference model), `gitdir`,
  `config/*`, `policy/*`, `syntax/*`, `rules/*`, `host`, `porcelain/*`, and
  the module root, `gitdir` stays free of `policy/*`, `syntax/*`, `rules/*`,
  `host`, `porcelain/*`, the module root, and `config/*` beyond pure `config`
  format-header decoding, and both `stores/*` and `gitdir` route
  operating-system file opens, creates, reads, writes, atomic renames,
  hardlinks, permission and timestamp updates, descriptor synchronization,
  file-identity inspection, and advisory locking through the confined `lib/*`
  filesystem, lockfile, and file-tree primitives;
- pure `config` stays free of domain, storage, host, and module-root packages
  beyond narrow `pattern`, `regex`, and `transport/urlpolicy` contracts,
  `policy/*`, `syntax/*`, and `rules/*` stay free of `gitdir`, `host`,
  `porcelain/*`, the module root, and `config/*` (except `.gitmodules` pure
  `config` decoding in `rules/submodule`), and `config/*` routes
  operating-system file opens, creates, reads, writes, atomic renames,
  hardlinks, permission and timestamp updates, descriptor synchronization,
  file-identity inspection, and advisory locking through `lib/*` primitives
  while confining ambient process environment inspection and external program
  execution to `host`;
- no subpackage in any lower tier imports the module-root `package git`, and
  module-root production code stays free of `host` while module-root consumer
  integration tests may compose `host` and `config/*`.

**REQ-architecture-codecs** (structural, refines REQ-architecture-responsibilities): Stream and
wire codecs (including pack streams, pkt-line and sideband framing, bundle
headers, fast-import/fast-export records and archive streams) MUST be directly
callable over byte streams and domain capabilities without requiring an open
repository or concrete storage backend.

**REQ-architecture-direct** (structural): Every semantic input accepted through
a Git text adapter MUST also be directly constructible as typed programmatic values or
supplied behavior, with equal expressive power over admitted operations.

**REQ-architecture-parser-optional** (structural): Parsing MUST be an optional
entrance to that model, not its only
constructor. This includes nested selections, mappings, predicates,
instructions, ordering choices and configuration keys.

**REQ-architecture-data-results** (structural): Every actionable result and
failure MUST be available as structured data without parsing text
output.

**REQ-architecture-adapter-provenance** (structural): Text adapters MUST preserve
the data and provenance needed by
their profile, including distinctions an abbreviated spelling omits.

**REQ-architecture-compose** (structural): A caller MUST be able to assemble and
invoke the public capabilities needed for Git's defined operations,
including explicit plumbing and diagnostic modes, without private
internals, bypassing storage coordination, or reimplementing the
library's storage, publication or protocol mechanisms. Shipping a Git
executable or preserving go-git source compatibility is not required.

**REQ-architecture-policy** (structural): A policy choice MUST be separate from
the capability that enforces its decision.

**REQ-architecture-policy-selection** (structural): The feature specifications'
default policies and supplied Git-compatible policies MUST remain
available as explicit selections.

**REQ-architecture-policy-guarantee** (invariant): A replacement policy MUST preserve
the chosen operation's stated effects, ownership and guarantee rather
than silently weaken them.

**REQ-architecture-substitution** (structural): A consumer of a provider MUST
accept any implementation satisfying the selected capability contract,
without requiring a library-owned concrete value, registration, text
serialization, directory layout or undeclared extension.

**REQ-architecture-capability-discovery** (structural): Optional capabilities MUST
be discoverable before an operation relies on them.

**REQ-architecture-provider-delivery** (structural): A provider contract or a
Git-compatible dialect specification MUST NOT by itself require shipping
that provider. Fixed-byte and Go-regexp matching are supplied; POSIX,
PCRE2 and additional character encodings may be supplied externally.
Existing explicit delivery requirements for other components remain in
force. Dependencies of external providers are the caller's choice, not
dependencies imposed on the core library.

**REQ-architecture-provider-selection** (behavior): Provider selection MUST be
explicit, local to the supplied values and propagated through composed
operations.

**REQ-architecture-provider-missing** (behavior): A missing or semantically
unsuitable provider MUST fail as
capability unavailable before the affected operation's first change,
not substitute another dialect or treat the request as a negative
answer.

**REQ-architecture-provider-preflight** (behavior): Required providers
determinable from inputs MUST be checked
before dependency access; dynamically discovered needs retain the
composition's partial-result guarantee.

## Defaults and exact compatibility

**REQ-architecture-default-contract** (invariant): Selecting compatibility MUST
NOT silently change an existing value's semantics or weaken a default
operation's guarantees.

**REQ-architecture-plain-options** (structural): Option structures across the
library MUST represent boolean toggles, tri-state overrides, numeric or string
bounds, and nested option values as plain, value-copied, comparable fields
(scalars, plain value structures, zero-unset enums, or immutable `lib/opt` value
wrappers where an explicit false, zero, or empty override is distinct from
unset) without scalar or value-structure pointer fields, paired
presence/explicit/disable input-override boolean fields, or hidden native-Git
policy defaults, paired with explicit default-options constructors where
standard presets are supplied.

**REQ-architecture-no-implicit-bundle** (structural): Repository and store
opening or assembly MUST compose only the validators, file-rule engines,
configuration translators, and host inputs explicitly supplied by the caller
rather than bundling native-Git policy rules, `.gitconfig` loading, and ambient
host state behind a single preset.

**REQ-architecture-compatible-operation** (structural): Where a default operation
excludes an observable
Git behavior, compatibility MUST use an explicitly distinct operation,
policy or composition over sufficient lower-level capabilities, with its
own stated guarantee and structured effect report.

**REQ-architecture-profile-sufficiency** (structural): Public capabilities MUST
permit a caller to reproduce the defined observable behavior of the
pinned Git profile, including its explicit permissive modes and quirks,
when the required providers and platform capabilities are supplied.

**REQ-architecture-no-foreclosure** (invariant): A stricter default, a different
ordering or a discarded field MUST NOT
be the only available behavior.

**REQ-architecture-native-fault** (behavior): Adapters encountering native crashes,
undefined arithmetic or memory-unsafe behavior MUST return structured
failures without performing such execution rather than reproduce it.

**REQ-architecture-profile-declaration** (behavior): A compatibility composition
MUST identify its profile and the required provider semantics.

**REQ-architecture-profile-result** (behavior): Success and partial results MUST
retain the selected profile and actual effects.

**REQ-architecture-profile-evidence** (behavior): Exact conformance MUST compare
effects as well as returned values where Git makes them observable.

**REQ-architecture-divergence-route** (structural): Each documented default
divergence MUST have a public compatibility route or fall within the
excluded native-fault behavior above. A difference in default policy is
not permission to omit the capability.

**REQ-architecture-route-gap** (structural): A missing route MUST be tracked
as a contract gap rather than relabeled a supported divergence.

## Supplied behavior

**REQ-architecture-callback-contract** (structural): Each callback boundary MUST
state its input and output meanings, ownership and retention, invocation
order and concurrency, error propagation, cancellation, locks held and
permitted re-entry.

**REQ-architecture-callback-default** (behavior): Unless specialized, callback
invocation MUST be synchronous and serial within one operation, with
arguments borrowed for the call, copying required for retention and
failures preserving their original cause; independent operations can
invoke the same callback concurrently.

**REQ-architecture-callback-reentry** (structural): A callback MUST NOT
synchronously request a write requiring a lock held by its invoking
operation; reads remain permitted unless its boundary specifies otherwise.

**REQ-architecture-callback-join** (invariant): The library MUST NOT detach
callback execution. Caller-created activity remains caller-owned.

**REQ-architecture-callback-effects** (invariant): An operation's rollback or
read-only claim MUST cover its own actions and granted mutation
capabilities, not promise to undo arbitrary effects of caller code.

**REQ-architecture-callback-validation** (behavior): Callback results MUST be
validated for the receiving capability's
structural conditions without imposing an unrelated built-in policy.

## Construction and substitution evidence

**REQ-architecture-construction-evidence** (behavior): Conformance tests MUST
exercise direct construction and text-adapter construction of equivalent
semantic inputs, comparing their selected behavior without using text
round trips as the direct constructor. Syntax-only provenance may differ.

**REQ-architecture-substitution-evidence** (behavior): Each public provider seam
MUST be exercised by an implementation outside its owning package using
only the public contract, including failure, cancellation and lifecycle
cases applicable to that seam.

**REQ-architecture-provider-evidence** (behavior): Tests MUST distinguish missing
capability
from a valid negative answer and demonstrate that a composition forwards
the selected provider rather than silently using a built-in.
