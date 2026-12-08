# Revision expressions

Expressions name objects or define [commit walks](walk.md). Direct store-free
peeling (to any target, commit, or tree, with cycle detection over tag
chains) and expression operator evaluation (parent, ancestor, peel, and path
operators) operate directly on domain object values via their bound object
reader, while typed revision resolution (resolving references, commits, and
general expressions) accepts narrow object-store and reference-store
capabilities. Textual Git revision-expression parsing is an
opt-in compatibility parser (`syntax/revparse`) — used for wire and
configuration inputs such as Pack Protocol v2 `deepen-not` and `sparse:oid=`,
`fast-import` committish expressions, refspec source expressions,
`mailmap.blob` and callers explicitly opting into Git revision syntax — that
needs no repository and uses an explicit injected date-parser callback seam for
`@{<date>}` cutoffs rather than ambient human-date parser coupling. References
and their history follow the [reference store](../references/store.md) and
[reference history](../references/reflog.md), object interpretation follows
[views](../object/views.md), and ancestry follows [ancestry](ancestry.md) and
[commit walks](walk.md).

## Terminology

**revision expression** (term): a directly constructed or parsed
semantic value naming one object, or a positive and negative selection
of commit ancestry. Parsed spellings retain their syntax provenance;
direct construction requires none.

**invalid expression** (term): the error kind caused by empty input,
NUL, malformed revision operators, an unsupported peel type, invalid
search syntax, an unparseable date selector, the bare range `..`, or
an integer outside the form's admitted range when parsing, or an invalid
operator, operand kind, negative ordinal or stage outside zero through
three in direct construction.

**unknown revision** (term): the error kind caused by a well-formed
expression finding no name, prefix candidate, parent, matching commit,
history position, tracking target, or requested path or index stage;
a prefix with multiple candidates is not an absent prefix match even
when none satisfies its disambiguation hint, and a lookup needing a
refused category to continue ends as revision form refused instead.

**ambiguous id** (term): the error kind caused by an abbreviated id
matching several objects without a unique choice under the applicable
hint, including when none of those candidates satisfies the hint.

**revision form refused** (term): the error kind caused by an
expression requiring a form with no category the caller admits, or
lookup exhausting admitted categories and needing a refused category
to continue resolving a lexically overlapping spelling.

**missing revision dependency** (term): the error kind caused by an
allowed expression needing an object source, reference reader,
reference history, index, tracking information, injected date-parser
callback or operation-state name source that the caller did not supply.

**tracking information** (term): a caller-supplied value associating
each branch name with its upstream reference name and its push
reference name, either of which can be absent; a resolved input under
[host environment, trust, and external program execution](../repository/host.md).

## Parsing and permitted forms

**REQ-revision-direct-reference** (behavior): A directly supplied literal
reference operand MUST resolve only that exact name through the supplied
reference reader, with its semantic form category retaining the
distinction between ordinary and special/root names and without
namespace expansion, object-prefix lookup or describe-spelling
interpretation.

**REQ-revision-direct-selectors** (behavior): Direct history ordinals and
instants MUST retain their semantic kind regardless of their numeric
magnitude or possible Git spelling, with explicit instants requiring no
current clock or date-text parser and ordinals not reclassified as dates.

**REQ-revision-direct-tree-path** (behavior): Direct literal tree-path
components MUST use literal object-path traversal, without colon splitting,
command-prefix expansion or interpreting dot components as navigation.

**REQ-revision-adapter-scope** (structural): Git grammar, numeric-selector
cutoffs, lexical ambiguity and spelling expansion MUST apply only to
text-adapter forms, while directly constructed forms retain the same
permission, dependency and error contracts for their actual operations.

**REQ-revision-construct** (structural): Every expression form MUST be
directly constructible and composable from typed operands without text
serialization, including parent and peel steps, history positions and
instants, tracking, tree/index paths, searches and ancestry sets.

**REQ-revision-literal-operands** (invariant): Literal ids and reference names
MUST remain distinct inputs without lexical disambiguation.

**REQ-revision-ambiguous-spelling** (structural): Git-style ambiguous spelling
MUST be an explicit adapter form.

**REQ-revision-construct-validation** (behavior): Construction MUST retain form restrictions, dependency
inspection and immutable reuse, validating semantic operands independently
of whether Git syntax can spell them.

**REQ-revision-parse** (behavior): Parsing MUST yield an inspectable value
preserving the expression's forms, operands and order without reading
a repository, configuration, clock or process environment.

**REQ-revision-grammar** (behavior): The grammar MUST admit full and short
hex ids, reference spellings, `@`, describe spellings ending in
`-g<hex>`, chained `^` and `~` steps, `^{<type>}`, `^{}`, `^{/text}`,
`:/text`, reference `@{...}` selectors, `:<stage>:path`, `:path`,
`<rev>:path`, two- and three-dot ranges, leading `^`, and terminal
`^@`, `^!` and `^-<n>` ancestry-set suffixes; a selector sequence has
an optional base (a reference spelling or `@{-n}` at the start only),
then at most one tracking selector (`@{u}`, `@{upstream}`, `@{push}`,
case ignored), then at most one ordinal or date history selector,
then ordinary `^`, `~`, `^{...}` and `:path` steps, with other selector
orders or repetitions failing as invalid expression.

**REQ-revision-parse-binding** (behavior): Operators MUST bind according to
native Git revision syntax: parent and peel suffixes apply to the
preceding single-object expression; prior-checkout and tracking
selectors substitute names in the grammar's order, with the optional
history selector applying to the resulting name before ordinary steps
apply to the selected id; a path colon consumes all remaining bytes
as a path rather than further revision operators.

> Accepted selector shapes include `@{-1}@{u}@{0}`, `side@{u}@{0}`,
> `main@{UPSTREAM}@{1}`, `@{u}@{now}` and `main@{u}~1`. Invalid shapes
> include `@{u}@{u}`, `@{-1}@{u}@{u}`, `@{u}@{-1}`, `@{push}@{-1}`,
> `@{-1}@{-1}`, `@{1}@{u}`, `main@{1}@{1}`, `main@{u}@{push}` and
> `@{0}@{0}`.

**REQ-revision-search-braces** (behavior): A braced search MUST locate its
opening delimiter by scanning backward from the trailing `}` to the last
`^{`, so literal `^{` bytes cannot occur inside the text of `R^{/text}`.

> The unbraced `:/text` form has no such delimiter: `:/[^{]` is an
> expressible search, while `HEAD^{/[^{]}` is not.

**REQ-revision-form-categories** (structural): Form restrictions MUST use
exactly these categories: full id; short id; reference name;
special name (`HEAD`-style root names, `@`, `FETCH_HEAD`,
`MERGE_HEAD`); describe spelling; parent step (`^n`); ancestor step
(`~n`); peeling (`^{type}`, `^{}`); reference history (ordinal,
date, prior checkout); tracking (upstream, push); message search
(`^{/text}`, `:/text`); index path; tree path; range (`..`, `...`,
leading `^`); parent set (`^@`, `^!`, `^-n`).

**REQ-revision-no-options** (behavior): Leading-dash option tokens MUST be
refused by the compatibility parser as invalid expressions rather than
interpreted as repository enumeration or traversal flags.

**REQ-revision-value** (invariant): A parsed expression MUST retain its
meaning across reuse and concurrent evaluation, independent of later
changes to the input byte buffer.

**REQ-revision-allowlist** (behavior): A caller's form restriction MUST
reject an expression as revision form refused when any required form,
including nested forms and implicit HEAD operands, has no admitted
possible category, during parsing when the restriction is supplied
there and otherwise before evaluation accesses dependencies; lexical
overlap with a refused category alone does not refuse an admitted one.

**REQ-revision-inspection** (behavior): Expression inspection MUST expose
each form's complete set of possible resolution categories and the
dependencies of each category, including lexical overlaps, so a caller
can admit only literal ids and reference names, for example.

**REQ-revision-lookup-permission** (behavior): Evaluation MUST run only
lookup steps belonging to admitted categories, in git's lookup order,
ending as revision form refused when admitted steps find no match and
any skipped or following step belongs to a refused category, without
accessing that category's dependencies.

> `cafe` may be a reference name or short id; `v1-2-g1234` may be a name
> or describe spelling; a full-length hex spelling may also be a name.
> A names-only lookup of `cafe` tries references and, if none matches,
> ends as revision form refused without probing object prefixes.
> Refusing full ids still permits a full-length hex reference name,
> and a full-length hex spelling that matches no reference then ends
> as revision form refused, not unknown: it was not permitted, not
> absent. Where that reference exists, the answer is its value, while
> native revision resolution answers the id; the oracle is qualified by that.

> Parsing does not make a search harmless: message searches enumerate
> history, path forms inspect trees or the index, and history selectors
> reveal old reference values. Permission applies before evaluation.
> Admitting ids and names alone refuses search, path, history and
> tracking forms, even when their operands are admitted names.

## Results, names and ambiguity

**REQ-revision-object-result** (behavior): Single-object evaluation MUST
return the selected object id, with the matched reference spelling
and final resolved reference name when resolution used references,
and no invented reference provenance for a literal id.

**REQ-revision-full-id** (behavior): An exact hash-format-length hex id
whose full-id category is admitted MUST resolve to that id ahead of
name lookup without requiring the object to exist.

**REQ-revision-short-id** (behavior): A hexadecimal abbreviation of at
least four digits and less than the hash format's full length, when
short ids are admitted, MUST resolve against the distinct ids supplied
by the object source, including its borrowed sources, after any
admitted reference lookup has no match.

**REQ-revision-id-length** (behavior): Hexadecimal strings longer than the
repository's full id length MUST receive only ordinary reference-name
lookup, never truncated-id or zero-extension interpretation.

> Native git accepts some overlong ids: a loose full SHA-1 followed by
> zero resolves, while other suffixes depend on packed storage. The
> length rule deliberately makes expression meaning layout-independent.

**REQ-revision-hints** (behavior): Short-id disambiguation MUST apply the
supplied typed disambiguation option (one of none, commit, committish,
tree, treeish or blob, translated from `core.disambiguate` by compatibility
when configured), with a form's required committish or treeish context
overriding that default, as git's object-name disambiguators do; a hint
resolves competing candidates rather than rejecting an otherwise unique
candidate by itself.

**REQ-revision-name-order** (behavior): Git-spelling reference lookup MUST choose the
first resolving candidate in this order: the spelling itself,
`refs/<name>`, `refs/tags/<name>`, `refs/heads/<name>`,
`refs/remotes/<name>`, `refs/remotes/<name>/HEAD`, except for the
history-selector lookup specified below.

**REQ-revision-reference-resolution** (behavior): Each valid reference
candidate MUST resolve through the supplied reference reader under its
symbolic cycle-detection, unborn and read-error rules, with an unborn
candidate or a does-not-exist read providing no object match.

**REQ-revision-operation-names** (behavior): `FETCH_HEAD` and `MERGE_HEAD`
MUST be evaluated only through supplied operation-state name values,
using git's first applicable object record, rather than pretending
they are root references admitted by the reference store.

**REQ-revision-at** (behavior): A bare `@` MUST resolve as `HEAD` in the
supplied reference reader.

**REQ-revision-describe** (behavior): An admitted describe spelling MUST
resolve its trailing abbreviated object id with commit disambiguation
after any admitted reference lookup has no match, as git does, without
asserting that its tag spelling or distance is correct.

**REQ-revision-ambiguity-data** (behavior): A successful name or full-id
resolution with alternative matches in admitted categories MUST report
those alternatives as data, identifying each candidate name and id and
any admitted object-prefix alternative, while preserving the answer
chosen by the permitted lookup order and probing no refused category.

**REQ-revision-ambiguous-prefix** (behavior): An unresolved short-id tie
MUST fail as ambiguous id carrying all matching candidate ids and
their known types, ordered by type (tag, commit, tree, blob), then
by full id within each type, rather than choosing one.

> A branch matching a short-id spelling wins over the object prefix;
> a tag wins over a branch of the same name. Distinct candidate names
> count as alternatives even if they resolve to the same id. No
> ambiguity warning is printed by the library.

## Parents, peeling and sets

**REQ-revision-parent** (behavior): `R^n` MUST
select the nth graph parent after peeling R to a commit, with omitted
n meaning one and zero returning the peeled commit itself.

**REQ-revision-generation** (behavior): `R~n` MUST follow n first graph
parents after commit peeling, with omitted n meaning one and zero
returning the peeled commit.

**REQ-revision-step-promised** (behavior): A parent or ancestor step whose
required commit read encounters an absent promised object MUST fail
with the promised error and that id, rather than return a walk cut.

**REQ-revision-shallow** (invariant): Parent steps
and ancestry-set evaluation MUST see no parents behind a shallow
boundary, even when the parent objects exist.

**REQ-revision-peel** (behavior): Typed peeling MUST follow tag targets
until the requested commit, tree, blob or tag type is found, also
following a commit's tree link when seeking a tree or blob, and fail
with unexpected object type if no permitted dereference reaches it.

**REQ-revision-peel-empty** (behavior): `R^{}` MUST follow tags until the
first non-tag object, returning that object's id.

**REQ-revision-peel-object** (behavior): `R^{object}` MUST establish that
R names an existing object without dereferencing it.

**REQ-revision-peel-helper** (structural): Direct store-free commit peeling
MUST also be available on a domain object value via its bound object reader,
with the same results and failures as `^{commit}`.

**REQ-revision-range** (behavior): `A..B` MUST evaluate to a walk definition
starting at B and excluding A, with either omitted endpoint meaning
HEAD and each endpoint peeled to a commit, except that both endpoints
omitted (`..` alone) fail as invalid expression.

**REQ-revision-symmetric** (behavior): `A...B` MUST evaluate to a symmetric
walk definition carrying A as left and B as right, excluding all their
merge bases, preserving endpoint order for side and tie semantics.

**REQ-revision-range-promised** (behavior):
A range result whose ancestry evaluation encounters absent promised
commits MUST carry the ancestry operation's promised-cut report beside
the walk definition, rather than present incomplete ancestry as known
complete ancestry.

**REQ-revision-negative** (behavior): `^A` MUST evaluate to an exclusion
operand for A's ancestry with no implicit positive tip.

**REQ-revision-parent-sets** (behavior): `R^@`, `R^!` and `R^-n` MUST
evaluate respectively to all R's parents as positive tips, R positive
with all its parents excluded, and R positive with its nth parent
excluded, with omitted n in `^-` meaning one.

## Reference history and tracking

**REQ-revision-history-lookup** (behavior): A named ordinal or date history
selector MUST use the first candidate in REQ-revision-name-order's six-rule
order that resolves and has history, choosing the candidate's own
history when present, otherwise its final symbolic target's history;
no such candidate gives unknown revision.

**REQ-revision-history-number** (behavior): `name@{n}` with decimal n below
100000000 MUST select the nth newest history value starting at zero,
including the oldest entry's non-absent old value when n equals the
number of entries, with larger positions or absent selected values
failing as unknown revision.

**REQ-revision-history-default** (behavior): An ordinal or date history
selector without a name MUST use the current branch's history when
HEAD is symbolic and HEAD's history when detached, as git does.

**REQ-revision-history-date** (behavior): A date selector MUST fail as unknown
revision when the resolved history has zero entries, and otherwise scan
retained history entries newest-to-oldest starting from the resolved
reference's current target: at the first entry whose timestamp is at most
the requested instant, select that entry's new value when either an
immediately newer entry exists with a non-absent old value or the entry's
timestamp equals the requested instant, and otherwise retain the
reference's current target; if the requested instant precedes every
retained entry, select the oldest retained entry's old value, or its new
value when old is absent.

**REQ-revision-history-truncation** (behavior): A date result preceding
retained history MUST report that fallback as data with the earliest
retained timestamp rather than imply a known value at the requested
instant.

**REQ-revision-date-context** (behavior): Textual `@{<date>}` selectors in the
opt-in compatibility parser MUST resolve non-ordinal date text only
through an explicitly injected date-parser callback seam rather than
ambient date-parsing coupling, with decimal selectors at least 100000000
interpreted directly as UTC epoch seconds rather than history ordinals,
as git does.

**REQ-revision-prior-checkout** (behavior): `@{-n}` for positive n MUST
select the source branch or detached commit of the nth newest
`checkout: moving from ... to ...` entry in HEAD history, resolving a
recorded name at evaluation time by the full six-rule reference lookup,
not a branch-only lookup, as git does.

**REQ-revision-tracking** (behavior): `[branch]@{upstream}`, its `@{u}`
alias, and `[branch]@{push}` MUST resolve the corresponding supplied
tracking reference using the literal short branch name, with omitted
branch or `HEAD` meaning HEAD's current branch, accepting git's
case-insensitive selector words and failing as unknown revision when
the supplied tracking information has no applicable mapping.

> `HEAD@{u}` selects the current branch's upstream. Other spellings
> receive no reference-name expansion: `refs/heads/main@{u}` and
> `heads/main@{u}` look for branch mappings named `refs/heads/main`
> and `heads/main`, not `main`, and find none unless those literal
> branch names have mappings.

**REQ-revision-tracking-input** (invariant): Tracking selection MUST use
only supplied tracking information, failing as missing revision
dependency when none was supplied regardless of configuration, never
inferring it by reading configuration or by contacting a remote.

**REQ-revision-tracking-compose** (behavior, refines REQ-config-core): Core
revision evaluation MUST accept pure typed tracking-mapping options
without parsing configuration keys directly; compatibility and repository
assembly translate `branch.<name>.remote`, `branch.<name>.merge`,
`branch.<name>.pushRemote`, `remote.pushDefault`, `push.default`,
`remote.<name>.fetch` and `remote.<name>.push` into those typed tracking
options.

> [Configuration](../repository/configuration.md) keeps core operations
> on resolved options; each feature specifies its key translation.
> Repository configuration is read in every host profile. Supplied
> tracking information with no applicable branch mapping gives unknown
> revision; no tracking information gives missing revision dependency.
> Substitution keeps names: `@{-1}@{u}` selects the previous branch's
> upstream, and `main@{u}@{1}` reads that upstream's history, not the
> history of an object id.

## Search and paths

**REQ-revision-search** (behavior): `R^{/text}` MUST return the first
matching commit in git's descending committer-priority search from
R's peeled commit, and `:/text` the first in that search seeded from
all supplied references including HEAD, peeling tags and skipping
references whose peeled objects are not commits, with git's stable
tie rules and the promised cuts specified below.

**REQ-revision-search-promised** (behavior):
A message search without fetch-on-miss MUST leave absent promised
commits out of its search and cut edges to them, including seed
commits, continuing through the remaining visible history.

**REQ-revision-search-report** (behavior):
A message search MUST report each absent promised commit encountered
by id and the started side, beside its matching result or its unknown
revision ending when no visible commit matches.

**REQ-revision-search-pattern** (behavior): Search text MUST use the
supplied [POSIX provider](../contracts/regex.md) in case-sensitive ERE in the
supplied locale, C by default, with newline mode disabled over commit
messages, including
`!-` for negation, `!!` for
literal leading `!`, and rejection of other leading `!` modifiers.

**REQ-revision-search-provider** (structural): Direct search construction
MUST accept a commit-message predicate over exact supplied message bytes
and cancellation, returning match, no match or failure, without requiring
a regex provider for that predicate.

**REQ-revision-search-predicate-failure** (behavior): Evaluation MUST preserve
its cause and commit id on predicate failure. Git text search requires its declared
ERE provider and reports capability unavailable when it is absent.

> Message inspection is an expression-search stage, not an additional
> graph-data field or a relaxation of graph-only commit traversal.
> Native Git's commit-message search passes over a commit it cannot parse. Here
> a required commit read that is missing, corrupt or malformed fails
> the search; promised absence instead cuts and reports the history.

**REQ-revision-tree-path** (behavior): `R:path` MUST peel R to a tree and
return the id at path using object-view path lookup, with an empty
path returning the root tree and no symlink or submodule traversal;
exactly one trailing `/` after a non-empty path selects the tree at
that path, with a non-directory there, repeated trailing slashes
(`HEAD:d//`), or a slash-only path (`HEAD:/`) giving unknown revision
rather than passing trailing empty components to object-view lookup.

**REQ-revision-path-prefix** (behavior): Paths beginning `./` or `../` MUST
be resolved against an explicitly supplied command prefix, defaulting
to the root, with root escape failing as outside root and no process
current-directory lookup.

**REQ-revision-index-path** (behavior): `:path` and `:n:path` MUST return
the id in the supplied index snapshot at exactly that path and stage,
recognising a stage prefix only for a single digit zero through three
followed by `:`, otherwise using the entire text after the first colon
as a stage-zero path (`:4:f` names `4:f`), without consulting worktree
files or substituting another stage.

## Endings

**REQ-revision-parse-outcomes** (behavior): Parsing in the opt-in
compatibility parser MUST finish with a parsed value, invalid expression,
or revision form refused under a supplied form restriction, with no
partial value on failure; when a date-parser callback is supplied to
parsing, date text rejected by that callback fails as invalid expression
without reading a repository or reference history, and an expression
meeting both invalid expression and form refusal ends as revision form
refused, the restriction being decided first.

**REQ-revision-dependency** (behavior): An allowed form lacking a required
supplied dependency — including an unresolved textual date selector when
no date-parser callback was supplied — MUST fail as missing revision
dependency naming the form and the dependency, after form-permission
checks but before cancellation checks or repository access, using the
expression's forms and supplied inputs alone and considering only
admitted resolution categories; an absent reference-history source is
distinct from a supplied history source with an empty stream, and date
text rejected by a supplied date-parser callback fails as invalid
expression rather than missing revision dependency.

**REQ-revision-outcomes** (behavior): Evaluation MUST end in an object
result, a walk definition, invalid expression, unknown revision,
ambiguous id, revision form refused, missing revision dependency,
outside root, invalid object path, unexpected object type, cancelled, or an error of a
required object, graph or reference read.

**REQ-revision-truthful** (invariant): Parsing and evaluation MUST NOT
report an error unless its defined cause or reporting condition is
present, subject to the specified error precedence and promised cuts.

**REQ-revision-errors** (behavior): The expression-specific error kinds
MUST be distinguishable from each other and inherited errors, carrying
the failing expression and operand or form as data.

**REQ-revision-read-failure** (behavior): A required
read failure MUST retain its kind and object id or reference name,
except a does-not-exist reference lookup handled as an absent name,
or a promised absence handled as a search or ancestry cut, never
hiding storage failure as unknown revision.

**REQ-revision-cancel** (behavior): Evaluation begun with cancellation
raised MUST fail as cancelled after form-permission and missing
dependency checks have passed, before dependency access.

**REQ-revision-live** (behavior): A valid, allowed expression MUST evaluate
successfully when its dependencies are supplied, its required reads
succeed or give admitted promised cuts, its selectors find admissible
answers, no id tie remains and cancellation remains unraised.

**REQ-revision-finite** (behavior): Evaluation MUST finish for finite
expressions and reachable data when every dependency request finishes.

**REQ-revision-read-only** (invariant): Parsing and evaluation MUST change
no repository data or shared traversal state.

> Native conformance compares compatibility-parsed expressions against
> the pinned Git oracle's revision resolution in the oracle environment of the
> conformance contract (REQ-conformance-env-accelerators), using single-object
> verification for single-object failure cases and peeling range endpoints
> to commits before comparing. Compare resolved object ids, resolved
> reference names, inclusion/exclusion polarity and ambiguity data as
> structured values rather than formatted output or textual warnings,
> matching the index, histories, tracking configuration and injected
> date-parser results supplied to evaluation.
> Object-view lookup's deliberate unsorted-tree behavior applies to
> tree paths here too; the native oracle is qualified by that contract.
>
> Deliberate divergences: overlong hex strings receive name lookup
> only, independent of object storage layout; message searches fail on
> unreadable non-promised commits instead of passing over them; absent
> promised commits cut searches with an explicit report, as for walks.
