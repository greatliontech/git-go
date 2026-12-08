# A repository

A repository (`repository`, `1 Repository : 0..N Worktrees`) assembles an
[object store](../object/store.md) and a [reference store](../references/store.md)
with optional worktree capabilities (main worktree and linked worktree
sessions). It has a hash format but needs no current branch, `HEAD`, file
layout, network transport, submodule rules, or persisted configuration merely
to exist; bare and server-side repositories have zero worktrees or attach a
filesystem-free tree-backed workspace worktree. Opening a `.git` directory
(`gitdir`) wires optional caller-supplied object-admission persistence
decorators, reference-format updater decorators, and composable object-reader
decorators (parent-override overlays for `.git/shallow`, `.git/info/grafts`
and `commit-graph`, replacement readers for `refs/replace/*`, and promisor
readers for partial clones); directly assembling coherent parts is another
entrance with zero disk paths or `.git` layout requirements, while `.gitconfig`
file persistence (`config/file`) and `.gitmodules` rules (`rules/submodule`)
compose in Tier 3 outside `repository`.
This document defines the parts, what `repository` enforces across them that
no single part enforces alone — checking that a new reference target is held
and durable, deciding whether to record reflog history, keeping a worktree's
checked-out branch from moving under it, and supplying the reachability roots
a removal round walks — and how directory-backed creation, opening, and
populated creation (`porcelain/clone`) compose around it.
[Host environment, trust, and external program execution](host.md)
says what host-environment translators may read of a machine;
[directory](directory.md) specifies `gitdir`'s on-disk `.git` layout; worktrees
are specified in [worktrees](../worktree/worktree.md).

The contract has the four parts of the store specifications: what
success means; the errors an operation can end in, each allowed only
when its cause is present; when success is owed; and the errors owed
ahead of the others.

## Terminology

**repository** (term): an assembled repository (`1 Repository : 0..N Worktrees`)
combining an object store and a reference store under one hash format,
with optional main and linked worktree session lookup and a hash-translation
mapping table when hash translation (`object/translate`) is enabled, without
importing `config/*`, `rules/*`, or `transport` or requiring an on-disk `.git`
directory.

**repository part** (term): one of a repository's object store,
reference store, optional worktree registry, and, where present,
hash-translation mapping table.

**worktree registry** (term): the optional repository capability that
enumerates the main and linked worktrees attached to a repository, each as an
independent session with its own reference view and worktree state; a bare or
store-only repository may have zero worktrees.

**repository batch** (term): a batch of reference updates applied through
the repository's reference updater, validated by the repository's
reference validator, target-existence check, and
checked-out-branch guard before the underlying reference store commits it.

**repository history operation** (term): a reflog history operation
applied through the repository with its target, validator and worktree checks.

**history policy** (term): a typed rule supplied to the repository that
determines, for a reference name, whether an update applied to it records a
reflog entry; an individual update may also require a reflog entry regardless
of the default policy.

**checked out** (term): said of a branch in a worktree when the
worktree's `HEAD` names it, directly or through symbolic references,
whether or not the branch exists, or when an in-progress worktree operation,
as defined in [worktrees](../worktree/worktree.md), detached `HEAD` from it
and has neither concluded nor been abandoned, or lists it among the branches
it will move.

**own update** (term): an update requested by an operation on a worktree
session that moves that worktree's `HEAD`, or the branch it names,
as the worktree specification defines such operations (such as checkout,
commit, or reset).

**own rename** (term): a branch rename requested through its checked-out
worktree session, updating that worktree's `HEAD` target together with the
branch name under own-update authority.

**checked-out branch** (term): the error kind whose cause is that an
update of a repository batch would change the value, the name or the
existence of a branch checked out in a worktree, or that worktree's
`HEAD`, or a symbolic reference between the two, while the update is
neither an own update of that worktree nor carries the caller's
override; or that an update, or the adding of a worktree, would make a
worktree's `HEAD` name a branch checked out in another worktree without
the caller's override.

**unheld target** (term): the error kind whose cause is that an update
of a repository batch sets an object id under which the repository's
object store (including any configured alternates) holds no object.

**inconsistent parts** (term): the error kind whose cause is that the
parts given to assemble or open a repository disagree on hash format, or
a part records a hash format the others do not, or an assembly omits the
worktree registry needed to represent worktrees declared by its storage.

**create a repository** (term): the directory initialization operation
(`gitdir`) that initializes a new directory-backed repository's object and
reference stores (and optional configuration and worktree layout) at a target
location and returns an assembled repository.

**empty creation** (term): repository initialization without an initial
population step, leaving only explicitly adopted objects held, the supplied
initial reference and configuration values, and no populated worktree checkout.
Omitting those values in direct store assembly creates no `HEAD`, branch or
configuration state.

**creation destination** (term): the target confined directory tree
(`lib/filetree`) or path where directory repository initialization (`gitdir`)
creates and initializes the repository's parts.

**missing repository context** (term): the error kind caused by an
operation needing a current reference or worktree session context that neither
its explicit inputs nor the assembled repository parts supply, carrying the
missing context and the operation. An absent ordinary requested reference
retains the reference lookup error instead.

**populated creation** (term): repository initialization composed with an
initial population step (such as `porcelain/clone` composing directory
initialization, `transport` fetch into the object store, mapped reference
updates, configuration edits, and optional `worktree` checkout).

**repository exists** (term): the error kind whose cause is that
creating a repository was asked of parts of which any is not in its
empty state, holding a reference, an object or a registered worktree, or at a
directory location that already holds a recognisable repository.

**no repository** (term): the error kind whose cause is that opening a
directory location found no recognisable repository under its recognition
contract, or that repository discovery found none within its bounds.

**open a repository** (term): the directory opening operation (`gitdir`) that
resolves a directory location or resolved directory layout into object-store,
reference-store, and optional index-store parts and assembles them into a
repository under this contract. Direct programmatic assembly instead accepts
object-store and reference-store parts the caller already supplies, with no
directory discovery or recognition test.

## The parts

**REQ-repository-parts** (structural): A repository MUST consist of an
object store and a reference store, each meeting its own specification,
and a hash-translation mapping table meeting the translation specification
(`object/translate`) exactly when hash translation is enabled, with optional
main/linked worktree session and alternate object capabilities governed by
their contracts and permitted to be absent or empty on a store-only or bare
repository, while keeping Tier 1 `repository` free of `config/*` and
`rules/submodule` dependencies.

**REQ-repository-assemble** (behavior): Direct assembly MUST yield a repository
from coherent supplied parts without checking for `HEAD`, reading
configuration, choosing a branch, recognising a directory or writing state.

**REQ-repository-context** (behavior): An operation whose contract selects an
implicit current reference or worktree session through repository composition
MUST report missing repository context when that context is absent, without
inventing `HEAD` or treating the repository itself as nonexistent.

**REQ-repository-optional-parts** (behavior): An operation requiring an absent
worktree registry or worktree session capability MUST report capability
unavailable before its first change, rather than create a substitute part or
read ambient state; operations supplied all their resolved typed inputs need
no worktree registry merely to run.

**REQ-repository-registry-authority** (invariant): An assembly without a
worktree registry MUST have no worktrees in its managed reachability-root and
checked-out-branch domain, with omission refused as inconsistent parts
when the supplied storage declares associated worktrees.

**REQ-repository-assembly-lifetime** (behavior): Assembly MUST validate the
hash-format consistency of its assembled parts, refusing as inconsistent parts
any object store, reference store or hash-translation mapping table whose
declared hash format disagrees with the repository's hash format.

**REQ-repository-parts-only** (structural): The library MUST NOT require of a
repository part more than that part's specification states.

**REQ-repository-admission** (structural): The repository's object store MUST
expose object persistence and pack ingestion decorated by an object validator
(such as `policy/objpolicy` admission validation) when admission validation is
configured.

**REQ-repository-admission-default** (structural): Ordinary repository
compositions MUST wire object-validator and reference-validator admission
decorators when configured by caller options or compatibility settings, without
stripping optional store capabilities (Design Law 5).

**REQ-repository-admission-translation** (invariant): A translated object store
view (`object/translate`) MUST retain translation's requirements
and report unconvertible raw content through its existing errors rather than
blocking access to the native store.

**REQ-repository-durability-translation** (behavior, refines REQ-config-core):
Like-git configuration translation MUST translate `core.fsync`,
`core.fsyncMethod` and `core.fsyncObjectFiles` into typed durability options
supplied to repository object and reference store bricks.

**REQ-repository-one-format** (invariant): Every object id a repository part
holds, other than the cross-hash pairs a hash-translation mapping table records,
MUST be of the repository's hash format, which is its object store's declared
hash format.

**REQ-repository-view** (invariant): A repository MUST present the
repository's shared reference view (with main `HEAD` when present, which is
the main worktree's view where a main worktree exists), and one per-worktree
reference view per linked worktree, each linked view
routing per-worktree names to that worktree's reference store and shared names
to the repository's common reference store, as [references](../references/store.md)
specify.

**REQ-repository-reads** (behavior): A read of a repository part through a
repository MUST delegate directly to that part's capability interfaces
(object reading, existence checking, prefix resolution, enumeration, and
reference store capabilities), adding only the explicitly wired decorators
(shallow, replacement, and promisor).

**REQ-repository-writes-through** (structural): Repository reference and object
mutations MUST flow through the repository's decorated object persistence and
reference updater seams so configured object-validator, reference-validator,
target-existence and checked-out-branch checks are enforced consistently.

> Reads go through the parts and their composable object-reader decorators;
> writes go through persistence and updater decorators so that object/reference
> validation, target-existence checks, and the checked-out-branch rule cannot
> be skipped by accident.
> Native Git's in-memory repository handle fuses an object store, reference
> stores per worktree, configuration, and zero or more worktrees; here Tier 1
> `repository` holds only the object store, reference store, and optional worktree registry
> (plus a hash-translation mapping table when enabled), while `.gitconfig` files live in
> Tier 3 `config/file`.

## Changing references

**reference publication admission** (term): an optional caller-supplied
reference-validator hook invoked on a proposed reference or reflog mutation
before the underlying reference updater applies the batch, inspecting the
caller execution context (including cancellation) and proposed updates and
returning approval or rejection without bypassing intrinsic target-existence,
checked-out-branch or reference-store checks.

**reference publication denied** (term): the error kind caused by a
reference-validator hook rejecting a proposed repository reference or reflog
update, carrying the operation, affected reference names and validator reason.

**REQ-repository-publication-admission** (structural): Repository assembly MUST
accept optional composable reference-validator and object-validator hooks
and propagate the caller's execution context (including cancellation) through
every reference or reflog mutation requested through the repository.

**REQ-repository-admission-absent** (invariant): Omitting a reference-validator
hook MUST preserve the ordinary operation's validation, error precedence
and success conditions without invoking a synthetic callback.

**REQ-repository-admission-binding** (invariant): A reference-validator hook
MUST inspect the resolved proposed update batch (resolved reference names,
expected old states, and new target states) before the underlying reference
updater commits the batch, with CAS expectations enforced by the reference
store.

**REQ-repository-admission-lifecycle** (behavior): A reference-validator hook
MUST receive the caller's execution context (including cancellation) and
immutable proposed update inputs before reference-store mutation locks are
committed, reporting a validator rejection as reference publication denied.

**REQ-repository-admission-scope** (invariant): A repository configured with a
reference-validator hook MUST decorate its reference updater with that
validator so all repository reference updates pass through it, while preserving
optional store capabilities (Design Law 5).

**REQ-repository-admission-native** (behavior): External helper commands or
hooks invoked outside in-process reference-updater calls MUST require
explicit external-program execution permission rather than silently bypassing
an in-process reference validator.

**REQ-repository-admission-effects** (behavior): A rejected reference-validator
check MUST prevent the reference batch from being applied to the reference
store, while leaving any already-persisted objects in the object store intact.

**REQ-repository-admission-evidence** (behavior): Conformance MUST exercise
reference-validator (`policy/refpolicy`) and object-validator
(`policy/objpolicy`) hooks across local commits, fetches, pushes, and reflog
mutations, verifying that rejected updates leave references unchanged.

**REQ-repository-batch-store** (behavior): A repository batch MUST be applied
by giving the reference store (its updater) one batch holding every
update of it, so that the reference store's requirements decide what it
changes and how it ends.

**REQ-repository-batch-hold** (invariant): A repository batch with an update
that sets an object id MUST verify before the batch commits that
every target object id is present in the object store (including any
configured alternates), after object persistence has completed for any
newly written objects.

**REQ-repository-batch-refresh** (behavior): Reference batch updates MUST NOT
require an object-store age-refresh call on target objects; `gitdir` protects
recent objects through their pack/loose modification times (`mtimes`) and
reachability roots.

**REQ-repository-batch-target** (behavior): A repository batch with an update
that sets an object id unavailable from the local object store and
admitted alternates under REQ-repository-alternate-targets MUST fail with the
unheld target error before the reference store commits the batch, after any
fetch REQ-repository-batch-fetch-on-miss made.

**REQ-repository-batch-durable** (invariant, refines REQ-object-removal-root-durable):
Objects written for a repository operation MUST be persisted (via direct object
persistence or pack ingestion) before a reference batch commits a reference
pointing to them, so that a committed reference never points to an unpersisted
local object.

**REQ-repository-batch-type** (behavior): A repository batch MUST verify target
object kinds through the object reader when the reference store's rules require
a specific kind (such as `refs/heads/*` requiring a commit target), reading
from the local-first object store including admitted alternates under
REQ-repository-alternate-targets.

**REQ-repository-batch-history** (behavior): A repository batch MUST supply
every update that changes a reference and that either the history policy says
records a reflog entry or explicitly requires an entry the person identity,
timestamp and message of the operation asking the batch, and supply no reflog
entry to an update whose new state is unchanged.

**REQ-repository-batch-protect** (behavior): A repository batch MUST fail
with the checked-out branch error when the cause the term states is
present at the moment the repository makes the check.

**REQ-repository-batch-protect-moment** (behavior): The checked-out branch
check MUST be made by the repository over its attached worktrees (main and
linked), empty for a bare or worktree-free repository and otherwise given by
the registered worktrees' `HEAD` and in-progress operation state, as read before
the reference store commits the batch.

**REQ-repository-batch-not-atomic** (invariant): Keeping a worktree's index
consistent with its `HEAD` MUST NOT depend on the checked-out branch
check being atomic with the reference store's batch; the worktree
specification places that coordination in the worktree's `index.lock`
exclusion and expected `HEAD` CAS value.

**REQ-repository-batch-guarantee** (invariant, refines
REQ-operations-guarantee-named): A repository batch MUST give the guarantee the
reference store gives the batch it hands it, atomic or multi-step, its subject
being the reference store.

**REQ-repository-batch-ages** (invariant): A repository batch that fails with
an error other than outcome unknown, or than a failure between the
steps of a store that applies batches in steps, MUST have changed no
reference in the reference store.

> Persisting objects before updating references and verifying target existence
> ensures references never point to missing objects. Whether a branch must
> point at a commit is checked using the target object's kind.

### History operations

**REQ-repository-guarded-history** (behavior): A reflog history operation on a
repository with a reference-validator hook MUST evaluate its selection
predicate and pass the proposed reflog edit to the validator before committing
the mutation to the reference store.

**REQ-repository-guarded-history-race** (invariant): Applying a validated reflog
history edit MUST hold the reference store's per-ref lock so concurrent
mutations cannot interleave with the validated edit.

**REQ-repository-unguarded-history** (invariant): Without a reference-validator
hook, predicate reflog history operations MUST evaluate entries directly under
the reference store's lock as specified by [reference history](../references/reflog.md).

**REQ-repository-history-operation** (behavior): A repository history
operation MUST wrap the reference store's history operation with the
same reference-validator, held-target, target-kind and checked-out-branch
checks as a repository batch for every target value installed or reference
name removed, including copied history roots and an own rename's `HEAD` update.

**REQ-repository-history-guarantee** (invariant, refines
REQ-reference-history-guarantee): Repository history operations MUST apply
repository-batch error precedence and success conditions to their
dependency, checked-out and unheld-target checks.

### The reference-transaction hook adapter

**REQ-repository-ref-hook** (behavior): The like-git composition of a repository
batch MUST adapt REQ-reference-transaction-callback and REQ-reference-hook-lines
to the repository's `reference-transaction` hook program, where one is
installed, once in each of the states `preparing` (before any lock is
taken), `prepared` (at the typed callback's prepared boundary), and then
`committed` once the batch applied (except for the initial batch filling a
store at repository creation) or `aborted` once it failed or was refused,
with the state passed as the program's single argument and REQ-reference-hook-lines
written to its standard input.

**REQ-repository-ref-hook-refusal** (behavior): A nonzero exit of the `preparing`
or `prepared` run MUST end the batch as reference hook refused, having
changed nothing, after running the `aborted` invocation, whose exit status
is ignored like the `committed` run's.

**REQ-repository-ref-hook-once** (invariant): The hook program MUST be run once
per state for the batch as a whole in the default composition, whatever
layout units its steps occupy.

**REQ-repository-ref-hook-native-units** (structural): An exact native hook
composition MUST be able to observe the layout's internal transaction
units from REQ-reference-transaction-callback's typed phase data, including the
files backend's `packed-refs` transaction, without changing the default
whole-batch callback count.

**REQ-repository-ref-hook-permission** (invariant, refines
REQ-host-program-permission): Running the `reference-transaction` hook program
MUST obtain program permission from the supplied host program authorizer, a refusal
ending the batch as program refused before the `preparing` run.

> Git's files backend additionally runs the hook for its internal
> `packed-refs` transaction, an extra `aborted` or `committed` run with the
> deletions, which REQ-repository-ref-hook-once omits: a listed divergence.
> Git's manual says a refused run skips the `aborted` run; its code runs it,
> and the code governs here.

## Roots for removal

**REQ-repository-roots** (structural): For reachability and pack maintenance
(`gitdir`), a repository MUST supply as reachability roots every target
object id and reflog entry object id of every reference across all views,
any temporary reflog transfer log (`logs/refs/.tmp-renamed-log`), and the
object ids referenced by every registered worktree's `HEAD`, `index` and
in-progress operation state as defined in [worktrees](../worktree/worktree.md).

**REQ-repository-round-barrier** (behavior): Before computing unreachable objects
for deletion in `gitdir`, the repository MUST read the current
reference views and attached worktree roots (`HEAD`, `index`, operation state)
and pass their union as the reachability root set to `gitdir`, without
requiring a cross-store barrier protocol on the reference store or worktree.

**REQ-repository-native-roots** (behavior): Root discovery for an enumerable
reference MUST include the target object id resolved from any symbolic
reference chain, aborting unreachable-object deletion before unlinking if
reference or worktree root enumeration fails with a storage error rather than
silently omitting roots.

> Reachability roots for `gitdir` maintenance rounds come from the repository's reference
> store (including reflogs) and attached worktrees (`HEAD`, `index`, and
> operation state files), combined with `gitdir`'s grace-cutoff (`mtimes`)
> protection for recent objects.

## Promised objects

**REQ-repository-fetch-promised** (behavior): Fetching a promised object MUST
be an operation a caller asks of the repository (or through an explicit
promisor fetch-on-miss reader decorator), which fetches
into the object store with the `.promisor` sidecar on the received pack; no
undecorated object reader fetches implicitly.

**REQ-repository-fetch-on-miss** (behavior): A walk or read over a
promisor-decorated store MUST fetch, through the configured
promisor fetcher, the promised objects it reaches and does not find locally,
and fail for one the fetch does not supply as the transport specification says.

**REQ-repository-batch-fetch-on-miss** (behavior): A repository batch asked
with fetching on a miss MUST, before REQ-repository-batch-target's check,
fetch through the promisor fetcher each target that is a promised absence,
ingesting it into the object store with the `.promisor` sidecar so that the
check finds it held locally, fail with the fetch's or its ingestion's
own error when either fails, and fail with the unheld target error only for a
target a successful fetch did not supply.

> Git fetches during any read unless `GIT_NO_LAZY_FETCH` is set. Here a
> raw store read that is missing reports absence and stops; callers opt into
> lazy fetching by wrapping the reader with a promisor fetch-on-miss decorator
> or requesting fetch-on-miss on a batch.

## Creating

**REQ-repository-creation-destination** (structural): Directory repository
initialization (`gitdir`) MUST initialize the target directory's object and
reference stores with the selected hash format, reference backend
(`files` or `reftable`), initial `HEAD` symbolic target, and initial
configuration entries.

**REQ-repository-creation-private** (invariant): Directory initialization MUST
write initial subdirectories (`objects`, `refs` or `reftable`) and
configuration before writing the `HEAD` file that makes the Git directory
recognisable to concurrent openers.

**REQ-repository-creation-publish** (behavior): Repository initialization MUST
durably write its initial store structures and `HEAD` (when creating a
directory repository) or report the applicable storage failure or outcome
unknown.

**REQ-repository-creation-release** (behavior): Failed repository initialization
MUST release any opened resources and clean up newly created initialization
files when possible without modifying an already existing repository.

**REQ-repository-create-initial-refs** (behavior): Initial reference values
supplied to creation MUST be written through the repository's reference store
after any object adoption and alternate-source preparation, enforcing format,
target-existence and reference-validator checks.

**REQ-repository-create-capabilities** (behavior): Creation MUST verify that
the supplied parts or target directory support every capability needed by the
requested initial state before writing that state, including configuration
storage when initial configuration entries are requested.

**REQ-repository-create-state** (behavior): Empty creation MUST yield a repository
whose object store holds only objects from an explicit adoption source,
whose reference store holds the supplied initial references, whose
configuration when supplied holds the given values and format declarations
(`core.repositoryformatversion`, `extensions.*`), and whose worktree registry
lists no linked worktree, with omitted initial values remaining absent.

**REQ-repository-create-objects** (structural): Creation MUST accept optional
ordered alternate object sources and same-format object adoption as inputs,
with object directories and hard-link choices offered on directory-backed
stores (`gitdir`).

**REQ-repository-create-source-state** (invariant): Creation with alternates or
object adoption MUST NOT mutate any source repository's objects, timestamps,
lockfiles or references.

**REQ-repository-alternate-targets** (behavior): Repository target and link
checks with alternates (`object/multi` / `gitdir`) MUST
read the local-first union, counting an alternate's correctly typed object as
available without copying it into local store membership.

**REQ-repository-create-default-branch** (behavior): Git-style directory
initialization (`gitdir`) given no explicit initial branch or resolved
`init.defaultBranch` option MUST set `HEAD` symbolic to `refs/heads/master`;
direct store assembly supplies no branch default.

**REQ-repository-create-initialization** (structural): Git-style directory
initialization (`gitdir`) MUST be a composition supplying initial `HEAD` and
repository format configuration values, without imposing those values on direct
programmatic assembly.

**REQ-repository-create-guarantee** (invariant, refines
REQ-operations-guarantee-named): Creating a directory repository MUST order its writes
so `HEAD` recognition is established only after initial store directories and
format configuration are durable on storage.

**REQ-repository-create-order** (invariant): A directory repository being
initialized MUST NOT pass `HEAD` recognition for an independent opener before
its initial object directory, reference directory and format configuration are
written and synced.

**REQ-repository-create-failed** (invariant): Creating a repository that fails
with an error other than outcome unknown, or than a storage failure naming
residue that storage refused to remove, MUST leave no newly recognisable
repository at its destination.

**REQ-repository-create-exists** (behavior): Creating a repository asked where
a repository already exists MUST fail with the repository exists error,
changing nothing.

**REQ-repository-create-parts** (behavior): Creating a directory repository
(`gitdir`) MUST initialize its object and reference stores through their own
store openers and write its `<commondir>/config` format header via pure INI
encoding (`config`) and nothing else.

> Bare is the absence of a worktree; empty creation attaches none, while
> non-bare directory initialization or `porcelain/clone` attaches a main
> worktree. Compatibility translation (`config/*`, `host`) resolves
> `init.defaultBranch`, `init.defaultObjectFormat` and `init.defaultRefFormat`
> into typed options before calling directory initialization.

### Populating before publication

**REQ-repository-populate-inputs** (structural): Populated creation (such as
`porcelain/clone`) MUST compose directory repository initialization (`gitdir`)
with explicit population steps (such as `transport` fetch, reference batch
installation, configuration updates, and optional `worktree` checkout) using
explicit typed options and a cancellation signal.

**REQ-repository-populate-open** (behavior): Population steps MUST operate on
the initialized repository (and, for directory-backed creation, its resolved
directory layout configuration files via `config/file`) using normal object,
reference, configuration and worktree contracts.

**REQ-repository-populate-operations** (behavior): Population MUST compose
standard repository operations: fetching into the object store, object
persistence and pack ingestion, dissociation (`gitdir`), reference batch
updates, `HEAD` selection, configuration edits, main-worktree checkout
(`worktree`), and optional recursive submodule initialization.

**REQ-repository-populate-confine** (invariant): Every population write MUST
stay confined within the target repository's confined file tree
(`lib/filetree`, and any explicitly initialized worktree or submodule tree),
without modifying any source repository.

**REQ-repository-populate-complete** (behavior): Populated creation MUST
complete all requested object persistence, reference updates and optional
worktree checkout before returning success.

**REQ-repository-populate-guarantee** (invariant, refines
REQ-repository-create-guarantee): Populated creation MUST ensure all fetched objects
are persisted before references pointing to them are committed, and clean up
the newly initialized directory on failure before completion.

**REQ-repository-populate-failure** (behavior): If any population step (fetch,
reference update, or checkout) fails, populated creation MUST clean up the
newly created repository directory and worktree files it created, returning
the underlying step's error (or storage failure if cleanup fails).

**REQ-repository-populate-result** (behavior): Successful populated creation
MUST return the opened repository and the results of its fetch,
reference and checkout steps.

**REQ-repository-populate-live** (behavior): Populated creation MUST succeed
when repository initialization passes, the composed fetch, reference and
checkout steps succeed on storage, and cancellation remains unraised.

## Opening

**REQ-repository-open-readonly** (invariant): Opening or assembling a
repository MUST change no part's store membership, references, reflogs,
configuration or worktree registrations: nothing is created, refreshed,
repaired or upgraded as a side effect of opening.

**REQ-repository-open-properties** (behavior): Opening or assembling a repository
that succeeds MUST expose the repository's hash format and its configured
object store and reference store capabilities.

**REQ-repository-open-mismatch** (behavior): Opening or assembling a repository
MUST fail with inconsistent parts whenever the assembled parts disagree on
hash format or omit required worktree registry state.

**REQ-repository-open-head** (behavior): Opening a `.git` directory
(`gitdir`) MUST apply the directory layout's `HEAD` recognition rule and
fail with no repository when recognition fails, without extending that test to
direct programmatic store assembly.

> A repository on read-only storage opens and reads. Git itself
> sometimes writes while reading, refreshing the index during `status`;
> here index refresh is an explicit worktree operation a caller asks for.

## Worktrees

**REQ-repository-worktree-registered** (structural): Worktree sessions (for
the main worktree and linked worktrees) MUST operate as independent sessions
attached to the repository (`1 Repository : 0..N Worktrees`), as specified in
[worktrees](../worktree/worktree.md).

**REQ-repository-worktree-ops** (structural): Adding, listing, moving,
removing, locking, unlocking and pruning linked worktrees MUST be operations
specified in [worktrees](../worktree/worktree.md) and
[worktree directory layout](../worktree/directory.md).

## How an operation ends

**REQ-repository-batch-outcomes** (behavior): A repository batch that ends
MUST end in success or in failure with an error of a kind the
reference store's batch can end in, a kind a read of the object store can
end in, or unheld target, checked-out branch, reference publication denied, or,
for a like-git `reference-transaction` hook program composition, program
refused, and, for a batch asked with fetching on a miss, a kind the promisor
fetch or its pack ingestion can end in.

**REQ-repository-create-outcomes** (behavior): Creating a repository that ends
MUST end in success or in failure with repository exists, storage
failure, outcome unknown, cancelled, or a kind the directory layout's
specification names, also retaining an initial assembly, adoption,
initial-reference or population step's error kind when creation fails during
that step.

**REQ-repository-create-dependency-errors** (behavior): Creation MUST retain
the error kind and data of initial assembly, object adoption, reference-batch
validation or population when that step fails, cleaning up newly created
files under the creation failure contract.

**REQ-repository-open-outcomes** (behavior): Opening or assembling a repository
that ends MUST end in success or in failure with no repository, inconsistent
parts, corrupt, storage failure, cancelled, or a kind the directory layout's
specification names.

**REQ-repository-truthful** (invariant): A repository operation MUST NOT fail
with an error of any kind unless the cause, or the condition for
reporting it, that the term defining the kind states was present.

**REQ-repository-kinds** (behavior): The checked-out branch, unheld target,
inconsistent parts, missing repository context, no repository and
repository exists errors MUST each be distinguishable by a caller from
every other and from every error kind the parts' specifications define.

**REQ-repository-error-data** (behavior): A checked-out branch error MUST
carry, as data, the update it concerns and the worktree holding the
branch; an unheld target error the update and the object id; a missing
repository context error the missing context and the operation; a
repository exists error the location or the part; a no repository
error the location or the part; an inconsistent parts error the parts
and conflicting formats or registry declarations.

## Errors owed ahead of the others

**REQ-repository-batch-invalid-first** (behavior, refines
REQ-reference-invalid-first): A repository batch holding an invalid reference name,
or an update whose new state is the zero object id, an object id of the
wrong hash format or an invalid reference name as a symbolic target, MUST
fail with the invalid name or invalid new value error, as the reference store
would, whatever else it holds and whether or not its cancellation signal is
raised.

**REQ-repository-cancel** (behavior): A repository batch that
REQ-repository-batch-invalid-first does not fail, or a create, open or assembly,
asked while its cancellation signal is raised MUST fail with the
cancelled error before reading or changing any part.

**REQ-repository-batch-own-first** (behavior): A repository batch with no
reference validator or with an approving reference validator, and that
neither REQ-repository-batch-invalid-first nor REQ-repository-cancel fails, MUST report
before the reference store commits the batch: unheld target for the first
update in the batch's order whose target object id the repository's check
finds unheld; otherwise checked-out branch for the first update that meets its
cause.

## When success is owed

**REQ-repository-live-batch** (behavior): A repository batch asked while its
cancellation signal is not raised MUST succeed when the object store
supplies locally or through REQ-repository-alternate-targets an object under every
object id an update sets, no update meets the checked-out branch cause,
required locks are granted within their bounds, the object store's records
decode and its storage does not fail, the reference store's batch meets its
own conditions for success, any configured reference validator approves,
supplied program permission grants execution and the `preparing` and `prepared`
runs exit zero whenever an installed `reference-transaction` hook program is
composed under REQ-repository-ref-hook, and the signal is not raised before it ends.

**REQ-repository-live-create** (behavior): Empty creation asked while
its cancellation signal is not raised MUST succeed when no repository is
where it is asked, the target location or store parts admit the initial state,
every requested initial reference update meets its batch success conditions
including any configured reference validator, and the signal is not raised
before it ends.

**REQ-repository-live-open** (behavior): Opening a repository asked while its
cancellation signal is not raised MUST succeed when its location
recognises a repository, the parts are coherent, the directory layout's
specification admits the formats and extensions the parts record and
trusts what discovery found, their records decode, the storage beneath
them does not fail, and the signal is not raised before it ends.

**REQ-repository-live-assembly** (behavior): Direct assembly MUST succeed
when its object store and reference store parts meet their contracts,
supplied optional parts are coherent, required hash-translation mapping table
dependencies are present when translation is enabled, their hash-format
declarations agree and cancellation stays unraised, including with no `HEAD`,
configuration or worktree registry.

## Concurrency

**REQ-repository-concurrent** (invariant): A repository MUST meet every
requirement of this document for any number of operations asked at the
same time, from any number of processes sharing its parts.

**REQ-repository-no-memory-safety** (structural, refines
REQ-operations-cross-process): Safety across processes MUST come from the
parts' native lockfiles (`lib/lockfile`) and atomic file replacements, not from
in-memory process state.
