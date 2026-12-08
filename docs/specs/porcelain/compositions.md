# Porcelain compositions

This document specifies Tier 3 (`porcelain/*`) Git-oriented multi-subsystem
compositions over explicit Tier 1 (`object`, `reference`, `index`, `revision`,
`diff`, `merge`, `worktree`, `transport`, `repository`), Tier 2 (`stores/*`,
`gitdir`), and Tier 3 (`config/*`, `policy/*`, `syntax/*`, `rules/*`)
capabilities, including the default stronger guarantees called out below.
Repository configuration compatibility is translated into typed options under
[architecture](../contracts/architecture.md) and
[configuration](../repository/configuration.md). The baseline is the pinned Git oracle.
Governing contracts are
[operations](../contracts/operations.md),
[repositories](../repository/assembly.md),
[directory repositories](../repository/directory.md),
[configuration](../repository/configuration.md),
[references](../references/store.md) and
[worktrees](../worktree/worktree.md).

## Common contract

**porcelain composition** (term): an operation combining the operations
named here, with typed mode selection, preconditions and structured
result assembly, introducing no independent storage, safety or encoding
mechanism.

**invalid porcelain options** (term): the error kind caused by an
unknown operation mode, incompatible typed option choices, missing
required operands, or an invalid selection-callback answer, carrying the
operation and offending choices.

**porcelain precondition failed** (term): the error kind caused by an
operation-specific admission check below failing, carrying the operation,
check, paths or references and observed values.

**REQ-porcelain-composition** (invariant): A porcelain composition MUST
introduce no storage, safety or format rule beyond its dependencies,
retaining their admission, publication, confinement, ownership and
recovery contracts rather than implementing a weaker substitute.

**REQ-porcelain-programmatic** (structural): Each composition MUST accept
directly constructed typed operands and options and return structured
result values, with no command-line parser, ambient environment,
implicit configuration lookup, interactive editor or terminal renderer.

**REQ-porcelain-compatible-selection** (structural): An exact Git-compatible
composition MUST be separately selectable when
its admission, ordering or failure effects differ from the default
composition, using public dependency operations and reporting the
guarantee of that sequence rather than claiming the default guarantee.

**REQ-porcelain-inputs** (structural): Each composition MUST take its
required repository or initialization target, optional worktree, resolved
typed options, revision and pathspec inputs, rules, conversions,
identities, times, history messages, selected callbacks, finite wait
bounds, cancellation and optional event sink as explicit values.

**REQ-porcelain-config** (behavior, refines REQ-config-core): Compatibility translation
MUST translate the configuration keys named below and by each selected
dependency into those typed values, preserving origins and applying
explicit options before configuration, without core configuration lookup.

**REQ-porcelain-no-implicit** (invariant, refines REQ-operations-no-implicit): A
composition MUST perform only its named steps and explicitly selected
fetch-on-miss, recursion, callbacks and configuration edits, with no
implicit maintenance, index refresh or detached background work.

**REQ-porcelain-results** (behavior): Each composition MUST return its answer
as structured data, including resolved operands, notices and dependency
reports, with a changing result or error identifying completed steps,
object publication, reference and history changes, configuration edits,
index/base changes, file paths and retained operation state.

**REQ-porcelain-events** (behavior): A composition MUST forward dependency
events in execution order to the supplied sink with operation and phase
context, retaining every actionable notice in its result or error.

**REQ-porcelain-readonly** (invariant): Planning, dry-run clean,
branch/tag/reference listing, commit-history queries, object inspection
and diff compositions MUST change no repository state, except where
explicit index-metadata refresh is enabled.

> A sequence of atomic steps is not an atomic whole. Each composition
> retains the publication unit of the operation performing each step.

## Clone

The clone rules below select Git mapping, initialization and attachment policy.

**REQ-porcelain-clone-selection** (behavior): Clone selection MUST compose
transport listing with remote mapping, using ordinary mapping
`+refs/heads/*:refs/remotes/R/*`, bare mapping into `refs/heads/*`,
or mirror mapping `+refs/*:refs/*`, with mirror implying bare and
ordinary tag following supplied by the remote contract, with
revision-only selection instead governed by REQ-porcelain-clone-revision.

**REQ-porcelain-clone-options** (behavior): Clone options MUST resolve
remote name R from explicit option or `clone.defaultRemoteName` (default
`origin`), target branch selection (matching a remote branch before a
matching tag), fetch depth (implying single-branch selection unless
explicitly overridden), explicit single-branch vs all-branches mapping
scope, object-filter promisor fetch, and explicit no-checkout, bare,
mirror, separate-git-dir and submodule-recursion choices.

**REQ-porcelain-clone-excluded-options** (behavior): Clone MUST support
typed target-revision, sparse-checkout, bundle-URI, initial-configuration,
template-directory and submodule-concurrency inputs as specified below,
validating incompatible choices before initialization.

**REQ-porcelain-clone-revision** (behavior): Target-revision clone mode MUST
select one remote revision by full object id or resolvable reference
name, fetch its reachable history subject to explicit depth or filter
choices, detach `HEAD` at its peeled commit, create no local or
remote-tracking branch or tag and no remote fetch mapping or branch
tracking configuration, and refuse combinations with target-branch or
mirror selection as invalid porcelain options while admitting bare layout.

**REQ-porcelain-clone-initial-config** (behavior): Ordered initial
configuration entries MUST apply in the prepared repository after
initialization and before population reads repository configuration for
fetch or checkout, retaining native multivalue handling and
configuration validation errors with their origins.

**REQ-porcelain-clone-template** (behavior): Template population MUST select
directory contents supplied by the host through REQ-repository-directory-create-extra-files
before initial configuration additions, resolving explicit template path,
`GIT_TEMPLATE_DIR`, `init.templateDir` and host default in precedence
order, copying no file over an already existing destination and retaining
initialization's path admission and owned-destination guarantee, with
template configuration parsed into supplied initial configuration rather
than treated as an opaque non-part file.

**REQ-porcelain-clone-sparse** (behavior): Sparse clone initialization MUST
enable cone-mode sparse settings and the top-level-files-only sparse set
before initial checkout through REQ-worktree-directory-sparse-init and REQ-checkout-sparse,
persisting `extensions.worktreeConfig`, the per-worktree configuration
and patterns there specified, retaining every tracked entry in the index
and leaving excluded descendants absent with skip-worktree flags.

**REQ-porcelain-clone-jobs** (behavior): Submodule fetch concurrency MUST
resolve explicit job count ahead of `submodule.fetchJobs` (with unset
falling back to configuration or default one, and zero selecting the
host-supplied processor count), rejecting negative job counts during
recursive submodule population as invalid porcelain options and joining
every owned task before return.

**REQ-porcelain-clone-bundles** (behavior): Bundle-URI clone bootstrap MUST
run REQ-transport-client-bundle-bootstrap before the ordinary remote fetch, using
installed bundle tips as negotiation inputs, compose repository batches
mapping bundle `refs/N` to `refs/bundles/N` with history message
`fetched bundle`, and apply returned `fetch.bundleURI` and
`fetch.bundleCreationToken` configuration edits explicitly, refusing
depth, shallow-since or shallow-exclude combined with an explicit bundle
URI before creation; without an explicit URI, `transfer.bundleURI`
enables server-advertised bundle-URI bootstrap when available.

**REQ-porcelain-clone-alternates** (behavior): Clone alternate configuration
MUST populate initialization's alternate list instead of object adoption when
shared-object mode is selected in effective local mode (ignoring shared mode
outside local mode) and add canonical absolute alternate object-directory
paths with LF for ordered reference-repository entries as native clone does,
refusing an unusable required reference repository as porcelain precondition
failed and reporting an unusable optional reference repository as a
skipped-reference notice before creation.

**REQ-porcelain-clone-adoption** (behavior): Clone MUST select object
adoption by default for a plain local repository path and when local
adoption is explicitly requested for such a path, select transport fetch
when transport mode is forced, for a URL or for a shallow source, and
map copy-only adoption vs required hard links (when local mode is
explicit) vs hard-link-with-copy-fallback (for the implicit local
default), retaining source ownership and symlink checks and
initialization-owned destinations.

**REQ-porcelain-clone-local-refs** (behavior): Local clone MUST obtain refs
and remote `HEAD` through transport listing and apply normal mapping and
repository batches after adoption or alternate setup, without copying
refs files or receiving an object pack merely to obtain refs, with
ordinary fetch used outside local mode.

**REQ-porcelain-clone-local-shallow** (behavior): Clone from a shallow local
source MUST disable local adoption and shared-source alternates, report
explicit local-adoption mode as ignored because the source is shallow,
and use transport fetch with its shallow publication rules; depth and
filter choices pass to fetch outside effective local mode and are
reported as ignored only while effective local mode remains on.

**REQ-porcelain-clone-dissociate** (behavior): Clone with dissociation enabled
MUST compose REQ-object-directory-dissociate after object acquisition and reference
installation and before checkout and final publication, covering
inherited alternates as well as explicitly supplied ones and abandoning
population if dissociation fails.

**REQ-porcelain-clone-shallow-options** (behavior): Clone MUST pass
shallow-since timestamps to fetch's time boundary and ordered
shallow-exclude revisions to its exclusion boundary under
REQ-transport-client-fetch-depth, with either defaulting single-branch selection on
unless explicitly overridden, retaining fetch's depth incompatibilities
and feature admission.

**REQ-porcelain-clone-reject-shallow** (behavior): Shallow-source rejection,
resolved from explicit caller option override ahead of `clone.rejectShallow`,
MUST refuse a shallow source as porcelain precondition failed before
population, checking a local source's `shallow` file before adoption and
a transport source through REQ-transport-client-fetch-reject-shallow.

**REQ-porcelain-clone-submodule-inputs** (behavior): Clone's recursive
submodule population MUST pass depth 1 when shallow-submodules is
selected, remote-tracking branch target mode without a separate fetch
when remote-submodules is selected, the clone's object filter when
filter-submodules is enabled (resolved from explicit caller option override
ahead of `clone.filterSubmodules`), explicit single-branch scope when set, the
reference format, the concurrency of REQ-porcelain-clone-jobs and the
deduplicated, sorted submodule-recursion pathspecs as `submodule.active`
configuration values (`.` when none was given), adding
`submodule.recurse=true` when `submodule.stickyRecursiveClone` is true,
and refusing explicit filter-submodules enablement without an object
filter or without submodule recursion as invalid porcelain options.

**REQ-porcelain-clone-filter-auto** (behavior): Automatic filter selection
(`auto`) MUST resolve through REQ-transport-client-fetch-filter-auto after capability
exchange, record `auto` as `remote.R.partialclonefilter`, and apply
promisor acceptance edits under REQ-porcelain-fetch-promisor.

**REQ-porcelain-clone-head** (behavior): Clone's selected `HEAD` MUST be the
revision-only detached commit when selected, otherwise the requested
branch or peeled requested tag, otherwise the advertised `HEAD`'s
symbolic branch when available, otherwise git's branch guess among heads
with the advertised `HEAD` id, preferring resolved `init.defaultBranch`,
then `master`, then reference order; no matching branch means detached
advertised `HEAD`, while an empty remote uses its advertised unborn
branch or the resolved initial branch.

**REQ-porcelain-clone-config** (behavior): Clone's configuration inputs MUST
include `remote.R.url`, the selected `remote.R.fetch` except for an
ordinary bare or revision-only clone, `remote.R.mirror=true` for a
mirror, `remote.R.tagOpt` when tag following is disabled, promisor and
filter settings for a partial clone, and `branch.B.remote=R` with
`branch.B.merge=refs/heads/B` for an attached non-bare clone.

**REQ-porcelain-clone-populate** (behavior, refines REQ-repository-populate-operations):
Store-agnostic repository population (`porcelain/clone`) MUST populate any
assembled repository and optional worktree from a transport peer or remote
address under REQ-repository-populate-inputs without requiring an on-disk
`.git` directory or `.gitconfig` file, performing optional bundle bootstrap,
object fetch (or local reference-only mapping when objects are already
present), mapped reference batches, `HEAD` selection, and optional worktree
checkout, returning the proposed remote, promisor, bundle, and branch-tracking
configuration entries as structured data alongside the fetch, reference, and
checkout outcomes.

**REQ-porcelain-clone-compose** (behavior): Clone (`porcelain/clone`) MUST
compose directory repository initialization under
REQ-repository-populate-operations, followed by object adoption or transport
fetch receipt and publication, then mapped repository batches, `HEAD`
selection and tracking configuration, non-bare main-worktree attachment and
checkout, then recursive submodule initialization (`porcelain/submodule`,
reading declarations through `rules/submodule`) in that
order, with no checkout or recursion for bare or no-checkout and no checkout
of an unborn `HEAD`.

**REQ-porcelain-clone-guarantee** (invariant, refines REQ-operations-guarantee-named):
Clone MUST give populated initialization's
guarantee under REQ-repository-populate-guarantee over recognition of the
complete destination set, including separate git storage, worktree
and recursive children, with directory-destination ownership and
publication governed by REQ-repository-directory-populate-ownership and
REQ-repository-directory-populate-publication and failure before checkout cleaning up
newly created directories under REQ-repository-populate-failure.

**REQ-porcelain-clone-data** (behavior): Clone MUST report the repository,
selected `HEAD` and attachment, remote mapping, fetched objects and
boundary, configuration and history entries, optional worktree and
checkout result, and per-submodule outcomes, including empty-remote
and unavailable remote-`HEAD` notices.

**REQ-porcelain-clone-compatible** (behavior): The exact Git-compatible clone
composition MUST publish the populated repository before its checkout
phase, then perform checkout and recursive population as separately
reported steps.

**REQ-porcelain-clone-compatible-failure** (behavior): A checkout failure MUST retain that openable repository
and report the completed clone and failed checkout with its partial
effects, as the pinned Git does.

**REQ-porcelain-clone-compatible-guarantee** (invariant): Exact clone MUST execute in
ordered phases over its creation, checkout and recursive population subjects.

**REQ-porcelain-clone-compatible-mechanism** (structural): Exact clone MUST use the same creation,
transfer, reference and worktree capabilities without private writes.

> Native git removes an early failed clone but retains an openable
> repository when initial checkout fails. Whole-clone removal on default
> clone is a deliberate stronger guarantee, subject to creation's
> reported owned-residue and outcome-unknown exceptions. Successful
> history uses `clone: from U` with the native source spelling U.

## Fetch

**REQ-porcelain-fetch-selection** (behavior): Fetch MUST resolve its target
selection through REQ-remote-lookup-order and REQ-remote-select: single-target
mode resolves an explicit remote name, legacy file, URL or remote group
(defaulting when omitted to the current branch's configured remote, else
`origin`) together with an ordered list of explicit refspecs;
multi-target mode accepts an ordered list of remote or group names and
refuses explicit refspecs; and all-remotes mode (enabled explicitly or
by `fetch.all` when no target is supplied) selects every configured
remote whose `skipFetchAll` is false and refuses explicit target names
or refspecs as invalid porcelain options.

**REQ-porcelain-fetch-groups** (behavior): A remote group MUST be the
whitespace-separated remote names of `remotes.<group>` in configuration
order, members never themselves groups, with a single group target
refusing explicit refspecs as invalid porcelain options and a group or
all-remotes selection resolving to a single remote fetched as that
remote alone.

**REQ-porcelain-fetch-multiple** (behavior): Fetching multiple remotes MUST
refuse atomic-batch mode and object filters as invalid porcelain options,
bootstrap bundles once under REQ-transport-client-bundle-fetch, replace `FETCH_HEAD`
once unless append mode is selected and then append each remote's
records, fetch each remote with the shared dry-run, prune, prune-tags,
update-head-ok, force, keep-pack, tag-mode, IP address-family,
server-option, submodule-recursion and write-fetch-head choices at
concurrency resolved from explicit parallelism ahead of `fetch.parallel`
(default one, zero meaning host processor count), continue past a failed
remote while reporting it, and run commit-graph writing and maintenance
once at the end.

**REQ-porcelain-fetch-head** (behavior): Fetch MUST publish its `FETCH_HEAD`
records through REQ-remote-fetch-head-file (when a directory repository or
explicit `FETCH_HEAD` sink is supplied, and otherwise return the records
as structured result data alone) in replace or append mode after applying
its plan, in atomic mode only after the whole batch applied, and write
nothing when `FETCH_HEAD` writing is disabled or in dry-run mode.

**REQ-porcelain-fetch-upstream** (behavior): Upstream configuration mode MUST,
after a successful single-target fetch with exactly one source lacking a
destination, edit `branch.B.remote` and `branch.B.merge` of the attached
branch B to the remote and that source when the source is `HEAD` or
under `refs/heads/`, and otherwise record a notice naming the detached
`HEAD`, the multiple or missing sources, or the remote-tracking or tag
source, editing nothing.

**REQ-porcelain-fetch-refetch** (behavior): Refetch mode MUST select
REQ-remote-refetch-setting and supply `gc.autoPackLimit=1` and
`maintenance.incremental-repack.auto=-1` as effective settings to the
post-operation maintenance of REQ-maintenance-post-command, each unless
that key is configured `0`.

**REQ-porcelain-fetch-promisor** (behavior): Fetch MUST apply the promisor
acceptance edits of REQ-remote-promisor-edits and the registration of
REQ-remote-partial-register as atomic configuration edits, reporting each
in its result.

**REQ-porcelain-fetch-guarantee** (invariant): Fetch MUST execute in ordered phases over
bundle bootstrap, each remote's plan application under
REQ-remote-apply-guarantee, `FETCH_HEAD` publication, configuration edits,
submodule recursion, commit-graph writing and maintenance, each retaining
its own guarantee and reported on every ending.

> Submodule fetch recursion and `fetch.recurseSubmodules` are specified
> in [submodules](../worktree/submodules.md).

## Pull

Pull here is the Git fetch-and-integrate workflow. Direct acquisition and
integration can instead return in-memory merge results or commit sequences without
`FETCH_HEAD` publication or installing a managed-worktree operation.

**REQ-porcelain-pull-config** (behavior): Pull translation MUST resolve
integration mode from explicit rebase choice before `branch.B.rebase`
before `pull.rebase` (admitting `false`, `true` and `merges`), resolve
explicit fast-forward mode before `pull.ff` (`true`, `false` or `only`)
then merge defaults, and resolve explicit autostash before
`pull.autostash` then `rebase.autoStash` or `merge.autoStash` for the
chosen operation.

**REQ-porcelain-pull-ff-precedence** (behavior): An explicit rebase choice
MUST override a configured `pull.ff=only` as git does, while an explicit
fast-forward-only choice takes precedence over rebase and refuses
divergence.

**REQ-porcelain-pull-merge-options** (behavior): Merge-mode pull MUST pass
ordered merge strategies to REQ-merge-tree-strategies, strategy options to
REQ-merge-tree-strategy-options and explicit commit vs no-commit choice to
REQ-merge-worktree-inputs, retaining their validation and installation rules.

**REQ-porcelain-merge-strategies** (behavior): Merge and merge-mode pull MUST
select ordered explicit strategies when supplied, otherwise the ordered
whitespace-separated `pull.twohead` list for one other head or
`pull.octopus` list for several, falling back to `ort` or `octopus`
respectively when the corresponding key is absent, with each named
strategy and its result governed by REQ-merge-tree-strategies and
REQ-merge-tree-custom-status, and rebase-mode pull using REQ-merge-sequence-strategy's
configured default instead of the merge strategy list.

**REQ-porcelain-pull-excluded-options** (behavior): Pull MUST forward merge
strategies and strategy options in rebase mode to REQ-merge-sequence-strategy,
forward squash mode to merge integration including rebase's fast-forward
merge shortcut, and retain native replay behavior in which squash and
commit/no-commit options are ignored during rebase replay without error.

**REQ-porcelain-merge-squash** (behavior): Squash merge and merge-mode squash
pull MUST compose REQ-merge-commit-squash-inputs through REQ-merge-commit-squash-endings,
leaving `HEAD` unchanged with the selected result staged and
`SQUASH_MSG` available, deferring refusal of explicit commit-enabled or
resolved no-fast-forward mode combined with squash to that contract's
invalid commit options kind before the changing merge step, including
mode resolved from `merge.ff` or `branch.<name>.mergeOptions`.

**REQ-porcelain-pull-admission** (behavior): Pull MUST reject an unmerged
index or present `MERGE_HEAD` before fetch, and a rebase selection's
dirty tracked state without autostash or unborn `HEAD` with staged
content as porcelain precondition failed before fetch.

**REQ-porcelain-pull-fetch** (behavior): Pull MUST resolve its remote and
refspecs through remotes, capture any rebase fork point before fetch,
compose REQ-transport-client-bundle-fetch before applying the fetch plan, explicitly
publish its `FETCH_HEAD` records through REQ-remote-fetch-head-file (when a
directory repository or explicit `FETCH_HEAD` sink is supplied), then
select the for-merge records, retaining the fetch result even when
subsequent integration refuses.

**REQ-porcelain-pull-fetch-options** (behavior): Pull MUST forward all-remotes,
append-fetch-head, parallelism, keep-packs, forced-update checks, IP
address-family, refmap, set-upstream, server options, depth and shallow
options and submodule recursion to the fetch composition, and merge-log
summary count, signature verification, signoff, caller-supplied commit
message override, message cleanup mode, hook verification and
allow-unrelated-histories to the merge or rebase it composes, with an
all-remotes fetch supplying for-merge records from the current branch's
remote alone.

**REQ-porcelain-pull-heads** (behavior): Pull MUST refuse as porcelain
precondition failed when there is no merge candidate, when rebase or
fast-forward-only has several candidates, when an unborn `HEAD` has
several candidates, or when branches diverge with neither a resolved
rebase choice nor fast-forward choice.

**REQ-porcelain-pull-integrate** (behavior): Pull MUST compose the selected
worktree merge or worktree rebase from
[merge operations](../merge/worktree.md) and
[sequence planning](../merge/sequence.md), using a fast-forward merge
when rebase was selected but fast-forward is possible, and returning
complete, up-to-date or stopped data from that operation, including
clean no-commit stops and stops with conflicts.

**REQ-porcelain-pull-unborn** (behavior): Pull into an unborn `HEAD` MUST
instead integrate its single fetched candidate by a two-tree checkout
from the empty base under REQ-checkout-switch and REQ-checkout-switch-undo, keeping
nonoverwritten local index and file changes, creating the attached
branch by an own update with history message `initial pull`, after
any selected signature verification and without creating a merge
commit, retaining the rebase admission check before fetch.

**REQ-porcelain-pull-guarantee** (invariant): Pull MUST execute in ordered phases over
fetch application, atomic `FETCH_HEAD` publication, integration and
optional submodule updates, each retaining its own guarantee, with
fetched state retained
after a later refusal and stopped integration retaining its record,
unborn integration using switch's plan, `HEAD` undo and checkout
guarantees.

> Native pull permits fetch to update the current branch and then
> repairs files from the pre-fetch tip. Here that path requires the
> repository's explicit checked-out override and checkout from the
> pre-fetch `HEAD` tip. Pull has no implicit authority to move another
> worktree's branch. `FETCH_HEAD` publication is an explicit atomic step
> after fetch, not an implicit effect of reading the returned records.

## Push

**REQ-porcelain-push-compose** (behavior): Push MUST resolve its target
remote or repository destination through REQ-remote-lookup-order and
REQ-remote-select, plan under the push planning rules with
REQ-remote-push-settings, run the pre-push hook, send through the push
client (passing any explicit IP address-family choice to the transport
carrier), update tracking references, and return every candidate's
structured outcome.

**REQ-porcelain-push-hook** (behavior): Unless hook verification is
explicitly disabled, push MUST run the pre-push hook event after
planning and before the client sends, giving it the remote name (or URL
when the destination is a URL) and the URL as arguments and one line per
planned update on its input as the hook events specify, with a nonzero
exit ending the push as porcelain precondition failed before any
command, certificate or pack.

**REQ-porcelain-push-guarantee** (invariant): Push MUST execute in ordered phases over
the hook, the remote application and tracking batches under
REQ-remote-push-guarantee and any submodule recursion, each reported as a
separate step under its own guarantee.

> Submodule push recursion is specified in
> [submodules](../worktree/submodules.md).

## Symmetric replication

**REQ-porcelain-copy-endpoints** (structural): Symmetric replication
(`porcelain/remote`) MUST accept any combination of store-backed source
(object-reading and reference-listing capabilities, including assembled
repositories), store-backed destination (object-persisting and
reference-updating capabilities, including assembled repositories), and
transport-peer or remote-address source or destination (`Store -> Store`,
`Peer -> Store`, `Store -> Peer`, and `Peer -> Peer`) without requiring an
on-disk `.git` directory or `.gitconfig` file.

**REQ-porcelain-copy-semantics** (behavior): Symmetric replication MUST apply
the selected refspec mapping (defaulting when omitted to mirroring `refs/*`
and preserving symbolic `HEAD` when supported), optional pruning, force,
dry-run, and atomic reference-batch choices: transferring reachable objects
directly between stores without wire serialization on `Store -> Store`,
composing fetch or push plans when one side is a transport peer, performing
topological `SHA-1 <-> SHA-256` object and reference translation across any
endpoint combination when a cross-format mapping table is supplied, and
comparing against the destination peer's advertised references on stateless
`Peer -> Peer` relay so unchanged references fetch no objects and pushes
transmit only objects unreachable from the destination's advertised tips.

## Remote management

**REQ-porcelain-remote-list** (behavior): Listing remotes MUST return
structured remote descriptors in bytewise name order, each carrying its
name, fetch URLs, resolved push URLs under REQ-remote-urls, and any
configured `remote.<name>.partialclonefilter`.

**REQ-porcelain-remote-add** (behavior): Adding a remote MUST refuse an
already configured name, and a name N such that `N/` begins an existing
remote's name or an existing name followed by `/` begins N, as porcelain
precondition failed, refuse a name unusable in a refspec, default-branch
symref setup combined with mirror mode, and tracked-branch filters
combined with push-only mirror mode as invalid porcelain options, then
edit `remote.<name>.url`, for a non-mirror or fetch mirror one
`remote.<name>.fetch` per tracked branch (`*` when none is specified) as
`+refs/heads/<b>:refs/remotes/<name>/<b>` or `+refs/<b>:refs/<b>` for a
fetch mirror, `remote.<name>.mirror=true` for a push mirror and
`remote.<name>.tagOpt` when an explicit tag-following policy is
selected, then run fetch when immediate fetch is requested, and when a
default branch `<master>` is specified set `refs/remotes/<name>/HEAD`
symbolic to `refs/remotes/<name>/<master>` with history message `remote
add`.

**REQ-porcelain-remote-rename** (behavior): Renaming a remote MUST refuse an
unconfigured old name or a configured new name as porcelain
precondition failed and an invalid new name as invalid porcelain
options; convert a legacy-file remote renamed to its own name into
`remote.<name>.url`, `push` and `fetch` values and remove the file;
and otherwise rename the configuration section `remote.<old>` to
`remote.<new>`, rewrite each fetch refspec containing
`:refs/remotes/<old>/` to name `<new>` and keep another with a notice,
set `branch.*.remote` and `branch.*.pushRemote` values equal to
`<old>` to `<new>`, and when a fetch refspec was rewritten move the
references under REQ-porcelain-remote-rename-refs and set a repository-local
`remote.pushDefault` equal to `<old>` to `<new>`, delivering a notice
for a system or global one.

**REQ-porcelain-remote-rename-refs** (behavior): Reference renaming MUST move
each reference under `refs/remotes/<old>/` to the same name under
`refs/remotes/<new>/` in one repository batch, a symbolic reference
keeping its target with the same prefix substitution, carrying each
reference's history under REQ-reference-history-transfer and appending the
entry `remote: renamed <oldname> to <newname>` with the full names,
failing the whole rename as porcelain precondition failed on a name
conflict under the new prefix.

**REQ-porcelain-remote-remove** (behavior): Removing a remote MUST refuse an
unconfigured name as porcelain precondition failed, unset
`branch.*.remote` and `branch.*.merge` of branches whose remote is
the name and `branch.*.pushRemote` equal to it, delete in one
repository batch with history message `remote: remove` every reference
under `refs/remotes/` that the remote's fetch refspecs map and no other
remote's do, keep a mapped name outside `refs/remotes/` with a notice,
remove the `remote.<name>` configuration section, and unset a
repository-local `remote.pushDefault` equal to the name with a notice
for a system or global one.

**REQ-porcelain-remote-set-head** (behavior): Updating a remote's `HEAD`
symref MUST support deleting `refs/remotes/<name>/HEAD`, querying the
remote to select git's remote `HEAD` guess over its heads (refusing zero
or multiple candidates as porcelain precondition failed), or setting an
explicit branch name, requiring `refs/remotes/<name>/<branch>` to exist
for non-delete modes, setting the symbolic reference with history message
`remote set-head`, and editing `remote.<name>.followRemoteHEAD` to `warn`
when its value is `always`.

**REQ-porcelain-remote-set-branches** (behavior): Updating tracked remote
branches MUST refuse an unconfigured name as porcelain precondition
failed, replace every `remote.<name>.fetch` value (or retain existing
values in append mode), and append one refspec per branch in
REQ-porcelain-remote-add's form, using the mirror form when
`remote.<name>.mirror` is true.

**REQ-porcelain-remote-get-url** (behavior): Querying remote URLs MUST return
the remote's fetch URLs (or push URLs when push mode is selected) after
REQ-remote-rewrite, returning the first URL or all URLs as requested, and
refusing an unconfigured name as porcelain precondition failed.

**REQ-porcelain-remote-set-url** (behavior): Editing remote URLs MUST edit
`remote.<name>.url` (or `remote.<name>.pushurl` when push mode is
selected): replacement without an old-URL pattern replaces the single
configured value and refuses multiple values as porcelain precondition
failed; replacement with an old-URL extended regular expression
([regular expressions](../contracts/regex.md)) replaces the single
matching value and refuses zero or multiple matches as porcelain
precondition failed; add mode appends the URL; delete mode removes every
value matching the extended regular expression and refuses zero matches
or removal of every fetch URL as porcelain precondition failed; and
combining incompatible edit modes fails as invalid porcelain options.

**REQ-porcelain-remote-show** (behavior): Inspecting a remote MUST return, per
named remote, its fetch URL and push URLs together with either tracked names
from local references and push refspecs without remote status when remote
querying is disabled, or, after listing the remote when remote querying is
enabled, the remote `HEAD` guess candidates, each fetch-mapped remote branch
classified as new, tracked, skipped by a negative refspec or stale, each
local branch whose remote is the name with its merge sources and rebase
choice, and each push mapping under REQ-remote-push-match with status create,
delete, up-to-date, fast-forwardable or local-out-of-date.

**REQ-porcelain-remote-prune** (behavior): Pruning remote-tracking references
MUST list the remote, compute stale remote-tracking references under
REQ-remote-prune, delete them in one repository batch with history message
`remote: prune` unless dry-run mode is selected, and return the pruned
or dry-run candidate names and any symbolic references left dangling.

**REQ-porcelain-remote-update** (behavior): Updating remotes MUST run the
multi-remote fetch composition with any explicit prune override and the
supplied group or remote names, defaulting an empty target list to the
group `default`, which selects `remotes.default` when configured and
otherwise every remote whose `skipFetchAll` is false.

**REQ-porcelain-remote-guarantee** (invariant): Remote management MUST execute
in ordered phases over its atomic configuration edits, repository batches and
composed fetches, each retaining its own guarantee, with every
precondition checked before the first edit.

> Replacing a URL without a filter when two URLs are configured fails,
> as does an old-URL pattern matching two entries; adding remote `a/b`
> beside `a` fails; fetch-mirror mode with tracked branch `dev` writes
> `+refs/dev:refs/dev`. Native files-layout rename can drop reflog
> history on direct remote-tracking branches while preserving symbolic
> `HEAD` history; here every renamed reference preserves its history.

## Switch and branch checkout

**REQ-porcelain-switch-resolve** (behavior): Switch MUST resolve an existing
local branch as attached, or an explicitly detached commit as direct
`HEAD`, with checkout mode permitting implicit detachment at a nonbranch
revision and branch-switch mode requiring explicit detachment for that
case.

**REQ-porcelain-switch-guess** (behavior): Guessing an absent local branch
MUST select a remote-tracking branch whose configured fetch mapping maps
the requested source branch, accepting a unique candidate or a candidate
from `checkout.defaultRemote`, otherwise refusing ambiguity as porcelain
precondition failed; disabling guess mode explicitly or via
`checkout.guess=false` omits this fallback.

**REQ-porcelain-switch-create** (behavior): Creating a branch during switch
MUST use branch creation's name, target and tracking checks for new-only
creation and its replacement checks for create-or-reset mode, with
guessed remote-tracking branches enabling upstream tracking and
configuration supplied by branch management.

**REQ-porcelain-switch-order** (behavior): Switch outside its merge fallback
MUST compute and check the checkout plan before moving `HEAD`, then
perform its own repository update and apply the bound plan under
REQ-checkout-switch and REQ-checkout-switch-undo, including conditional `HEAD` undo
when application fails before its first change.

**REQ-porcelain-switch-history** (wire): A changed switch `HEAD` MUST carry
`checkout: moving from A to B`, using the old short branch or full
detached id for A and the requested destination spelling for B, subject
to repository history policy and explicit history override.

**REQ-porcelain-switch-options** (behavior): Switch options MUST supply the
sparse set, conversion rules, `submodule.recurse` and explicit recursion
override, explicit local-change discard mode (selecting reset update
under REQ-checkout-mode-rules), and explicit ignored-obstruction overwrite
permission without disabling path admission.

**REQ-porcelain-switch-merge-selection** (behavior): Merge-local-changes
switch mode MUST select REQ-merge-worktree-switch-autostash when the ordinary
two-tree switch refuses, retaining its ordering and label rules and
REQ-merge-worktree-switch-autostash-guarantee's preparation, with the old base tree
as merge base, target tree as ours and saved content as theirs, and
rejecting discard-local-changes combined with merge-local-changes as
invalid porcelain options.

**REQ-porcelain-switch-merge-stop** (behavior): Conflicted switch autostash
restoration MUST return a stopped result after moving `HEAD` to the
target and completing REQ-merge-state-switch-autostash-cleanup, retaining the
unmerged index and saved stash with REQ-merge-state-switch-autostash-history's
`autostash while switching to 'B'` message, reporting the stash position
and conflicts rather than turning that stop into an error.

**REQ-porcelain-switch-orphan-selection** (behavior): Orphan branch switch
MUST name an absent new branch with an unborn `HEAD`, selecting either
an empty tracked tree or the specified start-point tree according to the
requested orphan tree mode through REQ-checkout-empty-target and the selected
checkout mode, with new-branch checks and planning before publication.

**REQ-porcelain-switch-result** (behavior): Switch MUST distinguish already
on the branch, switched, created-and-switched, detached and unborn
results, returning old/new attachment, local changes retained and
checkout, tracking and submodule outcomes.

**REQ-porcelain-switch-guarantee** (invariant): Ordinary, forced and orphan
switch MUST execute in ordered phases over its reference transition and
atomic-or-recoverable
checkout, with the bound plan and undo rules of checkout governing
the intervening state, and merge fallback instead retaining
REQ-merge-worktree-switch-autostash-guarantee's multi-phase preparation followed by
recoverable stash installation, `HEAD`/base movement and cleanup, with
tracking configuration edits and selected submodule updates retaining
their own guarantees as separately reported steps.

> A same-value `HEAD` checkout in native git can append history;
> repository batches here suppress entries for unchanged updates.
> Conflicted merge-mode switch moves `HEAD`, saves the autostash and
> leaves index stages 1/2/3, returning a structured stopped result
> rather than an error.

## Restore and path checkout

**REQ-porcelain-restore-source** (behavior): Restore MUST resolve an explicit
source tree when supplied, otherwise `HEAD` when restoring the index and
the index when restoring the worktree alone, selecting index, worktree
or both destinations, defaulting to worktree alone.

**REQ-porcelain-restore-index** (behavior): A tree-to-index restore MUST use
REQ-index-change-reset's path-limited index reset, using the full selected path
set in no-overlay mode and its intersection with source paths in
overlay mode, removing absent entries only in no-overlay mode,
without moving `HEAD` or `ORIG_HEAD`.

**REQ-porcelain-restore-conflict** (behavior): Index-source worktree restore
with conflict-stage selection MUST select stage two for ours, stage
three for theirs, or content-merge conflict recreation over retained
stages when conflict-recreation mode is selected, refusing a missing
selected stage as porcelain precondition failed and rejecting conflict
stage choices combined with a tree source as invalid porcelain options.

**REQ-porcelain-restore-selection** (behavior): Restore MUST apply pathspec
selection and sparse membership, with explicit ignore-skip-worktree
permission including paths outside the sparse set, distinguishing
unmatched operands from selected paths absent in the source that require
removal.

**REQ-porcelain-restore-result** (behavior): Restore MUST return selected,
written, removed and skipped paths and unresolved stage data, with
no-overlay mode default and overlay mode explicitly selectable.

**REQ-porcelain-restore-index-guarantee** (invariant): Index-only restore
MUST give atomic over the index through its single replacement.

**REQ-porcelain-restore-worktree** (behavior): Worktree restore MUST plan and
apply checkout's path-limited update under REQ-checkout-mode-rules from its
selected tree, index stage or recreated conflict content, retaining
`HEAD` and joining staged restoration when chosen.

**REQ-porcelain-restore-worktree-guarantee** (invariant): Worktree restore
MUST give checkout's preflight refusal before any mutation and atomic or
recoverable installation under REQ-checkout-atomic and REQ-checkout-resumable,
including selected index effects without a separate restore record.

## Hunk-selected compositions

**REQ-porcelain-patch-selection** (structural): Hunk-filtered staging,
resetting, restoration and commit preparation MUST accept hunk selection
as an explicit non-interactive callback over comparison and patch data
under REQ-patch-apply-hunk-filter, using native path selection,
stored-form conversions, context and splitting choices, with zero
terminal reading or interactive menu prompting.

**REQ-porcelain-add-patch** (behavior): Hunk-filtered index staging MUST
compare the index to tracked worktree files, including intent-to-add
paths, and compose partial staging of the selected forward changes,
leaving untracked paths without intent-to-add unselected and retaining
files and base, while hunk-filtered commit preparation computes the same
edits in the held, unpublished index of REQ-merge-commit-held-index and creates
the commit from that candidate (including previously staged changes),
installing the candidate index only through REQ-merge-commit-held-index-install on
successful commitment.

**REQ-porcelain-reset-patch** (behavior): Hunk-filtered index reset MUST
compare its source tree (default `HEAD`, or the empty tree when unborn)
to the index, apply selected reverse hunks to the index alone through
partial staging, and leave `HEAD`, `ORIG_HEAD`, files and operation
state unchanged, presenting the equivalent forward index-to-source patch
when an explicit non-`HEAD` source is supplied.

**REQ-porcelain-restore-patch** (behavior): Hunk-filtered restoration MUST
apply selected source-to-destination hunks in reverse toward the source,
using index-to-files for index-source file restoration, tree-to-index
for index-only restoration and tree-to-files when worktree files are
selected, presenting explicit non-`HEAD` sources as the equivalent
forward destination-to-source change and applying to the caller's
selected index and/or worktree targets.

**REQ-porcelain-patch-targets** (behavior): A hunk-filtered restoration
selecting both index and worktree destinations MUST check its patch
separately against cached index and files rather than require whole-file
index/file equality under the combined apply profile, report failed
index applicability in its result, and apply to files alone only when
worktree-only fallback is explicitly selected and file applicability
succeeds.

**REQ-porcelain-patch-install** (invariant): Hunk-selected compositions MUST
check application to every selected destination before installation,
preserve unselected edits even within selected files, publish needed
objects before the single atomic index replacement and use path-limited
checkout's snapshot-bound atomic-or-recoverable file installation,
with commit selection retaining its unpublished candidate under
REQ-merge-commit-held-index until REQ-merge-commit-held-index-install instead of first
publishing a staging edit, and `HEAD` or base moving only through that
commit transition under its recorded-conclusion guarantee.

> Binary notices have no selectable text hunk; mode and presence changes
> are explicit indivisible choices in the hunk-selection callback.

## Clean

**REQ-porcelain-clean-select** (behavior): Clean MUST select only paths not
recorded at any index stage, using file-tree listing, pathspecs and
[ignore rules](../worktree/rules.md), with default ignore mode excluding
ignored paths, include-ignored mode omitting standard ignore sources,
and only-ignored mode selecting only ignored paths; explicit per-call
exclude patterns remain the highest-precedence ignore source in every
mode, and combining include-ignored with only-ignored fails as invalid
porcelain options.

**REQ-porcelain-clean-directories** (behavior): Clean MUST leave untracked
directories alone unless directory removal is enabled or an explicit
pathspec selects them, and otherwise descend selected directories,
including empty directories, without removing a containing directory
while an excluded child remains.

**REQ-porcelain-clean-force** (behavior): Clean MUST refuse as porcelain
precondition failed when `clean.requireForce` (default true) is true and
neither force, dry-run nor a candidate-selection callback is supplied,
retaining nested git repositories unless nested-repository force is
explicitly selected even when `clean.requireForce` is false.

**REQ-porcelain-clean-filter** (behavior): When a candidate-selection callback
is supplied, clean MUST pass its complete candidate list and
cancellation to that function, remove only the returned subset after
validating that every returned path names a candidate, and treat an
empty selection as unchanged while retaining nested-repository
protection checks.

**REQ-porcelain-clean-compose** (behavior): Clean MUST finish selection
before removal, return the selected candidates without mutation in
dry-run mode, and otherwise remove selected files and then emptied
directories through the file-tree write operations under
REQ-filesystem-remove-moment and REQ-filesystem-durable, returning structured removed,
retained and failed path lists.

**REQ-porcelain-clean-guarantee** (invariant): Clean MUST execute in ordered phases over
individual file-tree removals with selection and force checks refused
before any removal, retaining each primitive's guarantee and reporting
partial deletion rather than claiming rollback or resumability.

> In only-ignored mode, an explicit exclude pattern can make a path
> eligible for removal because it now counts as ignored. Status alone
> cannot enumerate clean's selection: it omits empty directories and
> never descends a nested repository.

## Reset

**REQ-porcelain-reset-inputs** (behavior): Whole-repository reset and
path-scoped index reset MUST be distinct typed operations: whole reset
resolves its target commit (defaulting to `HEAD`, or selecting the empty
tree when `HEAD` is unborn and no commit target is given) with a typed
reset mode (`soft`, `mixed` default, `hard`, `merge` or `keep`), while
path reset resolves its source tree (defaulting to `HEAD`, or the empty
tree when `HEAD` is unborn) over a supplied pathspec without moving
`HEAD` or `ORIG_HEAD`.

**REQ-porcelain-reset-plan** (behavior): Reset planning MUST compute the
desired index and file changes against `HEAD` before any
reference change, composing index replacement and checkout's
REQ-checkout-mode-rules with the following native mode decisions.

- Soft retains entries and files.
- Mixed replaces entries from the target and retains files.
- Hard replaces entries and tracked files from the target, including
  removal of untracked obstructions explicitly authorized by the mode.
- Merge uses git's one-tree reset, carrying unstaged changes where
  index and target agree and refusing an unstaged change where they
  differ; unmerged entries are admitted and reset.
- Keep uses the two-tree old-base/target update followed by a mixed
  index reset, retaining local files where the old and target agree.
  At a changed path it refuses staged content differing from both
  old and target, or a required write over an unstaged change.

**REQ-porcelain-reset-admission** (behavior): Soft or keep reset MUST refuse
an unmerged index or `MERGE_HEAD` as porcelain precondition failed,
with keep also refusing an unborn `HEAD`, while path reset changes
neither worktree files nor `HEAD` nor `ORIG_HEAD`.

**REQ-porcelain-reset-paths** (behavior): Path reset MUST compose tree
resolution, pathspec selection and REQ-index-change-reset, with optional
intent-to-add retention preserving removed paths as intent-to-add
entries through explicit flag edits, and an unmatched path selection
producing an unchanged success.

**REQ-porcelain-reset-history** (behavior): Whole-reset reference inputs MUST
set `ORIG_HEAD` to the previous resolved `HEAD` when present, otherwise
delete an existing `ORIG_HEAD`, and set `HEAD`'s resolved branch or
detached value to the target with native `reset: moving to R` history
for the target spelling R, except that resetting an unborn `HEAD` to its
empty tree leaves both `HEAD` and `ORIG_HEAD` untouched.

**REQ-porcelain-reset-order** (behavior): Whole reset MUST compose
REQ-checkout-switch and REQ-checkout-switch-undo: plan and refuse before moving
`HEAD`, perform the own repository update with its base candidate, then
apply the planned index and file effects, undoing `HEAD` on a pre-change
failure under those rules, using reset mode for hard, merge mode for
merge and two-tree planning plus final index reset for keep, with
soft retaining entries and files and mixed retaining files.

**REQ-porcelain-reset-unborn** (behavior): Whole reset on an unborn `HEAD` MUST
keep its unborn attachment when no existing commit target is supplied,
applying `soft`, `mixed`, `hard` or `merge` mode against the empty tree,
while an existing commit target creates the attached branch at that
commit through the ordinary own update, with `keep` retaining its
admission refusal.

**REQ-porcelain-reset-cleanup** (behavior): Every whole reset MUST
compose REQ-merge-worktree-quit-all's state withdrawal after its selected reset
effects, retaining that operation's withdrawal and preservation rules.

**REQ-porcelain-reset-result** (behavior): Reset MUST report the selected
mode, old and target base, planned or applied paths and entries,
reference and history results, optional explicit refresh results and
withdrawn and retained operation state, the saved autostash id and
stack position, completed cleanup steps and any cleanup failure.

**REQ-porcelain-reset-path-guarantee** (invariant): A path reset without
additional flag edits MUST give atomic over its index replacement,
with explicit subsequent edits reported in ordered phases under their own
atomic guarantees.

**REQ-porcelain-reset-guarantee** (invariant): Whole reset MUST give preflight refusal
before any mutation for planning and admission, then execute in ordered phases over its
repository update, checkout's atomic-or-recoverable installation or
index-only atomic replacement, and recoverable REQ-merge-worktree-quit-guarantee
cleanup, retaining REQ-checkout-switch-undo's conditional `HEAD` undo before
the first file change or on a definite atomic installation failure,
with soft's retained-entry base transition following the own-update
rules and every completed step reported.

> A keep reset can unstage a change on an untouched path while retaining
> its file; it is not ordinary checkout alone. Native no-op reset
> appends `reset: moving to HEAD` to `HEAD` history while leaving branch
> history unchanged; here REQ-repository-batch-history suppresses an unchanged
> update's entry.

## Branch and tag management

**REQ-porcelain-branch-create** (behavior): Branch creation MUST resolve its
start commit, check the branch spelling under git's branch-name rules,
then ask a repository batch to create `refs/heads/B` expecting absence
or replace the observed value when force overwrite is selected,
retaining checked-out protection independently of the force option.

**REQ-porcelain-branch-track** (behavior): Tracking selection MUST resolve
explicit tracking mode (`direct`, `inherit`, or `none`) ahead of
`branch.autoSetupMerge` and `branch.autoSetupRebase` under git's rules,
then explicitly edit `branch.B.remote`, `branch.B.merge` and selected
`branch.B.rebase` after successful creation.

**REQ-porcelain-branch-upstream** (behavior): Setting a branch's upstream MUST
validate the selected upstream and edit `remote` and `merge` settings
without moving the branch, while unsetting upstream removes those
settings and refuses their absence as porcelain precondition failed.

**REQ-porcelain-branch-delete-check** (behavior): Nonforced local branch
deletion MUST require its tip to be an ancestor of its resolvable
upstream commit, falling back to `HEAD` when no upstream commit
resolves, refusing otherwise as porcelain precondition failed and
reporting disagreement with `HEAD` as notice data.

**REQ-porcelain-branch-delete-remote** (behavior): Deleting a local
remote-tracking reference MUST delete the selected reference under
`refs/remotes/` without an ancestry check, never deleting the branch on
the remote server.

**REQ-porcelain-branch-delete-options** (behavior): Merged-branch bulk
deletion MUST accept ordered upstream patterns and optional branch-name
filter patterns, with dry-run mode returning the selected branches
without reference or configuration edits.

**REQ-porcelain-branch-delete-patterns** (behavior): Upstream patterns MUST
resolve a nonglob pattern unambiguously to a local or remote-tracking
branch, comparing its full name exactly, or match a glob against the
upstream name stripped of `refs/heads/` or `refs/remotes/` using native
case-sensitive wildmatch with pathname mode, refusing an unresolved
or ambiguous nonglob as porcelain precondition failed.

**REQ-porcelain-branch-delete-merged** (behavior): Bulk merged deletion MUST
select local branches whose resolved upstream matches a requested
upstream pattern and contains their tip, omit checked-out branches,
missing upstreams, branches whose push destination maps back to that
same upstream, and `branch.B.deleteMerged=false` branches, without
`HEAD` fallback, retaining explicit single-branch deletion behavior
independently of that key.

**REQ-porcelain-branch-delete-stacked** (behavior): Bulk merged deletion MUST
first form its candidate set, then protect each candidate used as the
local upstream of a branch outside that set, delete remaining candidates
through ordinary branch deletion with observed expectations and no
`HEAD` fallback, and after successful non-dry-run deletion clear `remote`
and `merge` configuration of protected bases whose own upstream was
deleted.

**REQ-porcelain-branch-delete** (behavior): Branch deletion MUST compose
the local merged check unless force deletion is selected, a repository
deletion batch and, for a local branch, removal of its configuration
section when present, with force bypassing only the merged check and
never checked-out protection without its separate explicit override.

**REQ-porcelain-branch-rename-selection** (behavior): Branch rename or copy
MUST capture the source's presence and value, source history and
`branch.B.*` settings, require destination absence unless force
overwrite is selected, and retain the repository's checked-out
protection, allowing an own rename only with the worktree's base-name
update and admitting an absent source only for rename of the unborn
branch `HEAD` names, with unborn copy refused as porcelain precondition
failed.

**REQ-porcelain-branch-transfer** (behavior): Rename or copy of an existing
source MUST compose REQ-repository-history-operation with
REQ-reference-history-transfer and REQ-reference-history-transfer-entry, checking
captured reference, history
existence and ordered-entry expectations under REQ-reference-history-check,
then rename or copy any source configuration section through
REQ-config-rename-section or REQ-config-copy-section, respectively, with an
own rename including its `HEAD` retarget.

**REQ-porcelain-branch-rename-unborn** (behavior): Renaming the unborn branch
`HEAD` names MUST instead compose a repository batch under
REQ-repository-batch-store retargeting `HEAD`'s symbolic value with its
observed value as expectation, then REQ-config-rename-section for any
source configuration section, without a history
operation or an invented source value to transfer.

**REQ-porcelain-branch-rename-unborn-occupied** (behavior): Renaming the
unborn branch `HEAD` names onto an existing destination branch MUST be
refused as porcelain precondition failed unless force overwrite is
selected, in which case `HEAD` retargets to the existing destination
branch without altering its commit.

**REQ-porcelain-branch-transfer-guarantee** (invariant): Rename and copy MUST
give REQ-repository-history-guarantee's atomic publication within one layout
unit and per-unit publication across units, or
REQ-repository-batch-guarantee for an unborn rename, followed by the atomic
configuration edit as a separate step, reporting reference, history,
`HEAD`/base and configuration effects on every ending.

**REQ-porcelain-branch-transfer-outcomes** (behavior): Branch rename or copy
MUST end only in complete or unchanged data, invalid porcelain
options, porcelain precondition failed for a failed selection check,
cancelled, or a named repository-batch, history, worktree or
configuration dependency error, retaining completed-step data.

**REQ-porcelain-branch-history** (wire): Branch reference changes MUST use
git's `branch: Created from R`, `branch: Reset to R`,
`Branch: renamed refs/heads/A to refs/heads/B` or
`Branch: copied refs/heads/A to refs/heads/B` messages for their
selected action, subject to explicit override and history policy.

**REQ-porcelain-tag-compose** (behavior): Tag creation MUST delegate to
[commit and tag creation](../merge/commit.md), accepting typed
lightweight vs annotated mode, signing policy and key override,
caller-supplied message bytes (with zero interactive editor invocation),
and force-overwrite vs expect-absence reference semantics, retaining tag
message cleanup and history rules there.

**REQ-porcelain-tag-config** (behavior): Compatibility tag translation MUST
resolve `tag.gpgSign`, `tag.forceSignAnnotated`, `user.signingKey`,
`gpg.format`, the selected signing program, `core.commentChar`,
`core.commentString` and `core.logAllRefUpdates` into tag creation's
explicit choices, with tag deletion using repository batches.

**REQ-porcelain-ref-list** (behavior): Branch, tag and reference listing MUST
compose reference listing, requested object reads and ancestry queries
for contains-commit, excludes-commit, merged-into, unmerged-into and
points-at-object filters, returning structured reference records
(reference name, target and peeled object ids, worktree attachment,
upstream tracking metadata and requested commit/tag header fields)
ordered by explicit typed sort criteria or `branch.sort` / `tag.sort`
(supporting refname byte order, natural version order comparing
non-leading-zero digit runs as integers and leading-zero digit runs
fractionally with `versionsort.suffix` prerelease ordering, object size,
and author/committer/tagger timestamps in ascending or descending
direction) with zero format-string or column rendering.

**REQ-porcelain-ref-management-guarantee** (invariant): Branch creation,
deletion and upstream editing and tag creation/deletion MUST execute
in ordered phases over their repository batches, object publication and atomic
configuration edits, with read-only listing outside changing guarantees.

> Renaming a branch checked out in another worktree is refused here,
> where native git rewrites that other worktree's `HEAD`.

## Log and show

**REQ-porcelain-log-compose** (behavior): Commit-history queries MUST resolve
revisions into a [walk definition](../revisions/walk.md), walk the
selected history, read requested commit fields and optional caller-selected
[notes](notes.md) (`object/notes` / `porcelain/notes`), compare selected parent/result trees and
construct requested uncolored [patches](../trees/patches.md) and
per-file diffstats, returning structured per-commit records preserving
walk order and both original and simplified parent object ids.

**REQ-porcelain-log-options** (behavior): Commit-history options MUST pass
revision ranges, pathspecs, ordering, first-parent, count/time limits and
history simplification to their owning operations, applying requested
rename/copy detection only to per-commit tree comparisons rather than to
ordinary fixed-path TREESAME tests, with single-path rename following
using its dedicated path propagation rules.

**REQ-porcelain-log-since** (behavior): Minimum-timestamp history bounds MUST
select REQ-revision-walk-time-prune's traversal-pruning lower bound by default, or
REQ-revision-walk-time's exact filter lower bound with REQ-revision-walk-time-traversal's
continued parent traversal when filter-only mode is selected.

**REQ-porcelain-log-decorations** (behavior): Requested reference decorations
MUST come from an explicit reference listing and peeling, returning
structured reference-to-commit associations without hidden reference
reads during traversal.

**REQ-porcelain-show-compose** (behavior): Object inspection MUST resolve each
operand and return structured data: a commit with its metadata and
requested parent tree comparisons, an annotated tag's metadata followed
by its target record, a tree's structured entries, or a blob's content
reader/bytes, retaining object kinds rather than forcing every operand
through a commit walk.

**REQ-porcelain-log-config** (behavior): Compatibility history/inspection
translation MUST resolve `log.showRoot`, `log.showSignature`,
`log.diffMerges`, `log.follow`, `diff.renames`, `diff.renameLimit`,
`diff.algorithm`, `core.abbrev` and the selected patch driver's
configuration, with root commits compared against the empty tree when
`log.showRoot` (default true) is enabled.

**REQ-porcelain-log-diff-merges** (behavior): Merge parent-comparison mode MUST
admit `off`, `first-parent` and `separate` (defaulting `on` to
`log.diffMerges`, which itself defaults to `separate`, and defaulting to
`first-parent` when first-parent traversal is enabled without an
explicit merge-comparison choice), producing structured two-tree
comparisons against the first parent or each parent in order, and
rejecting unsupported multi-parent combined/remerge display modes or
unknown mode values as invalid porcelain options or invalid
configuration by origin.

**REQ-porcelain-log-full-diff** (behavior): Full-diff mode on a path-filtered
history walk MUST apply the pathspec only to commit selection in the
walk, leaving per-commit tree comparisons unfiltered by the pathspec.

**REQ-porcelain-log-revision-set** (behavior): Revision-set enumeration
selectors MUST resolve into explicit positive or negative starting tips:
all-references lists `refs/` and `HEAD` (plus other worktrees' `HEAD`s
unless single-worktree scope is selected); branch, tag and remote
selectors list `refs/heads/`, `refs/tags/` and `refs/remotes/` filtered
by an optional sub-prefix pattern; glob selectors match `refs/`-prefixed
patterns (appending `/*` when `?`, `*` and `[` are absent); reflog
selectors add non-zero old and new object ids of reference history
entries (reporting pruned objects as notices); and alternate-refs
selectors add tips advertised under `core.alternateRefsCommand` and
`core.alternateRefsPrefixes`.

**REQ-porcelain-log-revision-exclusions** (behavior): Reference-name exclusion
patterns MUST apply case-sensitive wildmatch without pathname mode to
drop matching full reference names from an enumeration selector, while
hidden-ref exclusion (`fetch`, `receive` or `uploadpack`) drops names
hidden by that section's `hideRefs` configuration from all-references or
glob selectors, rejecting invalid sections or incompatible selector
combinations as invalid porcelain options.

**REQ-porcelain-log-ignore-missing** (behavior): Ignore-missing mode MUST omit
a revision operand, range endpoint or enumerated tip whose object is
absent rather than failing, retaining errors for every other cause.

**REQ-porcelain-log-tips** (behavior): An enumerated or supplied tip MUST be
peeled through tags to its target object, a commit becoming a positive
or negative walk tip and a tree or blob tip being ignored unless object
enumeration is requested, retaining the operand spelling as the commit's
source attribution.

**REQ-porcelain-log-filter-options** (behavior): History filter options MUST
map author, committer, commit-message and reflog-message pattern lists,
all-match, invert-match, case-folding and regex engine selection
([regular expressions](../contracts/regex.md), with `grep.patternType`
and `grep.extendedRegexp` resolved under REQ-grep-config) to
REQ-revision-walk-message-text through REQ-revision-walk-message-engines, numeric minimum and
maximum parent bounds to REQ-revision-walk-parent-bounds, symmetric side filters
and patch-equivalence selection to REQ-revision-walk-side-filters and
REQ-revision-walk-patch-equivalence, oldest-commit limit to REQ-revision-walk-oldest-count and
maximal-only filtering to REQ-revision-walk-maximal-only, surfacing
REQ-revision-walk-options-first refusals before reads.

**REQ-porcelain-log-no-walk** (behavior): No-walk mode (`sorted` or `unsorted`)
MUST select REQ-revision-walk-no-walk over the supplied tips without parent
traversal.

**REQ-porcelain-log-reflog-walk** (behavior): Reference-history walk mode MUST
traverse reflog entries for each positive operand under
REQ-revision-walk-reflog-start, dropping operands with no history, refusing
negative tips, ranges, side filters, patch-equivalence options,
ancestry-path and reverse ordering as invalid porcelain options, and
returning each entry's structured reflog record alongside its commit.

**REQ-porcelain-log-merge** (behavior): Conflict-history walk mode MUST start
the walk at `HEAD` and at the first present of `MERGE_HEAD`,
`CHERRY_PICK_HEAD`, `REVERT_HEAD` and `REBASE_HEAD`, exclude their merge
bases as negative tips, mark `HEAD`'s side left, and restrict the
pathspec to conflicted index paths matching any supplied pathspec (an
empty conflicted set leaving no path limit), refusing an absent `HEAD`
or absent conflict head as porcelain precondition failed.

**REQ-porcelain-log-source** (behavior): Source-tip tracking MUST record on
each walked commit record the spelling of the starting operand or
enumerated reference through which traversal first reached it.

**REQ-porcelain-log-signature** (behavior): Signature verification on walked
commits, when enabled by explicit option or `log.showSignature`, MUST
verify each selected commit's signature through REQ-signature-verify-input and
each `mergetag` header through REQ-signature-mergetag, returning structured
commit-signature and mergetag-verification records (including parent
index, tag name, target match status and verifier result) without
prose formatting.

**REQ-porcelain-log-line-ranges** (behavior): Line-range history specifications
MUST require a single positive starting commit, resolve each range's
file path against that commit's tree, resolve start and end bounds from
1-based line numbers, newline-mode extended regular expressions
([regular expressions](../contracts/regex.md)) or signed line offsets,
swap reversed bounds, clamp to file length, and resolve function-name
selectors from the first matching function header line through the line
before the next function header under the file's diff driver, refusing
accompanying pathspecs, invalid bounds, lines past EOF or unmatched
expressions as invalid porcelain options.

**REQ-porcelain-log-line-history** (behavior): Line-range history MUST walk
from the newest commit, map tracked line ranges to each parent through
the line difference between parent and child file content, select a
commit exactly when a tracked range changed, simplify a merge to the
first parent (only the first parent in first-parent mode) that leaves
every tracked range unchanged, record simplified parent ancestry, and
return for each selected commit the structured mapped ranges and patch
hunks touching those ranges, refusing incompatible full-diff options as
invalid porcelain options.

**REQ-porcelain-rev-list-count** (behavior): Commit-count aggregation MUST
return structured integer counts of selected non-boundary commits
(total, left/right side counts when symmetric side tracking is enabled,
and non-equivalent vs patch-equivalent counts when patch-equivalence
marking is enabled).

**REQ-porcelain-rev-list-disk-usage** (behavior): Disk-usage aggregation MUST
return the exact integer byte sum of the selected objects' stored on-disk
sizes in the object store.

**REQ-porcelain-log-follow** (behavior): Single-path rename following, when
enabled explicitly or by `log.follow` for a single literal path, MUST
select REQ-revision-walk-follow-inputs through REQ-revision-walk-follow-native and require
exactly one path, preserving independent first-parent and merge
parent-comparison choices rather than silently falling back to
fixed-path history.

> History and inspection queries are read-only and carry no
> changing-operation guarantee.

## Diff

**REQ-porcelain-diff-compose** (behavior): Diff MUST compare two trees, a
tree with the index under REQ-status-staged, the index with worktree files
under REQ-status-unstaged, two blobs, or two standalone paths outside any
repository, returning structured comparison records, file/directory
statistics, whitespace findings and uncolored patch bytes from
[compare.md](../trees/compare.md) and [patches.md](../trees/patches.md),
changing no repository state except the explicit metadata refresh below.

**REQ-porcelain-diff-merge-base** (behavior): Merge-base comparison mode MUST
replace the first tree operand with the unique merge base of the two
tree operands (or of the tree operand and `HEAD` for an index or
worktree comparison), refusing zero or multiple merge bases as porcelain
precondition failed, whereas symmetric three-dot comparison uses the
first merge base of A and B against B and records multiple merge bases
as a notice.

**REQ-porcelain-diff-stages** (behavior): An index-to-worktree comparison MUST
report each conflicted path under REQ-status-conflicted with its unmerged
conflict entry and compare the selected index stage (stage two by
default, or explicit stage one, two or three) against the worktree file
when that stage is present.

**REQ-porcelain-diff-intent-to-add** (behavior): Diff MUST treat an
intent-to-add entry as absent from the index (appearing as an addition
in an index-to-worktree comparison and omitted from a tree-to-index
comparison) unless intent-to-add index visibility is explicitly enabled,
which treats the entry's empty blob as present in the index.

**REQ-porcelain-diff-refresh** (behavior): With `diff.autoRefreshIndex`
(default true), index-to-worktree diff MUST omit entries whose sides
have equal modes, sizes and bytes and, when any stat-dirty clean entry
was observed, refresh those cached file metadata entries in the index
through an explicit refresh step that leaves unmerged entries and staged
content untouched, performing no index write when the setting is false.

**REQ-porcelain-diff-ignore-submodules** (behavior): Diff MUST resolve each
submodule's ignore level (`all`, `dirty`, `untracked` or `none`) from
explicit option ahead of `submodule.<name>.ignore`, the `.gitmodules`
declaration's `ignore`, `diff.ignoreSubmodules`, then default
`untracked`, filtering all submodule changes for `all`, worktree changes
for `dirty`, untracked-only dirtiness for `untracked` and nothing for
`none` under REQ-submodule-status.

**REQ-porcelain-diff-no-index** (behavior): Standalone path comparison without
a repository MUST compare two inputs (regular files, symbolic links,
caller-supplied byte streams of mode `100644`, absent sides or directory
trees): directories pair entries other than `.` and `..` in
unsigned-byte name order recursively, a file paired with a directory
reports the file's deletion/addition alongside the directory's
addition/deletion, optional path-prefix filters restrict directory
traversal, and swap mode exchanges old and new sides.

**REQ-porcelain-diff-config** (behavior, refines REQ-config-core): Compatibility
diff translation MUST resolve `diff.relative`, `diff.ignoreSubmodules`
and `diff.autoRefreshIndex` together with the comparison, line-diff and
patch configuration keys of [compare.md](../trees/compare.md),
[lines.md](../trees/lines.md) and [patches.md](../trees/patches.md).

## Last-modified

**REQ-porcelain-last-modified** (behavior): Last-modified attribution MUST
accept one positive commit revision (`HEAD` by default), optional
excluded revisions, a pathspec, maximum tree-descent depth (default 0,
or unbounded recursive descent) and whether tree entries are retained
alongside leaf entries (refusing multiple positive revisions or a
non-commit target as invalid porcelain options), enumerate matching tree
entries at the starting commit, walk commits in default traversal order
while passing each unattributed path to the first parent in stored parent
order whose tree holds the identical entry at that path, attribute each path
to the first commit at which no parent holds the same entry (or to the walk
boundary commit with boundary status marked true), and return structured
path-to-commit attribution records.

> Attributions group naturally by commit in traversal order; within a
> single commit, path order is canonicalized rather than depending on
> internal hash-table iteration order.

## Removing and moving paths

**REQ-porcelain-rm-select** (behavior): Path removal (`rm`) MUST select tracked
index paths by pathspec, require explicit recursive permission for
directory matches and report unmatched pathspec items as porcelain
precondition failed unless ignore-unmatch is enabled, respecting sparse
scope unless sparse-entry inclusion is explicitly enabled.

**REQ-porcelain-rm-check** (behavior): Nonforced removal MUST refuse a present
ordinary file when its index entry differs from `HEAD` or its worktree
file differs from the index, while index-only (`cached`) removal refuses
only when the index differs from both `HEAD` and the worktree file,
exempting intent-to-add entries from that index-only refusal and
treating an unborn `HEAD` as different from every entry.

**REQ-porcelain-rm-missing** (behavior): Removal's local-change check MUST
admit already missing files, non-submodule entries replaced by
directories, and ordinary unmerged entries under native rules, with
populated submodules retaining their separate history-loss and dirtiness
checks.

**REQ-porcelain-rm-compose** (behavior): Removal MUST check the complete
selection before changing paths, return the checked selection without
mutation in dry-run mode, and otherwise remove selected worktree files
directly through the confined file tree (unless index-only mode is selected)
using REQ-filesystem-remove-moment and REQ-filesystem-durable before performing the
atomic index removal, returning structured removed and retained path
lists.

**REQ-porcelain-rm-submodule** (behavior): Submodule removal MUST use the
submodule lifecycle checks and, for non-cached removal, REQ-submodule-absorb
before REQ-submodule-remove, preserving child repositories and staging
declaration edits through those operations, with index-only removal
instead using REQ-submodule-remove-cached without absorption or depopulation.

**REQ-porcelain-mv-check** (behavior): Moving paths (`mv`) MUST require a
tracked unconflicted source, existing destination parent and distinct
unambiguous target, refuse moving a directory into itself or onto an
existing directory destination, and refuse an existing file destination
unless force overwrite authorizes replacement of a regular file or
symbolic link.

**REQ-porcelain-mv-options** (behavior): Move options MUST support skipping
per-move precondition failures (including absent/untracked sources,
occupied destinations without force, and definitely unchanged failed
file renames), retaining skipped paths with structured reasons and
succeeding unchanged when all moves are skipped, and dry-run mode
returning checked moves without file or index changes, with neither
option bypassing path-confinement safety checks or suppressing an
unknown or partially changed outcome.

**REQ-porcelain-mv-compose** (behavior): Move MUST expand directory moves into
their tracked entry renames, exclude skipped moves and return before
changes on dry run, otherwise move each file or directory through the
file-tree rename operation before publishing corresponding index
changes, preserving staged content ids rather than staging unstaged file
content, and leave `HEAD` unchanged.

**REQ-porcelain-mv-submodule** (behavior): Submodule move MUST compose
REQ-submodule-move and its admission and location-link rules, preserving
in-place child storage under REQ-submodule-move-inplace or repairing absorbed
links under REQ-submodule-move-links, with declaration edits and parent index
publication performed by that lifecycle operation.

**REQ-porcelain-mv-index-only** (behavior): An explicitly index-only move
MUST rename selected index entries without touching worktree files, with
sparse moves selecting file and index effects under explicit sparse
permission and skip-worktree membership rather than interpreting an
absent sparse file as an untracked source.

**REQ-porcelain-path-guarantees** (invariant): Removal and move MUST execute
in ordered phases over file removals or renames and atomic index
replacements, with preflight refusal before any mutation and each
applied path reported on a later storage failure, without a whole-batch
rollback promise.

**REQ-porcelain-submodule-path-guarantees** (invariant): Submodule removal and
move MUST retain REQ-submodule-absorb-guarantee, REQ-submodule-remove-guarantee and
REQ-submodule-move-guarantee for their selected steps, reporting absorption,
depopulation or relocation, declaration and link edits and index
publication separately, with index-only removal atomic over the index.

> Native Git exposes no general index-only move flag; index-only
> movement is a direct library option and also occurs within directory
> and sparse moves.

## Endings and conformance

**REQ-porcelain-outcomes** (behavior): Each composition MUST end only in
its complete, unchanged, planned or dependency-stopped result, invalid
porcelain options, porcelain precondition failed, cancelled, or an error
of a named required dependency, retaining its cause and data rather than
inventing a generic failure, with a refining composition contract naming
any additional operation-specific error kinds and their exclusive
causes.

**REQ-porcelain-precedence** (behavior): Composition admission MUST reject
a missing or invalid required worktree first, initially invalid option
choices next, then already-raised cancellation before reads, preserving
dependency-specific input precedence and completing all operation
preconditions before the first changing step unless an explicit phase
places a check after an earlier completed step, as integration after
fetch or worktree cleanup after stash publication.

**REQ-porcelain-live** (behavior): Each composition MUST return its
specified result when its finite inputs and preconditions pass, its
selected operations named above succeed, callbacks answer and
cancellation stays unraised: creation, transport, repository batches and
history, configuration edits, worktree attachment and submodule
lifecycle, checkout planning and application, index edits, merge or
sequence integration, operation-state withdrawal, file-tree listing and
writes, revision resolution and walks, object reads and commit/tag
construction, comparison, conversion and patch construction.

**REQ-porcelain-cancel** (behavior): Cancellation MUST stop before the next
nonessential step under the active dependency's guarantee, reporting
completed steps and any retained record or unknown outcome.

**REQ-porcelain-oracle** (behavior): For equivalent admitted inputs and
matching explicit options, completed compositions MUST leave the pinned
Git oracle's reference values, object ids, index entries, file content
and history entries, subject to the governing contracts' stated
differences and the composition boundaries described here.

> Oracles: clone across bare, mirror, branch, remote-name, depth,
> filter, no-checkout, separate-git-dir and submodule-recursion options;
> pull across rebase, fast-forward and autostash modes; switch/checkout
> across tracking, guess, detach and branch-creation modes; restore
> across source, staged/worktree and conflict-stage modes; clean across
> dry-run, directories, ignore modes, exclude patterns and force levels;
> every reset mode and path reset; branch creation, deletion, rename,
> copy and upstream edits; lightweight, annotated and signed tags and
> filtered/sorted reference listings; commit-history and object queries
> across walk filters, line ranges, signature verification and patches;
> diff across merge-base, standalone no-index, conflict stages and
> submodule-ignore modes; last-modified path attributions; path removal
> across index-only, recursive and force modes; and path moves across
> force and sparse modes. Compare persisted state and structured
> attributes, not CLI diagnostic text.
