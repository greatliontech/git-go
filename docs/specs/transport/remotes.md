# References and remotes

Remote selection and reference mapping compose over the
[clients](clients.md) (transport peers) and narrow `object` and
`reference` capabilities without requiring an assembled
repository (whose object and reference views satisfy
them).
Fetching composes listing, pure mapping, pack/object
receipt, classification and reference-batch application.
Pushing executes either
explicit typed per-reference compare-and-swap commands directly in one
`receive-pack` exchange or refspec-derived push plans that compile down to
those typed commands.

The refspec string grammar and pure mapper live in `syntax/refspec`,
`.gitconfig` remote stanza translation lives in `config/remote`, ambient
environment inputs live in `host`, and full repository clone setup lives
in `porcelain/clone`, while caller-computed intents and replacement
policies use the core `transport` coordination and application machinery
directly.

[References](../references/store.md) governs names and expectations;
[repository batches](../repository/assembly.md) govern target checks,
history and checked-out protection. Classification uses
[ancestry](../revisions/ancestry.md) through the receiving quarantine composite reader.
[Operations](../contracts/operations.md) governs per-candidate outcomes.

## Terminology

**refspec** (term): a fetch- or push-mode value with source,
destination when present, force mark, negative mark and optional
single-wildcard mapping; push additionally has the matching form.

**remote** (term): a name when supplied, ordered fetch URLs and push
URLs, ordered fetch and push refspecs, tag option, prune and prune-tags
choices, promisor identity and filter, and mirror choice, together
with ordered server options, negotiation restrictions and inclusions,
skip-fetch-all and follow-remote-HEAD choices, and each address's origin
for URL policy.

**fetch plan** (term): immutable data in two stages: selected source
names and ids, intended destinations and wants before transfer; then
each candidate's old and new values, classification and reasons after
receipt and any tag backfill. The final stage also carries boundary,
promisor and publication inputs, selected symbolic remote-HEAD changes, notices
and optional FETCH_HEAD records. Applicable plans retain their publication
dependencies; dry-run plans with discarded staging are descriptive results.

**push plan** (term): immutable data mapping local sources to remote
names, with old remote values, new values or deletions, local refusals,
force and lease evidence, and the resulting client commands.

**change kind** (term): new for creation, fast-forward for advancing
visible commit ancestry, forced for an admitted replacement that is
not a fast-forward, refused for an inadmissible candidate, unchanged
for equal values, pruned for a selected stale destination deletion, or
symbolic for creating or changing a symbolic remote-HEAD target.
Shallow-root refusal is refused with shallow update refused as its
reason, distinct from ancestry or tag-replacement refusal.

**effective candidate** (term): a candidate selected by an explicit direct
reference-transfer intent or by the caller's effective refspecs, including
configured defaults and explicit tag selection, rather than solely by automatic
tag following. Every direct intent participates in whole-plan refusal; an
automatically followed diagnostic tag is not effective unless separately selected.

**FETCH_HEAD record** (term): data for one fetched source reference:
its id, whether it is for merging, source name and description, and
secret-free remote address; not a reference-store update or a file.

**invalid refspec** (term): the error kind whose cause is a refspec
outside the fetch or push grammar, carrying its bytes, mode and field.

**invalid remote plan** (term): the error kind whose cause is an
unknown default mode, contradictory options, absent required remote
selection, ambiguous or unmatched explicit source or destination,
conflicting destination mappings, invalid direct intent operands or replacement
choices, application of a descriptive plan without retained publication inputs,
or missing tracking context needed
to choose a default or lease; fetching into a checked-out branch
without the explicit override is also such an input error, even if its
value is unchanged.

**remote change refused** (term): the error kind whose cause is an
individual candidate violating the stated local replacement, lease or
force-if-includes rules, with the candidate and refusal reason as data.

**remote application refused** (term): the error kind whose cause is a
local refusal stopping an atomic fetch's whole reference application,
or one or more local push refusals, retaining every candidate and
reason and any independently applied push changes; ordinary fetch
classification refusals alone do not cause this operation error.

## Refspec values and pure mapping

**REQ-remote-policy-boundary** (structural): Refspec grammar, shorthand matching,
Git replacement classification, automatic tag/remote-HEAD selection, native
pruning inference, tracking defaults and history-message templates MUST apply
only under the selected Git mapping policy, with direct plans reusing validation,
private receipt, guarded publication and effect reporting without acquiring
those implicit choices.

**REQ-remote-construct** (structural): Reference mappings MUST be directly
constructible from typed source and destination selections (including
explicit `refs/tags/<name>:refs/tags/<name>` tag mappings), force and
exclusion choices, matching mode and wildcard-capture mappings without
refspec text.

**REQ-remote-operand-kinds** (invariant): Literal names, ids, revision
expressions and absent destinations MUST remain distinct values.

**REQ-remote-parser-model** (behavior): The parser MUST yield the same
semantic model, retaining its spelling only as provenance.

**REQ-remote-mapping-construction** (behavior): Mapping MUST accept either
construction route with identical semantic validation.

**REQ-remote-parse** (behavior): Parsing MUST yield an inspectable refspec
without repository, network or configuration access, using the
supplied hash format and fetch or push mode.

**REQ-remote-parse-invalid** (behavior): A refspec outside its selected
grammar MUST fail parsing as invalid refspec, carrying its bytes, mode
and offending field, before mapping or dependency access.

**REQ-remote-grammar** (wire): Refspec parsing MUST follow native Git's
refspec grammar: optional leading + or ^, source and optional final
colon plus destination, @ as HEAD, with ^ admitting no destination,
empty source or exact full hexadecimal id and with + and ^ mutually
exclusive.

**REQ-remote-wildcard** (wire): A patterned refspec MUST have exactly one
asterisk on each side when a destination is present, allowing it
within a component and matching the same intervening bytes including
slashes, with a source-only pattern accepted for a negative refspec
or push but not a positive fetch refspec.

**REQ-remote-fetch-forms** (wire): A fetch refspec MUST admit an empty
source as HEAD, a full hexadecimal source id, and an absent or empty
destination as no explicit local update, with other source and
destination spellings satisfying Git's one-level refspec-name grammar.

**REQ-remote-push-forms** (wire): A push refspec MUST admit : and +: as
matching branches, :destination as deletion, a nonpattern revision
expression as source with an explicit destination, and source alone
as a same-name mapping only for a valid refspec-name spelling, refusing
an explicit empty destination except in the matching form.

**REQ-remote-negative** (behavior): Mapping MUST retain sources selected
by at least one positive refspec and no negative refspec, independent
of negative-refspec order, applying exclusion to source names before
creating destination updates or pruning candidates.

**REQ-remote-map** (behavior): Mapping MUST be a pure function of supplied
listings, directly constructed or parsed mapping selections and resolved
selection values, returning
source-to-destination candidates with provenance and force marks,
without reading a repository or contacting a remote.

**REQ-remote-fetch-match** (behavior): Fetch mapping MUST treat an empty
explicit source as `HEAD`, accept an exact full hexadecimal source id directly,
expand wildcard refspecs against non-peeled remote references (omitting any
candidate whose expanded destination names an existing local symbolic
reference), match an explicit non-hex source to the first highest-precedence
remote reference among `<name>`, `refs/<name>`, `refs/tags/<name>`,
`refs/heads/<name>`, `refs/remotes/<name>` and `refs/remotes/<name>/HEAD`, and
qualify a nonempty destination `<dst>` as `<dst>` when starting with `refs/`,
`refs/<dst>` when starting with `heads/`, `tags/` or `remotes/`, and
`refs/heads/<dst>` otherwise, reporting an unmatched explicit source as invalid
remote plan while an unmatched wildcard contributes no candidate.

**REQ-remote-push-match** (behavior): Push mapping MUST match explicit `<src>`
and `<dst>` shorthands against `<name>`, `refs/<name>`, `refs/tags/<name>`,
`refs/heads/<name>`, `refs/remotes/<name>` and `refs/remotes/<name>/HEAD` —
treating matches outside `refs/heads/` and `refs/tags/` not spelled in full
(`refs/...`) or from the top level beneath `refs/` (such as `remotes/...`) as
weak so a unique strong match wins over weak matches while multiple strong
matches (or multiple weak matches with no strong match) fail as invalid remote
plan — resolve an omitted `<dst>` by dereferencing the matched local `<src>`
reference to its final target reference name and using that name as `<dst>`
(requiring `<src>` to be a local reference and, when `<src>` is symbolic,
requiring its resolved target name to start with `refs/heads/`), and for
an unmatched explicit `<dst>` create `<dst>` when starting with `refs/`, fail
for a deletion, and otherwise infer `refs/heads/<dst>` or `refs/tags/<dst>`
when the resolved local source lies under `refs/heads/` or `refs/tags/`
respectively, refusing ambiguity or an uninferable unqualified destination as
invalid remote plan.

**REQ-remote-expression-source** (behavior): A non-name push source MUST
be resolved through the supplied
[expression inputs](../revisions/expressions.md) before pure mapping,
retaining expression errors and form restrictions without granting
mapping implicit object or history access.

**REQ-remote-map-conflict** (behavior): Candidates for one destination
MUST coalesce when they name the same new value, retaining source
provenance and an effective force mark if any selected mapping forces,
and fail as invalid remote plan when their requested new values differ.

**REQ-remote-map-names** (behavior): A mapped stored destination MUST
satisfy the reference store's name contract, failing with invalid name
before application when a parsed shorthand cannot become a valid name.

> A FETCH_HEAD-only refspec has no explicit destination. Like Git, a
> separately supplied opportunistic refmap can still update its remote
> tracking copy. Supplying an empty refmap disables that extra mapping.

## Remote and configuration values

**REQ-remote-values** (structural): Clients and planning MUST accept
directly constructed pure typed remote and option records with plain
scalar toggles and bounds (REQ-architecture-plain-options, paired with
explicit default-options constructors), narrow `object` and `reference`
capabilities, URL rewrite rules, credentials-in-URL policies, and
promisor acceptance callbacks, and return typed domain proposals without
requiring configuration files, `config/*` imports, repository directories,
an assembled repository, or a configured remote.

**REQ-remote-config** (behavior): Like-git translation MUST resolve
`remote.<name>.url`, `pushurl`, `fetch`, `push`, `tagOpt`, `prune`, `pruneTags`,
`promisor`, `partialclonefilter`, `mirror`, `serverOption`,
`negotiationRestrict`, `negotiationInclude`, `skipFetchAll`,
`skipDefaultUpdate`, `followRemoteHEAD`, `vcs`, `proxy`, `proxyAuthMethod`,
`advertisedAs` and `token` from the
[configuration](../repository/configuration.md) into pure typed remote
options, preserving order and
origins and using the actual remote name in place of `<name>`, with
`skipDefaultUpdate` a synonym of `skipFetchAll` and the last occurrence
of either deciding that value, an empty `url` or `pushurl` clearing the
values read before it, and `advertisedAs` retained as information only.

**REQ-remote-lookup-order** (behavior): Like-git resolution of a remote
operand MUST take a configured remote with a url or pushurl, otherwise,
for a name without directory separators that is not `.` or `..`, the
repository's `remotes/<name>` file, otherwise its `branches/<name>`
file, and otherwise treat the operand as a URL with no name, reading
the legacy files only when the operation has a repository and
delivering a deprecation notice when one is used.

**REQ-remote-remotes-file** (wire): A `remotes/<name>` file MUST be read
as LF-terminated lines with trailing whitespace removed, `URL:` adding
a fetch and push URL, `Push:` a push refspec and `Pull:` a fetch
refspec, each value after the prefix with leading spaces removed, and
any other line ignored.

**REQ-remote-branches-file** (wire): A `branches/<name>` file MUST be read
from its first line with surrounding whitespace removed as
`<url>[#<head>]`, an empty line denoting no remote, `<head>` defaulting
to the configured default branch name, yielding that URL, the fetch
refspec `refs/heads/<head>:refs/heads/<name>` without force, the push
refspec `HEAD:refs/heads/<head>` and automatic tag following.

**REQ-remote-credentials-in-url** (behavior): Resolving a remote MUST
check each fetch URL under `transfer.credentialsInUrl`: allow, the
default, checks nothing; warn delivers a notice for a URL that
normalises with a password component; die fails as invalid
configuration for it; another value fails as invalid configuration;
with the password replaced by `<redacted>` in the notice or error and
push URLs not checked.

**REQ-remote-vcs** (behavior): A remote with `remote.<name>.vcs` translated by compatibility MUST
select the program-form remote helper `git-remote-<vcs>` for every URL
of that remote in the carrier set's selection, an explicit
`<helper>::` prefix on the URL taking precedence over the setting.

**REQ-remote-promisor-settings** (behavior): Like-git translation MUST
supply `promisor.acceptFromServer`, `promisor.acceptFromServerUrl`,
`promisor.checkFields` and `promisor.storeFields` to promisor
acceptance in [clients](clients.md), and the configured promisor
remotes to promised-object retrieval with the remotes accepted in the
current exchange tried first in configuration order, then the others
in configuration order, each asked for every id still missing.

**REQ-remote-promisor-edits** (behavior): A like-git fetch sequence whose
acceptance returns proposed configuration edits MUST hand them to the
composing porcelain and continue to pack receipt only once it has
applied them as atomic configuration edits, treating a failed edit as
the fetch's failure, so that no promised-object retrieval relies on an
unrecorded remote.

**REQ-remote-partial-register** (behavior): A like-git fetch with an object
filter from a remote that is not a promisor remote MUST, after a
successful fetch, propose `remote.<name>.promisor=true`,
`remote.<name>.partialclonefilter=<spelling>` with the filter's
spelling, `auto` kept as `auto`, and the repository's partial-clone
extension, for the composition to apply, and leave an existing
partialclonefilter unchanged.

**REQ-remote-rewrite** (behavior): URL translation MUST apply the longest
matching `url.<base>.insteadOf` prefix, and for push the longest matching
`url.<base>.pushInsteadOf` prefix when no explicit pushurl exists, following Git's
rewrite order and first-configured tie choice while retaining indirect
URL provenance for carrier policy.

**REQ-remote-urls** (behavior): Fetch selection MUST use the first fetch
URL, while push selection uses all push URLs if present, otherwise all
fetch URLs, returning separate destination results with no implied
cross-remote transaction.

**REQ-remote-select** (behavior): Like-git remote selection MUST prefer
an explicit remote, otherwise the current branch's remote for fetch
and `branch.<name>.pushRemote` then `remote.pushDefault` then `branch.<name>.remote` for
push, falling back to the only remote or `origin` as Git does, with
`branch.<name>.remote=.` denoting the local repository.

**REQ-remote-tracking** (behavior): Compatibility translation MUST supply the existing
tracking information value from `branch.<name>.remote` and `merge`, fetch
refspecs, `pushRemote`, `remote.pushDefault` and push defaults, preserving
absent or ambiguous tracking rather than inventing an upstream.

**REQ-remote-options** (behavior): Like-git translation MUST apply explicit
options ahead of remote settings ahead of `fetch.prune`, `fetch.pruneTags`,
`fetch.negotiationAlgorithm` and push settings, translating invalid
typed values as invalid configuration before client operations.

**REQ-remote-server-options** (behavior): Compatibility translation MUST use
explicit typed server-option values on the request in order when
supplied, otherwise `remote.<name>.serverOption` in configuration order
with an empty value clearing earlier values, supplying the result to
listing and fetch.

**REQ-remote-negotiation-options** (behavior): Compatibility translation MUST
resolve `remote.<name>.negotiationRestrict` and
`remote.<name>.negotiationInclude` as native Git's ordered reference, id
and glob selections, with empty configuration values clearing earlier
entries and explicit typed negotiation-restriction and
negotiation-inclusion selections on the request replacing their
respective configured defaults, yielding restricted algorithm seeds and
independently unconditional included tips.

**REQ-remote-negotiation-default** (behavior): In compatibility translation, an absent or default
`fetch.negotiationAlgorithm` MUST resolve to consecutive, or skipping
when `feature.experimental` is true, with consecutive, skipping and
noop otherwise preserving their explicit selection.

**REQ-remote-push-negotiation** (behavior): Compatibility translation MUST pass
`push.negotiate`, false by default, as the push client's common-object
negotiation choice, applying the remote's negotiation restrictions and
inclusions and using the pushed nondeleted tips when no restriction
was supplied, without enabling local fetch-on-miss or publication.

**REQ-remote-no-config-write** (invariant): Planning and applying remote
changes MUST write no configuration, with explicit upstream-tracking
options and `push.autoSetupRemote` returned as proposed tracking changes
for an explicit configuration edit.

**REQ-remote-promised-fetch** (behavior): Repository retrieval of promised
objects MUST use an explicit by-id fetch from the caller-selected
promisor remote, retaining promisor provenance and publication checks,
with fetch-on-miss enabled only by the caller or like-git assembly and
an unanswered requested id reported as fetch incomplete.

## Fetch planning and classification

**REQ-remote-fetch-sequence** (behavior): Fetch composition MUST bootstrap
from a configured bundle list once per fetch operation when the Git composition selects
REQ-transport-client-bundle-fetch, otherwise only when explicitly requested, then list where
needed, map sources, return planned wants, fetch into an
unpublished quarantine store, classify through that quarantine store over the store,
complete any needed tag backfill and then apply only on the caller's
request.

**REQ-remote-fetch-refmap** (behavior): Like-git planning MUST use explicit
fetch operands for selection when supplied, otherwise configured fetch
refspecs, and use the supplied refmap or configured fetch mapping for
opportunistic tracking updates of fetched operands as Git does.

**REQ-remote-fetch-old** (behavior): Classification MUST retain the local
destination values and resolved names against which it was computed,
for use as application expectations rather than rereading them as
permission to overwrite a later writer.

**REQ-remote-fetch-equal** (behavior): After fetch-wide protection and
shallow-root checks pass, an equal old and new value MUST classify
unchanged before ancestry or force decisions.

**REQ-remote-fetch-new** (behavior): An absent destination with an admitted
target MUST classify new, subject to branch target typing even when
force was selected.

**REQ-remote-fetch-tags** (behavior): An existing destination under
refs/tags/ with an admitted different value MUST classify refused
without force and forced with force, independently of the source
namespace, object type or ancestry of its peeled targets.

**REQ-remote-fetch-ancestry** (behavior): A nontag replacement with an
admitted target whose old and new objects peel to commits MUST classify
fast-forward when the old commit is an ancestor of the new under the
quarantine composite reader's effective boundary, otherwise forced when forced and refused
otherwise, preserving any promised-cut evidence used by that decision.

**REQ-remote-fetch-noncommit** (behavior): A nontag candidate not
shallow-refused for which either old or new value does not peel to a
commit MUST follow Git's storing-ref path, classifying a replacement
forced without requiring the force option outside refs/heads/, while a
branch new value that is not a commit is refused regardless of force.

**REQ-remote-fetch-protection** (behavior): Planning a fetch into any
checked-out branch MUST fail the whole fetch as invalid remote plan
before transfer or pruning, even for an unchanged value, unless the
caller enabled the typed checked-out-branch override option matching the
repository batch's override, with the final batch check still
applicable.

**REQ-remote-fetch-shallow** (behavior): A source reported shallow update
refused by the client MUST yield refused candidates with that reason
and no FETCH_HEAD row or destination update, without authorizing its
new roots or unpublished history by applying the plan; update-shallow
permission instead uses REQ-transport-client-fetch-boundary for the admitted roots.

**REQ-remote-tag-selection** (behavior): Tag selection MUST support disabled
tag following, all-tags mapping (`refs/tags/*:refs/tags/*` without implying
force), and default automatic tag following that runs only when a selected
refspec has a nonempty destination and selects missing tags whose peeled target
id or tag object id is held locally or among the selected fetch tip ids (with a
lightweight tag checked by its own target id, skipping duplicate remote tag
names and tags already present locally or queued by earlier mappings, and
reevaluating after receipt rather than based on an unfetched ancestry guess),
with compatibility
translation mapping `remote.<name>.tagOpt` values `--no-tags` and `--tags`
into the disabled and all-tags modes and explicit request options taking
precedence.

**REQ-remote-moved-tag** (behavior): A changed existing tag encountered
by automatic following MUST appear as a refused diagnostic candidate
without an update or new want, distinguished from an effective
candidate but not making an otherwise successful fetch fail.

**REQ-remote-tag-backfill** (behavior): An eligible annotated tag whose
object was omitted by include-tag, including when include-tag is
unavailable, MUST add a backfill want into the same unpublished
receiving quarantine store before classification is final, using the negotiated
tag id and no intermediate publication.

**REQ-remote-follow-head-mode** (behavior): Compatibility translation MUST resolve
`remote.<name>.followRemoteHEAD` ahead of `fetch.followRemoteHEAD`, otherwise
create, admitting create, warn, always and never, with the per-remote
warn-if-not-branch form selecting warn with that branch exempted from
the mismatch notice.

**REQ-remote-follow-head** (behavior): Fetch with a named remote's default
refspecs outside the bare-mirror case MUST plan its remote-HEAD
symbolic change from Git's unique remote HEAD selection: create and
warn create only when absent, always also replaces an existing value,
and never makes no change;
the target is refs/remotes/name/branch and the destination
refs/remotes/name/HEAD, with no change when HEAD is missing or
ambiguous or the tracking target is unavailable after eligible updates.

**REQ-remote-follow-head-notice** (behavior): Warn mode MUST retain a
notice in the plan and deliver it as an event when the existing
`refs/remotes/<r>/HEAD` is a direct (non-symbolic) reference with a nonempty
value or a symbolic reference under `refs/remotes/<r>/` naming a branch other
than the remote's HEAD branch, and for no other existing value, unless
`warn-if-not-branch` exempts that remote branch, without changing the
existing value outside the bare-mirror case or failing the fetch for
the notice.

**REQ-remote-follow-head-mirror** (behavior): A bare mirror using its
default refspecs and any mode except never MUST instead plan HEAD
symbolic to the selected refs/heads/branch, permitting replacement
even under create or warn as Git does, under the same repository
batch expectations and protection rules.

**REQ-remote-prune** (behavior): Pruning MUST delete only local
destinations covered by the effective positive mappings whose
corresponding nonexcluded remote sources are absent, preserving names
outside those mappings and symbolic tracking names Git excludes.

**REQ-remote-prune-tags** (behavior): Prune-tags MUST add the
refs/tags/*:refs/tags/* mapping for fetch and, when pruning is enabled,
tag deletion, without pruning automatically followed tags otherwise
or overriding the independent force requirement for moved tags.

**REQ-remote-fetch-head** (behavior): Fetch planning MUST return one
FETCH_HEAD record per selected fetched source not shallow-refused,
with Git's for-merge selection from explicit operands or branch merge
tracking, retaining not-for-merge for other rows and marking noncommit
merge candidates not-for-merge as Git does.

**REQ-remote-fetch-head-format** (wire): Rendering FETCH_HEAD data MUST
use full-id, TAB, an empty field for merging or not-for-merge, TAB,
Git's source description and LF, with merge rows before not-for-merge
rows and stable order within each group: branch 'name' of URL for
refs/heads/, tag 'name' of URL for refs/tags/, remote-tracking branch
'name' of URL for refs/remotes/, 'full-name' of URL for other names,
and URL alone for HEAD, removing URL secrets, then trailing slashes,
then a trailing .git when the remaining address exceeds five bytes,
and rendering each LF within the URL as the two bytes backslash and n.

**REQ-remote-fetch-dry** (behavior): Dry-run fetch MUST perform receipt,
backfill and classification in its private quarantine store, then discard it,
returning a descriptive final plan without retained publication inputs or
implicit permission to apply it, without changing objects, boundary, marks,
references, the remote HEAD, history or FETCH_HEAD in the receiving
repository.

> Git's dry run keeps the objects it downloaded and still creates
> `refs/remotes/<r>/HEAD` under its default follow mode; here a dry
> run changes nothing, a listed difference.

**REQ-remote-fetch-storage** (behavior): Compatibility translation MUST pass
an explicit plain boolean keep-pack option and `fetch.unpackLimit`
(otherwise `transfer.unpackLimit`, otherwise 100) to the receiving store
as the representation options of REQ-receive-pack-like-git-unpack-limit,
keep-pack publishing every non-empty received pack through the pack-publication
capability regardless of entry count and the unpack limit choosing between
individual object persistence below the threshold and pack publication at or above it.

**REQ-remote-forced-updates-setting** (behavior): Compatibility translation
MUST take an explicit typed forced-update-notice option when set,
otherwise `fetch.showForcedUpdates` (default true), as the choice
whether forced-update notices are delivered, with classification
computing ancestry and refusing an unforced non-fast-forward under every
value.

**REQ-remote-refetch-setting** (behavior): An enabled typed refetch option on
the fetch request MUST select the client refetch behavior of
REQ-transport-client-fetch-refetch and mark the resulting plan so post-fetch
maintenance can consolidate duplicate objects.

**REQ-remote-fetch-object-check-settings** (behavior): Compatibility translation MUST
select the receiving object check of REQ-transport-client-fetch-object-check from
`fetch.fsckObjects`, otherwise `transfer.fsckObjects`, otherwise off,
with `fetch.fsck.<msg-id>` values error, warn or ignore as severity
overrides, an unknown message id dropped with a notice, and
`fetch.fsck.skipList` as the skip set, never reading `fsck.*`.

## Applying fetch plans

**REQ-remote-apply-publish** (behavior): Applying a final fetch plan that
passes whole-plan refusal checks MUST promote its quarantine store
(via pack publication or individual object persistence from quarantine),
composing shallow-boundary store update and promisor
marking when required, before any
reference or repository batch installs a fetched target.

**REQ-remote-apply-default** (behavior): Non-atomic application MUST apply
each eligible destination change in its own repository batch in plan
order, retaining individual failures while allowing unrelated eligible
changes to proceed, returning success with per-change classifications
and per-candidate outcomes when only classification refusals occurred, whether
effective or automatically followed, and preserving a dependency
failure as the operation's ending when one occurred.

**REQ-remote-apply-atomic** (behavior): Atomic application MUST end as
remote application refused without publication or reference changes
when any effective candidate is refused, otherwise give all eligible
changes to one repository batch checked whole, retaining the reference
layout's actual atomic or per-reference application guarantee.

**REQ-remote-apply-refusals** (behavior): Each classified refusal MUST
retain a failed candidate outcome with shallow update refused for a
shallow-root refusal or remote change refused for a local rule,
retaining not-applied outcomes for candidates blocked by whole-plan
refusal and applied outcomes for completed or unchanged candidates.

**REQ-remote-apply-head** (behavior): Symbolic remote-HEAD changes MUST use
the planned stored value or absence as the expectation without
following that destination, after their target's admitted changes in
non-atomic mode or in the same atomic batch, retaining a skipped
change with a not-applied candidate outcome and reason if the target failed
to become available.

**REQ-remote-apply-expect** (invariant): Every applied change MUST use
the plan's observed destination value or absence as its expectation,
acting on its recorded resolved name without following it again.

**REQ-remote-history** (behavior): Direct fetch updates MUST carry supplied
identity and time through history policy, using a caller-supplied
per-update message override when provided and otherwise the resolved
action prefix plus `: ` plus Git's action (`fast-forward`,
`forced-update`, `updating tag`, `storing tag`, `storing head` or
`storing ref`, selecting the storing label from the source namespace),
and writing no entry for unchanged candidates.

**REQ-remote-history-prefix** (behavior): Fetch history composition MUST use
an explicit caller-supplied reflog action prefix when provided,
otherwise `GIT_REFLOG_ACTION` translated through `host` when nonempty,
and otherwise `fetch`, without synthesizing reflog messages from CLI
argument vectors.

**REQ-remote-history-head** (behavior): An applied symbolic remote-HEAD
change MUST use an explicit caller-supplied message when provided and
otherwise `fetch` as its history message under the repository's history
policy, without a colon suffix.

**REQ-remote-history-prune** (behavior): Pruned references MUST use an
explicit caller-supplied prune message when provided and otherwise
`fetch: prune` as the deletion history message, subject to the reference
layout's stated retention of history after deletion.

**REQ-remote-apply-guarantee** (invariant): Fetch application MUST apply
publication and reference changes in ordered phases, with each publish
and batch retaining its own guarantee, reporting published objects
left unreachable after a later batch failure rather than rolling them
back or claiming whole-fetch atomicity.

**REQ-remote-apply-record** (behavior): Application MUST return every
candidate's outcome, object and boundary publication state,
reference and history changes and FETCH_HEAD records on every ending,
preserving outcome unknown wherever durability was not established.

**REQ-remote-fetch-head-file** (behavior): Writing the FETCH_HEAD file
(`gitdir` / `porcelain`, outside OS-free Tier 1 `transport`) MUST
be an operation of its own, given the records, the worktree and a
replace or append choice, that publishes `FETCH_HEAD` in that
worktree's repository directory by rename as the file-tree rules say,
replacing the previous file whole, or appending the new records after
its existing bytes when append is chosen, with the records rendered as
REQ-remote-fetch-head-format says, atomic as a rename is, and never as a
side effect of a fetch.

> Full repository cloning with directory creation, initial checkout and
> setting HEAD (`porcelain/clone`), recursive submodule operations,
> multi-remote `fetch.parallel` scheduling and `fetch.writeCommitGraph`
> maintenance are `porcelain/*` compositions. Core `transport` operations
> neither write `ORIG_HEAD` nor create a worktree.

## Push planning and tracking updates

**REQ-remote-push-direct-cas** (behavior, refines REQ-transport-client-push-cas): Direct
programmatic push MUST accept explicit typed per-reference compare-and-swap
commands (destination reference name, explicit expected remote id or expected
absence, and target id or deletion), `atomic` selection, ordered `push-options`,
and optional `push-cert` signing, executing compare-and-swap expectations
directly on the wire in one `receive-pack` exchange without requiring CLI
refspec strings or a separate racy `ls-refs` pre-check, while remote push
planning resolves tracking-derived leases and optional `force-if-includes` into
explicit expected remote ids before command execution.

**REQ-remote-push-compile-commands** (structural, refines REQ-remote-policy-boundary): Refspec-based
and policy-based push planning (`syntax/refspec`, `push.default`,
all-branches, all-tags, explicit deletions, prune, mirror and
follow-tags) MUST compile its resolved candidates, fast-forward checks,
and lease expectations down to the same typed per-reference
compare-and-swap push commands executed by direct programmatic push.

**REQ-remote-push-default** (behavior): Without explicit refspecs or typed
push-selection options, planning MUST use remote push refspecs when
present, otherwise the typed push-default mode (`push.default`
translated by compatibility): nothing refuses; matching selects branches
existing on both sides; current sends the current branch to its same
name; upstream sends it to its sole upstream on the fetch remote;
simple, the default, requires that upstream's name to equal the current
branch on that remote and acts as current for a different push remote.

**REQ-remote-push-default-context** (behavior): A default needing a current
branch or upstream MUST fail as invalid remote plan for detached HEAD,
absent or multiple upstreams, incompatible remote or simple's name
mismatch, except that explicitly selected auto-setup proposes the
missing upstream for current, simple or upstream as Git does.

**REQ-remote-push-selections** (behavior): Typed push-selection options MUST
support all-branches (`refs/heads/*`), all-tags (`refs/tags/*`),
explicit destination deletions, prune (adding deletions within selected
mappings for absent local sources) and mirror (force-mapping all
`refs/*` including remote-tracking names and deleting remote names
missing locally).

**REQ-remote-push-follow-tags** (behavior): An enabled typed follow-tags
option MUST add only missing annotated tags whose peeled commits are
reachable from pushed tips, neither lightweight tags nor replacements of
existing tags.

**REQ-remote-push-local-check** (behavior): Push planning MUST apply Git's
local rejection order after lease checks: an existing tag replacement
needs force, an unavailable old object is fetch-first, a noncommit
comparison needs force, and a non-fast-forward commit update needs
force, with creation and deletion not subjected to ancestry checks.

**REQ-remote-push-force** (behavior): A `+` refspec mark, typed force
option, mirror mode or satisfied typed lease expectation MUST bypass
only the ordinary replacement and non-fast-forward refusals, never a
lease mismatch, malformed command or server refusal.

**REQ-remote-push-lease** (behavior): Typed force-with-lease options MUST
resolve each leased reference's expectation from a caller-supplied
explicit expected object id or explicit expected absence when provided,
and otherwise from the remote's fetch mapping into the supplied local
tracking references, with an absent tracking reference meaning absence,
rejecting a differing advertisement as stale info before push commands.

**REQ-remote-push-includes** (behavior): An enabled typed force-if-includes
option MUST apply only to tracking-derived leases, scanning the local branch's
reflog entries from newest to oldest (stopping after the first entry whose
timestamp is strictly older than the latest entry timestamp of the
remote-tracking reference's reflog) and accepting the lease only when a visited
entry's new object id equals the remote tip commit id or reaches that remote
tip commit as an ancestor, refusing as `remote ref updated since checkout`
otherwise; with an explicit expected value or no lease it has no effect.

**REQ-remote-push-atomic-local** (behavior): An atomic plan with any
local refusal MUST send no push commands, marking its other candidates
not applied because of that refusal.

**REQ-remote-push-client** (behavior): An applicable plan MUST pass each
eligible change and its expected remote value to the push client,
retaining local refused and unchanged candidates in the final result.

**REQ-remote-push-refused** (behavior): A push with local refused
candidates MUST end as remote application refused after processing its
eligible candidates, or before sending any commands for an atomic
plan, unless a dependency failure determines the ending, retaining
every candidate's outcome.

**REQ-remote-push-tracking** (behavior): After a confirmed remote success,
including an unchanged value confirmed by the listing, composition MUST
map its actual destination through the remote's fetch refspecs and
update or delete the corresponding local tracking reference with a
repository batch, retaining report-v2's actual destination and value.

**REQ-remote-push-history** (behavior): Tracking updates after push MUST
use an explicit caller-supplied history message when provided and
otherwise `update by push` for nondeletions and an empty deletion
message, under the repository's history policy.

**REQ-remote-push-tracking-expect** (invariant): A tracking update MUST
expect the local value observed for the plan, never replace a later
local writer, update an unconfirmed remote outcome, or convert a local
tracking failure into a claim that the remote push failed or rolled
back.

**REQ-remote-push-dry** (behavior): Dry-run push MUST list and classify
without sending commands, a certificate or a pack and without updating
tracking references or history.

**REQ-remote-push-settings** (behavior): Compatibility push translation MUST
apply explicit typed request options ahead of configuration: explicit
follow-tags choice ahead of `push.followTags`; explicit push-signing
mode (`false`, `true` or `if-asked`) ahead of `push.gpgSign`, a boolean
or `if-asked` with another configuration value failing as invalid
configuration; explicit push-option lists in order, otherwise
`push.pushOption` values in order with an empty value clearing the
values read before it; explicit force-if-includes choice ahead of
`push.useForceIfIncludes`; `push.useBitmaps` false selecting pack
writing without reachability bitmaps for the push alone; and explicit
submodule-recursion mode ahead of `push.recurseSubmodules`, otherwise
`on-demand` when `submodule.recurse` is true, otherwise `no`, as the
typed submodule recursion choice handed to
[submodules](../worktree/submodules.md).

**REQ-remote-push-guarantee** (invariant): Push composition MUST apply
independently confirmed remote effects and subsequent
local tracking batches in ordered phases, with remote guarantees reported as the
server's and every local batch retaining its layout's guarantee.

## Backfill

**backfill** (term): the composition that retrieves the promised blobs
of a commit range from the promisor remotes in batches grouped by
path, so that a partial clone holds the files of its history.

**REQ-remote-backfill-inputs** (structural): Backfill MUST take narrow
object-store, promisor-fetch and revision-walk capabilities (without
requiring an assembled repository, whose object view
satisfies the object-store capabilities), a walk definition
for its commit range (using `HEAD` only when explicitly selected or
supplied by a default-options constructor over a reference reader), plain
scalar options for minimum batch size, sparse path restriction, and
include-edges boundary traversal (where uninitialized default values mean literal `0` and
`false` under REQ-architecture-plain-options, while an explicit
default-options constructor supplies Git's 50000 minimum batch size and
include-edges enabled), the promisor remotes, cancellation and the event
sink as values, refusing negative minimum batch sizes, pickaxe,
diff-filter, follow, line-range and merge-diff options, a blob size limit
and a filter the path walk cannot carry as invalid remote plan before any
read.

**REQ-remote-backfill-selection** (behavior): Backfill MUST walk the
selected commits' trees by path under REQ-object-walk-path, visiting every path
in the range's trees, with include-edges also visiting the trees of
the range's excluded boundary commits, and with the sparse choice,
defaulting to the repository's `core.sparseCheckout` when translated by compatibility, restricting the
paths to the current sparse set and a `sparse:<oid>` filter in the
walk definition further restricting them, collecting at each path the
blob ids the repository does not hold.

**REQ-remote-backfill-batches** (behavior): Backfill MUST request the
collected missing ids through REQ-remote-promised-fetch each time their
count reaches the minimum batch size and once more for the remainder
when the walk ends, in path order, each request a fetch by id whose
publication makes the batch held before the next batch is collected.

**REQ-remote-backfill-guarantee** (invariant): Backfill MUST execute
its batch fetches sequentially, each publication atomic under its own
contract, reporting the batches completed, the ids each delivered and
any batch left unrequested on failure or cancellation, with no
reference, index or worktree change.

> Git's backfill reads trees through its lazy fetch, so a treeless
> clone fetches trees one by one while walking; here tree reads use the
> repository's fetch-on-miss setting, which like-git assembly turns on
> for a repository with promisor remotes. Unsupported walk options are
> refused as git refuses them.

## Endings and conformance

**REQ-remote-success** (behavior): Successful parsing or planning MUST
yield its complete immutable value without repository changes, and
successful application its result and complete mutation report, with
classification allowed to return refused candidates as data.

**REQ-remote-operation-outcomes** (behavior): Remote operations that end
MUST end in success, invalid refspec, invalid remote plan, remote
application refused, invalid configuration, cancelled, or a kind of the
required client, source, graph, ancestry, expression, reference,
configuration,
object-store, shallow-store or repository batch operation, each only for
its stated cause.

**REQ-remote-errors** (behavior): A failure MUST carry its phase, remote,
refspec or affected source and destination, old and new values when
known, refusal reason, dependency error and plan with per-candidate outcomes,
with secret fields redacted under credentials.

**REQ-remote-precedence** (behavior): Planning MUST reject invalid local
refspec syntax when parsing was requested, then invalid direct operands or
contradictory resolved options, before already
raised cancellation or any dependency access, with application of a
closed quarantine store retaining closed store before those checks.

**REQ-remote-live** (behavior): Parsing and planning MUST succeed when
finite inputs satisfy their selected syntax or direct semantic domains,
selection and fetch-wide protection rules, required reads and selected policy
providers succeed and cancellation remains
unraised; application succeeds when expectations and protection checks
hold, composed operations succeed and cancellation remains unraised,
with classification refusals permitted for non-atomic fetch, no refused
effective candidate for atomic fetch, and no local or remote refusal
for push.

**REQ-remote-operation-release** (behavior): Every ending MUST release owned
listings, graph walks, conversations and unreturned private quarantine stores,
with a returned unapplied fetch quarantine store explicitly owned by the caller.

**REQ-remote-native** (behavior): Under the selected Git mapping and classification
policy, for the same references, histories and resolved options, plans and
history messages MUST match native Git
fetch and push classifications and reflogs except for the explicit
differences here and in governing contracts.

> Oracles include fetch with tags, force, prune, prune-tags, refmap and
> dry-run; push with every default, lease form, follow-tags and mirror;
> and recorded reference history messages. Rewrite a branch,
> move a tag, add a tag into fetched history and delete a branch before
> fetching: the default forced branch mapping updates the branch,
> follows the new tag, retains the old tag and leaves the deleted
> branch's copy until pruning.
>
> Deliberate differences: an automatically followed moved tag is an
> explicit refused diagnostic here where Git silently leaves it alone.
> Without CLI invocation arguments, default fetch history entries use
> the prefix `fetch` unless the caller or `GIT_REFLOG_ACTION` supplies
> another prefix.
> Dry-run fetch discards received objects here; Git retains them.
> All application and tracking changes retain planned expectations,
> including creations and tag changes where Git sometimes passes no
> expected old value. Classification always determines ancestry rather
> than allowing fetch.showForcedUpdates=false to label forced changes
> fast-forward or to admit an unforced non-fast-forward: native Git
> with that setting applies `refs/heads/other:refs/heads/y`
> onto a `y` that is ahead and logs the move as `fast-forward`.
> Object publication, exact ancestry, name validity and
> checked-out protection retain their governing contracts' differences.
> When pack publication is used with compatibility translation's 100-entry
> unpack limit, packs below the threshold publish via individual object persistence
> while larger packs (or `keep-pack` fetches) publish directly as indexed
> packs without re-deflating objects. A legacy `branches/<name>`
> head defaults to the configured default branch name, as git's code
> does, where git's documentation says `master`.
> A stale lease is never overridden by force here; native Git allows
> force or a `+` refspec mark to override it. Non-atomic fetch reports
> classified refusals as per-change outcomes in a successful result; Git
> can apply the other changes and exit 1, for example for a
> non-fast-forward branch or an explicitly selected moved tag. Atomic
> fetch instead refuses the whole application when an effective
> candidate is refused.
