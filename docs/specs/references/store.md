# References

A reference is a typed value (a direct reference holding an object id, or a
symbolic reference holding a target reference name) under a reference name.
This document defines references as typed values, their wire-framing
constructors, opt-in Git reference-format naming rules (`policy/refpolicy`
`check-ref-format`), reading, scanning, cycle-detecting resolution, changing
them in batches, pure reference migration, and the properties a reference store
states about itself. It is the contract every reference store meets (in-memory,
files-backed, reftable, custom SQL/KV, and Git-directory reference stores).
Optional Git reflog history (`reference/reflog`) is specified in
[reflog](reflog.md), and the two file layouts are specified separately in
[files](files.md) and [reftable](reftable.md).

What a repository does around a reference change, checking that a new
target object is held, deciding whether to record reflog history, and
refusing to move a worktree's checked-out branch from outside it, is
specified with the repository and the worktree. This document says what
the reference store and validation layers owe.

The contract has the four parts of the store specifications: what
success means; the errors an operation can end in, each allowed only
when its cause is present; when success is owed; and the errors owed
ahead of the others.

## Terminology

**reference** (term): a reference name together with a typed value,
which is either a direct reference holding a non-zero object id of the
repository's hash format, or a symbolic reference holding a target reference
name; value constructors and unconfigured stores enforce wire-framing
invariants (non-empty, no NUL/LF/CR), while opt-in `policy/refpolicy` profiles
enforce Git `check-ref-format` naming (strict profile) or native Git
write-operand admission (native update-ref or symbolic-ref profiles) when bound
via a reference validator wrapper.

**reference name** (term): a non-empty sequence of bytes with no NUL, LF,
or CR that names a reference; which sequences also satisfy
opt-in Git reference-format validation (`check-ref-format`) is defined
below.

**reference store** (term): a single-mechanism store brick (in-memory, files,
reftable, or a caller-provided store) or composite partitioned store
(`reference/partition`, `gitdir`) that keeps references through four narrow
single-method capability interfaces (format reporting, lookup, prefix scanning,
and transactional batch updates) without baking worktree views or Git reflog
history into the primitive reference store interface, and answers the reads,
stateless prefix scans, and atomic/CAS batch updates this document defines;
stores that also support Git reflog history implement the optional capabilities
in [reflog](reflog.md).

**root name** (term): a reference name with no `/` in it, made of
uppercase ASCII letters, `-` and `_`, that either ends in `_HEAD` or is
one of `HEAD`, `AUTO_MERGE`, `BISECT_EXPECTED_REV`,
`NOTES_MERGE_PARTIAL`, `NOTES_MERGE_REF` and `MERGE_AUTOSTASH`; the
names `FETCH_HEAD` and `MERGE_HEAD` are not root names.

**private name** (term): a root name, or a reference name beginning
`refs/worktree/`, `refs/bisect/` or `refs/rewritten/`; in
`gitdir` and `worktree` composition
(`1 Repository : 0..N Worktrees`), a private name belongs to one
worktree view, while every other valid reference name is shared.

**view** (term): the references one worktree, or the repository itself,
sees through `gitdir` / `worktree`
composition (`1 Repository : 0..N Worktrees`): its own private names
and the shared names.

**resolution** (term): the result of following a symbolic reference's
target name from name to name with exact cycle detection (tracking visited
names) until a direct reference (and its target object id) or a name that no
reference has is reached.

**update** (term): one item of a batch passed to a batch update: a reference
name, a new state (a direct reference with a target object id, a symbolic
reference with a target reference name, absent/no reference for deletion, or
unchanged) and an expectation (anything/unconstrained, absent/no reference, a
direct reference with an object id, or a symbolic reference with a target
reference name).

**batch** (term): a finite ordered sequence of update items that a reference
store applies as one operation after checking every update.

**partial batch** (term): a batch asked with permission for an update
to be rejected on its own: a check failure of a kind
REQ-reference-batch-partial-kinds admits rejects only that update, and the
remaining updates are applied as a batch.

**store migration** (term): the operation (pure reference migration for
reference values and peeled traits, or history-aware migration in
[reflog](reflog.md) when also migrating history entries) that copies every
reference and peeled value (and, when history migration is selected, every
history entry) from a source reference store into a destination reference store.

**migration refused** (term): the error kind whose cause is that a
store migration was asked with absent or identical source and destination
stores or mismatched hash formats, or, on a directory-backed repository
([directory](../repository/directory.md)), for the layout the repository
already uses, an unknown layout, or a repository with a linked worktree.

**reference hook refused** (term): the error kind whose cause is that
the supplied transaction callback refused preparing or prepared admission,
including a nonzero exit from a reference-transaction program adapter.

**broken reference** (term): a reference whose stored value cannot be
read as a value, whose name fails wire framing, or whose
name or target is rejected by the store's configured reference validator.

**reference verification** (term): read-only examination of a store's
reference representation, distinct from ordinary lookup, listing and
object-target connectivity checking.

**reference finding** (term): a verification observation carrying its
native fsck id or explicitly library-defined category, default and
effective severity, view, reference or storage path, and structured
evidence such as offending bytes or a record position.

**name conflict** (term): the error kind whose cause is that applying
the batch would leave two references of which one's name is a leading
path of the other's, that is, equal to the other's up to a `/` in it; or
that the store applies the batch in steps and no order of them meets
REQ-reference-stepwise; or that the batch is of a kind of transition the store
states it refuses.

**already exists** (term): the error kind whose cause is that an update
expecting no reference found one.

**does not exist** (term): the error kind whose cause is that an update
expecting a reference, or deleting one, found none.

**wrong old value** (term): the error kind whose cause is that an update
expecting an object id or a reference name found the reference holding
a different value.

**invalid new value** (term): the error kind whose cause is that an
update's new state is not a valid value: the absent id, an id of the
other hash format, an invalid reference name as a symbolic target, or
one the store's rule for the name refuses.

**expected symbolic** (term): the error kind whose cause is that an
update expecting a reference name as the current value found an object
id.

**invalid name** (term): the error kind whose cause is that an
operation was given a sequence of bytes that fails wire framing
or is rejected by the store's configured reference validator,
other than to delete a broken reference held under it.

**unresolvable** (term): the error kind whose cause is that resolving a
symbolic reference reaches a reference name twice (a symbolic cycle) or exceeds
an optional caller-supplied symbolic-link hop limit.

**duplicate update** (term): the error kind whose cause is that two
updates of one batch end at the same reference, directly or by
following symbolic references, or would both write a history entry for
one reference.

**lock held** (term): the error kind whose cause is that a writer-exclusion
lock or resource reservation (or, in a directory layout, another name's
lock or directory obstruction standing in the operation's path) was held
by another holder, or by one holder after another, so that the operation
could not proceed within the bound it was given.

**case conflict** (term): the error kind whose cause is that a store
whose storage cannot tell two names apart by letter case was asked to
hold both.

**invalid options** (term): the error kind whose cause is that an
operation was asked with mutually exclusive or otherwise inadmissible
caller options.

## Names

**REQ-reference-name-valid** (wire): A wire-framed reference name
MUST be non-empty and contain no NUL, LF, or CR byte, while a Git-format
reference name (`policy/refpolicy` strict validation)
additionally is either a root name or begins with `refs/` with every
`/`-separated component non-empty, no component beginning with `.`,
ending with `.lock` or containing `..`, no ASCII control character,
space, `:`, `?`, `[`, `\`, `^`, `~`, `*` or byte `127`, no `@{`, and
neither `/` nor `.` at the end.

**REQ-reference-name-bytes** (invariant): Reference names MUST be compared
and ordered byte by byte as unsigned values, letter case included.

**REQ-reference-name-store** (invariant): A reference store's batch updates and
validator admission MUST NOT create a reference under a sequence of
bytes outside wire framing or rejected by its configured reference validator
(which, when opted into, enforces Git `check-ref-format` or a native Git
write-operand profile).

**REQ-reference-name-broken** (behavior): A reference store that finds, where
its layout keeps references, one under an invalid name or with an
unreadable value MUST report it as a broken reference, by name, during
prefix scans, and accept a batch update that deletes it (absent new state)
with an unconstrained old-value expectation.

> These are native Git's reference-name rules, and the root names are
> those its glossary allows. Native Git itself writes other names into
> the repository root on
> request (`update-ref FOO`), and names outside `refs/` that are files
> of its own (`objects/info/alternates`, a linked worktree's `HEAD`);
> refusing them by default is a listed divergence. Git refuses to delete a
> reference whose value it cannot read; accepting that deletion is
> listed too. Which files of a layout count as references, so that a
> lock file is not a broken reference, is the layout's to say.
> `FETCH_HEAD` and `MERGE_HEAD` are not references: what they hold is
> the result of a fetch and the state of a merge, specified there.

## Values

**REQ-reference-value** (invariant): A reference's value MUST be a
direct target holding a non-zero object id of the repository's hash
format, or a symbolic target holding a wire-framed reference name
admitted by any configured reference validator.

**REQ-reference-value-default** (behavior): Symbolic writes MUST enforce wire
framing by default when no reference validator is configured and, when opted
into `policy/refpolicy`'s strict profile, accept only a Git-format reference
name as their symbolic target, failing with invalid new value for targets
admitted only by a native compatibility profile.

**REQ-reference-native-value-read** (behavior): Reading a stored symbolic
target that fails wire framing or is rejected by the configured reference
validator MUST report corrupt on lookup and report a broken reference on prefix
scans while preserving the target bytes as evidence, whereas an explicit
compatibility reference validator profile admits targets matching its selected
profile without changing the wire-framing value constructor.

**REQ-reference-symbolic-dangling** (invariant): A symbolic reference MUST be
allowed to name a reference that does not exist.

**REQ-reference-resolve-depth** (behavior): Reference resolution and
batch-update symbolic target following MUST detect symbolic-reference
cycles using a visited-name set and fail with a cycle error (unresolvable)
when a reference name is reached twice (or when an optional caller-supplied
symbolic-link hop limit is exceeded), without imposing a hard-coded
4-hop depth cap.

> `HEAD` on a new repository names a branch that does not exist yet.
> Cycle detection via a visited-name set replaces a fixed 4-hop cap (five
> reference lookups, native Git's default symbolic-reference recursion
> depth of 5) while allowing compatibility callers to configure that hop
> limit if desired.
> A shared symbolic reference that names a private name resolves within
> the composite worktree reference store (`gitdir`) that
> reads it.

## Views

Single-mechanism reference store bricks (`stores/reference/mem`,
`stores/reference/files`, `stores/reference/reftable`, or caller-supplied
stores) operate over a single flat reference-name namespace without baking in
multi-worktree view routing (multi-stack overlay helpers treat all names as
shared when no private-name predicate is supplied). Worktree-aware view routing
is composed via `reference/partition` and `gitdir` by routing worktree-private
names (defaulting in `gitdir` for `.git` linked worktrees to `.git`
worktree-private routing: root names plus `refs/bisect/*`, `refs/worktree/*`,
and `refs/rewritten/*`) to the private store brick and shared names to the
shared store brick.

**REQ-reference-view-private** (invariant): In a partitioned worktree reference
store (`reference/partition`, `gitdir`), a private name MUST
resolve, read, scan and change within one worktree view only.

**REQ-reference-view-two** (invariant): In a worktree-composed reference store,
the same private name in two worktree views MUST be two independent
references.

**REQ-reference-view-shared** (invariant): In a worktree-composed reference
store, a shared name MUST be one reference seen the same from every
worktree view.

**REQ-reference-view-repository** (invariant): A repository MUST have a
reference store of its own whether or not it has a worktree, with no
requirement to hold `HEAD` until initialization or an explicitly selected
operation installs it.

> The repository's main reference store serves the main worktree. A
> linked worktree composes its own reference store view in
> `gitdir`, routing its private names to its worktree
> store brick and shared names to the common store brick.

**REQ-reference-namespace-prefix** (behavior, refines REQ-architecture-compose): Opt-in
namespace decoration MUST validate a non-empty wire-framed prefix free of
leading slashes and empty, dot, or dot-dot slash-delimited components,
normalize it to end with a single trailing slash, and apply no prefix
rewriting unless explicitly wrapped.

**REQ-reference-namespace-isolation** (invariant, refines REQ-architecture-substitution):
A namespaced store view MUST project reads, scans, updates, callbacks,
supported history and object-index capabilities, and tenant-space
validation within its prefix while treating any stored symbolic target
outside that prefix or with an empty relative name as corrupt on lookup
and dereference, broken in scans, and non-dereferenced during
unconstrained deletion without exposing raw underlying multi-tenant store
capabilities or sibling tenant names.

## Reading and listing

**REQ-reference-read** (behavior): A reference lookup that succeeds
MUST yield the value (direct or symbolic) the named reference holds,
as stored and without following it.

**REQ-reference-read-missing** (behavior): A reference lookup for a
name that no reference has MUST fail with the does not exist error.

**REQ-reference-resolve** (behavior): Reference resolution that succeeds MUST
follow symbolic targets via lookups using a visited-name set
(evaluating any caller-supplied validator override in place of store-bound
policy validation after wire-framing name validation and ahead of
cancellation) and yield the final direct object id and the name of
the reference that holds it, or, where the chain ends at a name no
reference has, that name and that it is unborn.

**REQ-reference-list** (behavior): A prefix scan given a prefix MUST invoke
its caller callback in unsigned-byte reference name order for each reference
whose name begins with that prefix and that exists from the scan's start to its
end exactly once, each such reference that exists for part of that time at most
once, and no other, each with its value or as broken, stopping early if the
callback returns an error.

**REQ-reference-list-moment** (invariant): Each value yielded during a prefix
scan MUST be one the reference held at some moment between the scan's start
and that callback invocation.

**REQ-reference-list-peeled** (behavior): A prefix scan MAY yield, with a
direct reference whose value is the id of a tag object, the peeled
object id the tag finally points to, when the store has it recorded.

**REQ-reference-read-no-hold** (invariant): Reference lookup, resolution and
prefix scanning MUST NOT wait for, nor exclude, a batch update or a maintenance
lock hold.

**REQ-reference-torn** (invariant): A reference lookup MUST yield a value the
reference held at some moment during the read, never a part of one or a
mixture of two.

> A store that can give a prefix scan from one snapshot moment
> states so (see what a store states). The peeled id depends only on the
> tag's id, so it cannot go stale.

## Verification

**REQ-reference-verify** (structural): `fsck` (and store-level physical
verification) MUST offer reference verification over a read-only reference
source, with cancellation and policy-classified findings, returning the
subjects and checks completed, uncheckable or interrupted under its layout's
rules.

**REQ-reference-verify-readonly** (invariant): Verification MUST change no
reference, history, object, lock file or other repository state,
without acquiring writer exclusion or an object maintenance lock hold.

**REQ-reference-verify-values** (behavior): Verification MUST return
established damage as findings while continuing independent checks,
retaining default and effective severity without inferring target-object
existence, connectivity or type from a reference-format finding.

**REQ-reference-verify-common** (behavior): Verification MUST apply the
following native value checks where its layout invokes them, without
following symbolic chains or requiring their targets to exist.

| Native id | Default | Condition |
|---|---|---|
| badRefOid | error | Direct id is the all-zero absent id |
| badHeadTarget | error | Symbolic HEAD target lacks refs/heads/ |
| badReferentName | error | Non-root target fails native name syntax |
| symrefTargetIsNotARef | info | Non-root target outside prefixes |

The prefixes in the last row are `refs/` and `worktrees/`. Native
name syntax is the component syntax in REQ-reference-name-valid, requiring
at least two components but not its `refs/` prefix restriction.
HEAD is identified after stripping a worktree-qualified source name.
The HEAD check precedes the other symbolic checks, ending that value
check only when the earlier finding's effective severity is error.
A root-name target passes the remaining checks; otherwise
badReferentName precedes the last row, suppressing it only when the
earlier finding's effective severity is error. Direct nonzero ids
receive no object lookup here.

**REQ-reference-verify-ending** (behavior): Verification MUST finish with
its findings for finite readable input, including damaged input, or
with invalid check options for invalid severity policy, or cancelled, storage
failure or corrupt when the corresponding cause prevents further examination,
carrying partial findings and unexamined subjects, checking policy before
initial cancellation and initial cancellation before reads.

**REQ-reference-verify-observation** (invariant): Verification MUST retain
the layout's read consistency, distinguishing concurrent disappearance
from examined content and making no whole-store snapshot claim beyond
the layout's stated guarantee.

> Integrity checking composes this operation with object connectivity
> and reference resolution. `policy/fsck` evaluates reference verification
> over physical inspection capabilities (partitioned views, files layouts, and
> reftable stacks) when present, or inspects raw unvalidated entries through a
> raw view before verifying store values so Tier 1 domain codecs and Tier 2
> store bricks remain free of `lib/check` and `policy/*` dependencies. A
> lenient ordinary read is not a claim that all forensic checks passed. A
> damaged stored name is evidence, not an invalid caller-supplied name that
> prevents verification.

## Batches

Reference mutations apply ordered batch updates carrying typed reference names,
old expectations, and new direct or symbolic states, composed with a reference
validator for name/value admission.

**native reference transaction** (term): a batch update invocation
configured with a native compatibility reference validator profile
(`policy/refpolicy`), admitting native Git write-operand names and symbolic
targets through the same publication, locking and history machinery as default
batches.

**REQ-reference-native-operation** (structural): Reference storage MUST
support native compatibility updates through batch updates and a
composable reference validator profile using the same layout publication,
coordination, lock and history capabilities as default batches, without
introducing a parallel transaction subsystem or requiring callers to
write reference files directly.

**REQ-reference-native-name** (behavior): When configured with a compatibility
native transaction reference validator, operand admission MUST accept
pinned Git's write-operand grammar, including one-component names such
as `FOO` and `foo` and admitted relative names outside `refs/`, without
applying the default root-name whitelist; NUL and invalid native name
syntax remain invalid name errors.

**REQ-reference-native-target** (behavior): Native compatibility updates MUST
apply the selected profile's symbolic dereference, old-value expectation and
target-type policy to the original and resolved names at the same stages
as the selected profile, including its resolved-id expectation for a
no-dereference symbolic update and its original-name branch-type check.

**REQ-reference-native-symbolic** (behavior): Native compatibility symbolic
writes MUST admit the selected profile's symbolic target names,
including one-component `foo` for `HEAD` through an `update-ref`
compatibility profile, without imposing `symbolic-ref` command policy on
batch updates.

**REQ-reference-native-access** (structural): Native compatibility reference
access MUST offer reference lookup and resolution by the same explicit
reference-name operands, with prefix scans following layout reference
membership rather than treating every file reachable by a write operand
as an enumerable root.

**REQ-reference-native-effects** (invariant): A native compatibility update
MUST name its complete write footprint before mutation, including an
admitted operand that targets non-reference repository metadata, with
those effects requiring explicit caller authority over the affected
storage and reported as data rather than hidden behind a reference-only
result.

**REQ-reference-native-guarantee** (behavior): A native compatibility update
MUST give the layout's atomic or per-reference batch publication
guarantee for its actual subjects, with old-value expectations checked under
native locks and failures reporting every completed or uncertain step.

**REQ-reference-native-live** (behavior): A native compatibility update MUST
succeed when its selected validator profile admits the operands and
transitions, supplied authority covers its footprint, callback admission
succeeds, required reads and writes succeed, locks are acquired within
their bounds and cancellation stays unraised.

**REQ-reference-native-endings** (behavior): A native compatibility update
MUST return its profile, stored values and effect record, or the
reference operation error whose cause arose, with invalid name judged by
the active validator profile rather than `REQ-reference-invalid-first`'s
default-name domain.

**REQ-reference-batch-unit** (invariant): The updates of a batch within one
atomic group a store states MUST change the store either all or not at all
(atomic within a single reftable stack or in-memory store; per-reference across
per-ref lockfiles in files stores or per-stack across stacks).

**REQ-reference-batch-checked** (behavior): A batch MUST be checked whole,
every update's name, old-value expectation and validator admission rules,
before any update changes the store.

**REQ-reference-batch-follow** (behavior): An update MUST apply to the
reference its name finally resolves to, unless the update specifies
no-dereference (acting on the named reference itself).

**REQ-reference-batch-expect** (invariant): An update's old-value expectation
MUST be compared with the stored value (direct or symbolic) of the
reference the update applies to: a direct object-id expectation against
a symbolic reference acted on itself does not match.

**REQ-reference-batch-expect-anything** (invariant): An update with an
unconstrained old-value expectation MUST apply whatever the
reference holds or whether it exists.

**REQ-reference-batch-create** (invariant): An update expecting no reference
MUST fail with the already exists error when the reference exists.

**REQ-reference-batch-exists** (invariant): An update expecting a direct
object id or symbolic reference name MUST fail with the does not exist
error when the reference does not exist.

**REQ-reference-batch-old** (invariant): An update expecting a direct object
id or symbolic reference name MUST fail with the wrong old value error
when the reference holds a value other than the one expected, of either
kind, except that one expecting a symbolic reference name and finding a
direct object id fails with the expected symbolic error.

**REQ-reference-batch-once** (invariant): A batch MUST fail with the duplicate
update error when two of its updates apply to one reference, or would
both write a history entry for one reference.

**REQ-reference-batch-conflict** (invariant): A batch MUST fail with the name
conflict error when the state it would leave holds two references of
which one's name is a leading path of the other's.

**REQ-reference-batch-conflict-only** (invariant): A batch MUST NOT fail with
the name conflict error unless one of the causes the term names is
present.

**REQ-reference-batch-commit** (invariant): When an opt-in reference validator
enforces target object types (such as `policy/refpolicy` for `HEAD` and
`refs/heads/*`), an update setting a direct object id MUST fail with the
invalid new value error when validation reports that its target is not a
commit.

**REQ-reference-batch-delete** (behavior): An update whose new state is no
reference MUST, when the batch succeeds, leave no reference under the name it
applied to.

**REQ-reference-batch-check-only** (behavior): An update whose new state is
unchanged (verify-only) MUST be checked like any other and change nothing.

**REQ-reference-batch-error** (behavior): A batch that fails its check MUST
name the update it failed on and the reason.

**REQ-reference-batch-partial** (behavior): A partial batch MUST apply, as
one batch under the rules above, every update whose check passes, and
report each update whose check fails with a kind
REQ-reference-batch-partial-kinds admits as rejected, carrying that kind,
the update and the value found, without applying it.

**REQ-reference-batch-partial-kinds** (behavior): A partial batch MUST
reject an update on its own only for the already exists, does not
exist, wrong old value, invalid new value, expected symbolic, name
conflict and case conflict kinds, and fail whole, having changed
nothing, for every other kind, duplicate update and unresolvable
among them.

**REQ-reference-batch-partial-conflict** (invariant): A rejected update's
name MUST NOT take part in the name conflict check of the updates the
partial batch applies.

**REQ-reference-batch-partial-guarantee** (invariant, refines
REQ-operations-guarantee-named): A partial batch MUST execute per-update over its
per-update outcomes, its applied updates changing the store as
REQ-reference-batch-unit says a batch does, with the guarantee of a batch
asked without that permission unchanged.

**REQ-reference-batch-partial-result** (behavior): A partial batch that ends
in success MUST carry, as data, for every update whether it was
applied or rejected and, for a rejected update, its kind and the data
REQ-reference-error-data gives an error of that kind.

> Git's `update-ref --stdin --batch-updates` is the partial batch:
> its native backends reject an update for the user-input kinds above
> and die for everything else, a malformed input line included. The
> native report line is `rejected SP <ref> SP <new> SP <old> SP
> <reason> LF`, new before old although its manual says otherwise,
> with `(null)` where a value was not supplied; the kinds
> here carry that data instead. Deleting `foo` and creating `foo/bar`
> in one partial batch applies both here, by the final-state rule of
> REQ-reference-batch-conflict; git applies the deletion and rejects the
> creation as a refname conflict, the listed divergence of the
> ordinary batch carried over.

> The branch rule is applied to the reference the update finally applies
> to; git applies it to the name given, so a tree reaches a branch
> through a symbolic alias there, a listed divergence. The order of
> errors is git's reftable backend's where its two backends differ. A
> batch follows symbolic references by the same cycle-checked rule as a
> resolution, and reports a loop as a cycle (unresolvable) where git
> reports a duplicate; listed. The files layout applies a batch's steps
> in an order of its own, deletions before creations, so that "create
> foo/bar, delete foo" is done as "delete foo, create foo/bar", the
> directory `foo/` being made once the file `foo` is gone; git applies
> creations first and so refuses the swap. A removal round cannot run
> between the steps while the batch holds its lock. Every batch-update
> step makes its reference, reflog, and parent-directory mutations
> crash-durable via lockfiles (`fsync` + atomic rename + parent-dir sync)
> before returning. The files layout judges conflicts within its store, so
> git accepts a shared `refs/bisect` beside a worktree's `refs/bisect/bad`;
> refusing it in a worktree-composed store is listed. A successful batch
> outlasts a crash; the layouts say how.

> The old-value expectation is explicit, never folded into special id values:
> native Git distinguishes "anything" from "must not exist" by an omitted
> expectation versus an all-zero object id. Following `HEAD` to a branch,
> the expectation is checked
> against the branch. Acting on a symbolic reference itself, an id
> expectation does not match; git compares against the resolved id
> there, which is a listed divergence. Deleting `foo` and creating
> `foo/bar` in one batch is accepted, judged by the state it leaves; git
> refuses it in both its backends, a listed divergence. Whether an
> update's target is a commit is checked through the configured reference
> validator. Pure reference rename and copy compose over batch updates (with
> optional symref retargeting when a tracked symbolic reference points at the
> renamed source), whereas reference-and-history transfer is specified in
> [reflog](reflog.md).

## Store migration

Store-to-store reference migration (pure reference migration for reference
values and peeled traits, and history-aware migration in [reflog](reflog.md)
when also migrating or explicitly dropping history entries) copies symbolic and
direct references, peeled values and optional history entries from a source
reference store to a destination reference store. Staging a fresh directory
and switching `extensions.refStorage` on a directory-backed repository is
specified in [directory](../repository/directory.md).

**REQ-reference-migrate-inputs** (structural): A store migration MUST take
the source and destination reference stores (and, for history-aware migration,
whether history is migrated or dropped) and cancellation as explicit typed
inputs.

**REQ-reference-migrate-refused** (behavior): A store migration MUST fail
with migration refused, before any change, when the source or destination
store is absent, when both refer to the same store, or when their hash-format
declarations disagree.

**REQ-reference-migrate-copy** (behavior): A store migration MUST install in
the destination store, as one initial batch, every reference the
source store lists, a symbolic reference as its name and a direct
reference as its id (retaining any recorded peeled id) without checking
the target object, and then, when history migration is requested without
dropping history, every entry of every history the source store holds,
with its ids, identity, moment, zone and message, in history order under
increasing update indexes.

## Transaction callbacks and hook line wire format

**REQ-reference-transaction-callback** (structural): A batch MUST accept an
optional typed transaction callback (including function adapters)
receiving its phase and immutable ordered update data, including original and
resolved names, expectations, proposed values and cancellation, without
requiring a program or text protocol.

**REQ-reference-transaction-phases** (behavior): Callback delivery MUST occur
at preparing before reference locks, prepared after whole-batch validation
under the layout's available exclusions
and before any reference change, and committed or aborted after the
batch's outcome is established, subject to creation's existing
committed-notification exception.

**REQ-reference-transaction-admission** (behavior): Refusal at preparing or
prepared MUST end the batch as reference hook refused before any
reference change, carrying the callback's reason and original failure
and delivering the aborted notification once.

**REQ-reference-transaction-notification** (behavior): A committed or aborted
callback failure MUST be retained as a notification report beside the
batch's established outcome, without changing that outcome or causing
another publication.

**REQ-reference-transaction-locks** (invariant): The prepared callback MUST
run under the layout's whole-batch exclusions and currently obtainable
native locks, retaining each native lock through its own update's
publication, history and restoration work rather than through unrelated
later steps, without exposing lock-release authority to the callback.

**REQ-reference-transaction-deferred-locks** (behavior): Prepared-phase data
MUST identify updates whose native locks cannot yet be acquired because
an earlier step must remove an obstructing name or directory, with those
updates rechecked under their native locks at their step and races
reported as partial failure under the layout's existing transition rules.

**REQ-reference-transaction-lifecycle** (behavior): Transaction callbacks MUST
run serially within a batch under the architecture callback contract,
with phase data identifying held exclusions, reads permitted under
REQ-reference-read-no-hold and synchronous writes needing those exclusions
forbidden; independent batches may invoke a shared callback concurrently.

**REQ-reference-transaction-cancel** (behavior): Cancellation before reference
publication MUST abort the batch under its ordinary guarantee, retaining
the callback failure if refusal preceded cancellation and otherwise
cancelled, with terminal notification delivered once after callback
return and locks released before the batch ends.

**REQ-reference-transaction-provider** (structural): Every reference-store
implementation MUST support this callback boundary as part of batch
execution, so a caller-supplied transactional store needs no private
interface for a like-git hook adapter.

**REQ-reference-hook-lines** (wire): Transaction hook line formatting MUST
encode one line per reference update in batch order, of the form
`old SP new SP name LF`, where `old` is an id expectation in hexadecimal,
`ref:` and the name for a name expectation, or the absent id for anything or no
reference; `new` is the new id, `ref:` and the target for a name, or the absent
id for a deletion; and `name` is the name as given in the preparing phase and
the name the update applies to in the later phases.

> External `reference-transaction` hook program execution over
> REQ-reference-transaction-callback and REQ-reference-hook-lines is specified in
> [repository assembly](../repository/assembly.md). For example, `update-ref HEAD <id>`
> feeds `HEAD` in the preparing phase and `refs/heads/main` in the prepared and
> committed phases; a symbolic update feeds `ref:refs/heads/h`.

## What a store states

**REQ-reference-states** (structural): A reference store MUST state, as
queryable store properties: whether batch updates apply atomically within its
store (or per stack in a worktree-composed store) or per reference; whether
prefix scans run from one snapshot moment or yield each value from some moment
during the scan; whether case conflicts can arise; and which kinds of name
transition, if any, it refuses with the name conflict error although the state
left has none (while a store that also supports Git reflog history states its
history retention, largest history entry or record size, and any default
tracked or retargeted symbolic reference via its history properties in
[reflog](reflog.md)).

**REQ-reference-batch-durable** (invariant): A batch that succeeds MUST
outlast any crash that follows.

**REQ-reference-batch-unknown** (behavior): A batch that may have taken effect
and cannot establish that it would outlast a crash MUST fail with the
outcome unknown error.

**REQ-reference-stepwise** (behavior): A store that does not apply a whole
batch at one instant MUST apply it in steps each at one instant, a step
being the updates of one group it states or one update where it states
none, in an order of its choosing under which no state after a step
holds a name conflict the store did not hold before the batch, and on
failing between steps report which updates were applied.

**REQ-reference-barrier** (behavior): Every batch update, history mutation,
and store migration on a file-backed store MUST make its file, reflog,
table-list, and parent-directory updates crash-durable via lockfiles
(`fsync` + atomic rename + parent-directory sync) before returning,
without requiring a separate post-hoc barrier call on the reference store.

**REQ-reference-case** (behavior): A store that states case conflicts can
arise MUST fail a batch with the case conflict error when its storage
cannot hold the names it would leave.

## How an operation ends

**REQ-reference-outcomes** (behavior): A reference lookup, resolution,
prefix scan, batch update (with or without reflog), history
([reflog](reflog.md)), verification or store-migration
operation that ends MUST end in success or in failure with an error of one of
these kinds: invalid name, unresolvable, does not exist, already exists, wrong
old value, invalid new value, invalid history entry, expected symbolic,
duplicate update, name conflict, case conflict, lock held,
outcome unknown, corrupt, storage failure, cancelled, capability unavailable,
history selection changed, invalid history operation, invalid options, invalid check
options, migration refused, or reference hook refused.

**REQ-reference-truthful** (invariant): Those operations MUST NOT fail with an
error of any of those kinds unless the cause, or the condition for
reporting it, that the term defining the kind states was present.

**REQ-reference-kinds** (behavior): The kinds this document defines MUST each
be distinguishable by a caller from every other and from every kind the
object store specifications define.

**REQ-reference-error-data** (behavior): An error from a batch MUST carry, as
data, the update it concerns, a wrong old value or expected symbolic
error the value found, a lock held error the conflicting lock resource
(or the path of the lock or obstruction in a directory layout), and an
outcome unknown error from a store that applies batches in steps the
updates known to be applied.

**REQ-reference-batch-after** (invariant): A batch that fails with an error
other than outcome unknown, or than a failure between the steps of a
store that applies it in steps, MUST have changed nothing.

## Errors owed ahead of the others

**REQ-reference-invalid-first** (behavior): An operation given a sequence of
bytes that is not a valid reference name, other than a deleting update
with the expectation anything on a name the store reports as broken,
MUST fail with the invalid name error, whether or not its cancellation
signal is raised.

**REQ-reference-batch-order** (behavior): A batch, when no error owed ahead
of the others applies to it and more than one of these kinds does, MUST
fail with the first that applies in this order, naming the first update
in the batch's order it applies to: invalid new value; invalid history
entry; unresolvable; duplicate update; then, taking the updates in the
batch's order, does not exist, already exists, expected symbolic and
wrong old value; then name conflict; then case conflict.

**REQ-reference-cancel** (behavior): An operation that neither
REQ-reference-invalid-first, invalid options, nor REQ-reference-migrate-refused fails, begun while its
cancellation signal is raised, MUST fail with the cancelled error.

## When success is owed

**REQ-reference-live-read** (behavior): A reference lookup, resolution
or prefix scan asked
with valid names while its cancellation signal is not raised MUST
succeed when the store's records decode, the storage beneath it does not
fail, and the signal is not raised before it ends.

**REQ-reference-live-migrate** (behavior): A store migration asked with valid
distinct source and destination stores of the same hash format while its
cancellation signal is not raised MUST succeed when the source store's
references and selected histories decode and read without storage
failure, the destination store's initial batch and history writes meet
their success conditions, and the signal is not raised before it ends.

**REQ-reference-live-batch** (behavior): A batch asked with valid names while
its cancellation signal is not raised MUST succeed when every update's
name resolves, every update's expectation holds from the batch's check
to its application, no two updates apply to or write history for one
reference, every history entry carried is admissible, the state it
would leave has no name conflict and none the store's case rule
refuses, the batch is of no transition the store refuses and some order
of its steps meets REQ-reference-stepwise, every new value is valid under the
store's rules, neither the locks the layout takes nor any other lock
of the layout standing in an update's path as the lock held term
defines the path keep it from proceeding within their bounds, the
store's records decode, the
layout has room for the change, preparing and prepared callbacks accept,
the storage beneath it does not fail,
and the signal is not raised before it ends.

## Concurrency

**REQ-reference-concurrent** (invariant): A reference store MUST meet every
requirement of this document for any number of callers reading, listing
and applying batches at the same time.

**REQ-reference-serial** (invariant): Batches applied to one store MUST have
the effects and endings they would have if applied one after another in
some order, each checked against the state the previous left.

**REQ-reference-interop-locks** (invariant): A reference store over git's
files or reftable MUST take git's own locks, so that native git and this
library exclude each other's writers.
