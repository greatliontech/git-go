# Submodules

A submodule is two things in the parent repository, a tree entry
naming a commit in another repository and a record in the tracked
`.gitmodules` file giving its name, path and URL, and three things
beside them: the local choice whether it is active and where its URL
points, the submodule's own repository, and its worktree at the
recorded path. This document defines the five parts, where each is
read from, the safety checks on what repository content declares, how
a submodule's repository is found and created and the overlap that is
refused, the list, add, initialise, deinitialise, update, synchronise,
set-url, set-branch, status, summary, absorb, remove and move
operations and the
commit relation and change flags they report, and that a submodule
pointer is still not a link in the parent's object store. Pure `.gitmodules`
declaration parsing/editing, safety validation, relative-URL resolution, and
`/modules/<leaf>` path rules stay free of directory-layout, host-environment,
and porcelain workflow dependencies; submodule configuration translation stays
decoupled from storage execution; and multi-repository submodule lifecycle
operations (`add`, `init`, `deinit`, `update`, `sync`, `status`, `summary`,
`absorb`, `remove`, `move`, and mapping migration) compose those primitives
through narrow capability seams.

The contract has the four parts of the store specifications: what
success means; the errors an operation can end in, each allowed only
when its cause is present; when success is owed; and the errors owed
ahead of the others.

## Terminology

**submodule pointer** (term): a tree or index entry whose entry kind is
submodule, naming a commit in another repository by its object id.

**submodule declaration** (term): a section of the `.gitmodules` file
of a tree, an index or a file tree: a name, a path, a URL and the
settings git documents for the section (`update`, `branch`, `ignore`,
`fetchRecurseSubmodules`, `shallow`), read with configuration's file
syntax; where two sections give one path, the later wins.

**submodule choice** (term): what the parent repository records locally
for a declared submodule: whether it is active, decided in order by
`submodule.<name>.active`, by the `submodule.active` pathspecs, and
otherwise by whether `submodule.<name>.url` is set; and a URL, an
`update` setting and an `ignore` setting, each overriding the
declaration's.

**default remote** (term): of a repository, the current branch's
remote; otherwise its only remote where it has exactly one; otherwise
`origin`.

**submodule resolver** (term): a function the caller supplies from a
submodule's name, when declared, and path to where its repository lives
and may be
created, together with the submodule area, the location under which it
creates repositories, and each location's name part, its path within
that area; for a parent in a directory the repository is the one the
`.git` at the path names, a file pointing into the parent's
`modules/<name>/` or a repository directory in place, with name-based
locations instead read from configuration when submodulePathConfig is
enabled; both the configured default area and the legacy area are
`modules/` under the current parent view's repository directory,
and the name part is the selected path within that area;
for a configured location the area is its containing directory and
the name part its final component.

**submodule gitdir mapping** (term): the effective-configuration
`submodule.<name>.gitdir` string selecting a submodule's repository
location by name when the parent's submodulePathConfig extension is
true, distinct from the tracked declaration's worktree path.

**commit relation** (term): one of four relations between a submodule
pointer and the submodule's worktree, the first that holds: conflicted,
when the parent's index holds the path at a stage other than 0; not
initialised, when the submodule is not active or no repository is at
its path; at the recorded commit, when the worktree's `HEAD` resolves
to the pointer's commit; at another commit otherwise.

**change flags** (term): two facts about a populated submodule's
worktree beside its commit relation: whether its status reports a
staged or unstaged change, and whether it reports an untracked path;
suppressed as the effective `ignore` setting says, `untracked`
dropping the second, `dirty` both, and `all` making status report
nothing for the entry at all, its commit change included.

**unsafe declaration** (term): the error kind whose cause is that a
submodule declaration supplied for writing or read from content holds
a name that is empty or has a `..` component, with `/` and `\` both
separators; a URL that begins with `-`, that holds a newline after
percent-decoding
in a relative, `git://`, `http(s)://`, `ftp(s)://`, `http(s)::` or
`ftp(s)::` URL, that is a chain of `../` ending at `:` or `/`, or an
`http(s)`, `ftp(s)` or prefixed URL of those forms that cannot be
normalised; a path that begins with `-`; or an `update` setting naming
a command; or, decided at an operation against the parent's file tree,
a path with a symbolic link in any component.

**submodule overlap** (term): the error kind whose cause is that,
within the parent's own submodule area, the location a submodule's
repository is about to be created at, as the resolver gives it, lies
within or contains another repository already on disk, a prefix of its
name part or beneath it, compared with the letter case folded where the
file tree folds it; the parent's own repository directory and its
ancestors are not counted; also use, creation or absorption at a
configured location that another submodule's gitdir mapping names.

**undeclared submodule** (term): the error kind whose cause is that an
operation on a submodule pointer found no submodule declaration for
its path.

**submodule uses a git directory** (term): the error kind caused by
depopulating a submodule whose repository is still inside its worktree
or whose populated descendant has unabsorbed repository storage.

**submodule lifecycle refused** (term): the error kind caused by a
submodule operation failing an input or lifecycle precondition below,
carrying the submodule, check, paths and observed state.

**submodule program failed** (term): the error kind caused by a permitted
custom `!<command>` update program failing to start or ending
unsuccessfully, carrying its submodule, program and start error or exit
status.

**submodule summary record** (term): a path's added, deleted, modified,
typechanged or conflicting submodule comparison, with endpoint modes
and ids, optional first-parent commit count, directional commit ids and
subjects, and any missing-commit warnings as data rather than text.

## The parts

**REQ-submodule-pointer-not-link** (invariant): A submodule pointer MUST NOT be
a link in the parent's object store: no publish, removal round or
closure check follows it.

**REQ-submodule-declarations** (behavior): Reading the declarations of a
commit, an index or a file tree MUST yield every section of its
`.gitmodules` with the name, path, URL and settings as written, from
the source the caller names, with no worktree required, each marked
safe or with the unsafe declaration cause it meets.

**REQ-submodule-choice** (behavior): The submodule choice MUST be a structured
value the parent supplies; a parent in a directory reads it from its
configuration as compatibility translation maps `submodule.<name>.*` and
`submodule.active`, with `submodule.active` pathspecs matched as the
pathspec specification says.

**REQ-submodule-repository** (behavior): A submodule's repository MUST be the
one the resolver gives for its name and path, opened as any repository
is, whether the `.git` at the path is a file pointing elsewhere or a
repository directory in place.

**REQ-submodule-worktree** (invariant): A submodule's worktree MUST be its
repository's main worktree, rooted at the declared path within the
parent's file tree, or the gitlink path when removal or movement admits
an absent declaration, registered as a main worktree is, with its own
index, view and operation state.

> The declaration is content, travelling with the repository; the
> choice is local; the repository and the worktree are where the
> resolver and the path say. A host can say what submodules a commit
> declares with no worktree at all, and map a name to another hosted
> repository. The directory default reads both of git's layouts, the
> absorbed `modules/<name>/` behind a `.git` file and an unabsorbed
> repository in place, and creates only the absorbed one. With
> submodulePathConfig, an absorbed location comes from the effective
> gitdir mapping rather than a fixed encoding of the submodule's name.

### Configuration-backed locations

**REQ-submodule-gitdir-source** (behavior): Directory name-based resolution
with submodulePathConfig true MUST read the effective parent
configuration's `submodule.<name>.gitdir`, including worktree scope
when enabled, never `.gitmodules`, failing with invalid configuration
and the key and origin, or the searched sources when missing, for a
missing or valueless mapping, without falling back to `modules/<name>`.

**REQ-submodule-gitdir-path** (wire): A gitdir mapping MUST be interpreted as
a literal filesystem path without percent-decoding or pathname
expansion, absolute directly and relative against the current parent
view's worktree root, with a leading `.git` component standing for that
view's Git directory: the repository directory for the main view and
`<common>/worktrees/<id>/` for a linked view; a bare
parent view with no worktree instead resolves relative values against
the caller's supplied starting directory without component substitution,
with false or absent submodulePathConfig ignoring mappings and using
legacy paths.

**REQ-submodule-gitdir-one-worktree** (behavior): The directory resolver MUST
report a mapped repository as foreign to the current parent view when
its `core.worktree`, resolved against its git directory, names a child
of another parent view, or when any other registered view's child at
the declared path holds a gitfile resolving to that repository,
refusing creation, reuse even when forced, and
link publication through that mapping as submodule lifecycle refused
before any lifecycle write, carrying the mapping, repository and child
paths, with the check applying to absolute mappings as well as relative
ones under the lifecycle exclusion and revalidation rules.

**REQ-submodule-gitdir-populated** (behavior): The directory resolver MUST
first use a recognised repository at the child's `.git` directory or
gitfile target for a populated path, consulting name-based resolution
when that does not identify a repository or when selecting a creation
or absorption destination, without repairing a mapping on a read.

**REQ-submodule-gitdir-validation** (behavior): A configured location MUST
pass git's encoded-path lexical check before name-based use: the
string contains `/modules/` and the suffix after its last occurrence
contains no `/`, with failure reported as submodule lifecycle refused
carrying the key, value and check, independently of whether the target
already exists.

**REQ-submodule-gitdir-boundary** (behavior): A configured destination outside
the parent's repository and common directories MUST pass the caller's
local-path admission policy with its configuration origin before use,
including when the destination lies inside a worktree but outside those
directories.

**REQ-submodule-gitdir-collision** (behavior): Use, creation or absorption MUST
reject a mapped location already assigned to another submodule,
including canonical path aliases and case-folded aliases on a folding
file tree, as submodule overlap before repository use or writes,
retaining the existing repository-overlap checks for the selected area.

**REQ-submodule-gitdir-initialise** (behavior): Explicit submodule
initialisation or add with the extension enabled MUST retain an
existing valid mapping or choose and publish a missing one through
configuration editing before creating or reusing repository storage,
with update-with-initialisation composing this step before update and
plain update retaining missing-mapping failure.

**REQ-submodule-gitdir-default** (behavior): Default mapping selection MUST
deterministically probe valid single-component leaf names beneath the current
view's Git directory's `modules/` — preferring the plain submodule name when
it is a valid single component, followed by lowercase percent-encoded,
case-safe percent-encoded, collision-suffixed, and repository-hash fallback
candidates (or candidates supplied by an explicit caller namer) — choosing
the first admitted nonconflicting path or failing with submodule lifecycle
refused when none is available, writing exactly `.git/modules/<x>` for the
selected suffix `x` from either main or linked worktrees under
REQ-submodule-gitdir-path.

> Git resolves a relative mapping against the current view's worktree
> root but treats `.git` literally. A main-view `.git/modules/sub`
> therefore fails in a linked view whose `.git` is a file. Native
> linked-view initialisation instead writes an absolute per-view
> `<common>/worktrees/<id>/modules/sub` into common configuration, which
> then fails from other views. Here the leading `.git` component selects
> each view's Git directory, preserving one repository per view per name
> at the legacy location, while an absolute mapping names one repository
> and cannot reassign another view's child worktree, even with force.
> A bare view retains the caller's starting-directory anchor, the
> library counterpart of native git's process working directory.
> Native duplicate-gitdir validation also refuses use of an existing
> repository, but its lexical absolute-path comparison misses aliases.
> Canonical and case-folded alias checks here are deliberately stronger,
> including before repository creation at a currently absent path.

**REQ-submodule-gitdir-case-selection** (behavior): Default selection MUST
apply a case-conflict check when the file tree folds case or
effective `core.ignorecase` is true, rejecting any candidate leaf that
matches an existing sibling entry in `modules/` differing only in ASCII
case while retaining all other location and overlap checks.

**REQ-submodule-gitdir-edit-guarantee** (invariant, refines
REQ-operations-guarantee-named): Mapping initialisation MUST proceed in ordered steps over
atomic durable configuration edits, reporting each selected name,
location and completed edit, retaining configuration errors and
cancellation between steps without claiming a repository was created.

**REQ-submodule-gitdir-config-file** (wire): Mapping edits MUST target the
parent's common local config by default, or its `config.worktree` when
the caller explicitly selects worktree scope with worktreeConfig
enabled, leaving unrelated settings and other configuration sources
unchanged under the configuration editing contract.

**REQ-submodule-gitdir-migrate** (behavior): Explicit migration to configured
locations MUST prevalidate the resulting version-1 extension set before
any write, failing with unsupported format naming an unknown or invalid
extension, then record the default relative string `.git/modules/<x>`
once per selected declaration name for its legacy `modules/<x>` path,
which already locates that name's legacy repository separately in every
parent worktree view under REQ-submodule-gitdir-path, without per-view
migration records or moving repository storage, preserving existing
mappings only when they identify those same repositories and pass
REQ-submodule-gitdir-one-worktree, and refusing inconsistent mappings, an
incomplete selection or a legacy path whose default string would fail
REQ-submodule-gitdir-validation, such as a nested name, as submodule lifecycle
refused before any mutation,
enabling version 1 and submodulePathConfig through configuration editing
only after admitted mappings for every submodule needing name-based
resolution are durable.

**REQ-submodule-gitdir-migrate-guarantee** (invariant, refines
REQ-operations-guarantee-named): Mapping migration MUST proceed in ordered steps over
atomic configuration-file edits, publishing the extension and version
together in common config after mapping edits, with completed and
unattempted names reported on failure and cancellation between steps.

> Native gitdir-config migration scans immediate
> repository children of `modules/`, using directory basenames as
> names, preserving existing keys, then enables the extension and
> version 1. It does not recurse into legacy nested-name directories
> or decode encoded basenames. Selecting actual declaration names here
> avoids inventing a second name for an encoded repository. Git has no
> inverse migration command: disabling the extension restores legacy
> lookup, without relocating storage or removing recorded mappings.
> Returning to that layout requires restoring those locations first.
> Native migration does not precheck extensions ignored in version 0;
> enabling version 1 with a stray unknown extension makes later opens
> fail. The library refuses that migration before its first write.
> Native lexical validation accepts `../outside/modules/x` and an
> absolute external `.../modules/x`, but rejects `elsewhere` and
> `.git/modules/x/y`. It is not a confinement check; the library's
> path consent, trust and confined access remain additional checks.
> Native status can use a populated gitfile even with no mapping;
> name lookup and absorption require one. Native init and add write
> missing mappings, while plain absorbgitdirs does not invent one.

## Safety

**REQ-submodule-unsafe-scoped** (behavior): A declaration meeting the unsafe
declaration cause MUST be reported as such by a listing and fail, with
that error, every operation that would act on that submodule, leaving
the other declarations usable, the symbolic-link part of the cause
being decided by the operation against the parent's file tree.

**REQ-submodule-update-safe** (behavior): An `update` setting naming a command
MUST be honoured only from the parent's own configuration, never from
a declaration, and only under supplied program permission.

**REQ-submodule-relative-url** (behavior): A URL beginning `./` or `../` MUST
be resolved, as git resolves it, against the URL of the parent's
default remote, or against the parent's worktree path where that remote
has no URL, before any use; where that base is itself a relative
local path, the URL written into the submodule's remote gains one
`../` per component of the submodule's path, so that it reads from the
submodule's worktree.

**REQ-submodule-url-policy** (behavior, refines REQ-carrier-policy): A URL taken
from a declaration or from a remote MUST be used to open a repository
or make a network request only after the caller's URL policy, as the
carriers specification defines it, accepted it, told the URL and where
it came from, failing with url refused otherwise.

**REQ-submodule-overlap** (behavior): Creating a submodule's repository MUST
fail with the submodule overlap error when its cause is present,
before anything is created.

> Each check answers a real past vulnerability in git: a name that
> escapes `modules/`, a URL parsed as an option by a program or
> carrying a newline into a credential request, an `update` command run
> from a cloned file, a symbolic link in a submodule path that redirects
> a clone. Git drops an unsafe name or URL with a warning and goes on;
> here the declaration is reported unsafe and operations on it fail,
> while the rest of the parent stays usable, a listed divergence. Git
> refuses creating `modules/a` beside `modules/a/hooks` in either order
> and accepts `A` beside `a` on a case-sensitive filesystem; the
> overlap is checked on locations on disk, as git checks it, so that a
> layout that nests names and one that encodes them each decide for
> themselves. A submodule's own submodules living inside it is not an
> overlap.

## Operations

**REQ-submodule-list** (behavior): Listing a parent's submodules MUST yield,
for each submodule pointer in the index or the named tree, its path,
its declaration where one exists and whether it is safe, its choice,
its commit relation and, for a populated submodule, its change flags,
reporting a pointer with no declaration as undeclared.

**REQ-submodule-relation** (behavior): The commit relation MUST be decided as
the commit relation term says, a worktree with changes or untracked
paths keeping the relation its `HEAD` gives.

### Adding and local registration

**REQ-submodule-command-inputs** (structural): Submodule command entry points
MUST accept capability-matched parent inputs — a parent worktree for add,
deinit, set-url, and set-branch; a parent worktree, index reader, or tree with
writable parent configuration for init; and a parent worktree (or, in cached or
commit modes that do not inspect a live parent worktree, a parent tree or index
reader with read-only object and reference lookup capabilities) for status and
summary — together with resolved typed options, declaration source, resolver
and local-path admission policy, cancellation and an optional event sink, path
selections for multi-submodule operations, and file-tree capabilities and
finite lock-wait bounds for operations that mutate files or configuration.

**REQ-submodule-command-selection** (behavior): Init, deinit and status path
selections MUST match the parent's index gitlinks using git pathspec
rules, in index path order with conflicted stages coalesced to one path,
failing unmatched
explicit paths as submodule lifecycle refused and defaulting to all
gitlinks except where init or deinit specifies another default.

**REQ-submodule-add-inputs** (structural): Add MUST take a repository URL,
optional worktree path, optional name, branch, reference repository,
clone reference format and depth, force and dissociate choices,
defaulting the path to git's canonical source basename with `.git`
suffix removed and the name to the normalised parent-relative path.

**REQ-submodule-add-check** (behavior): Add MUST check the prospective
declaration under REQ-submodule-safety-first and refuse as submodule lifecycle
refused an ignored path without force, an indexed path without force
or a forced indexed path that is not a gitlink, an existing directory
not holding a nonbare repository even when empty, a nondirectory
obstruction, an existing child without a checked-out commit, or an
absent or unmerged tracked `.gitmodules` that cannot be edited, before
its first write, with path confinement errors retained.

**REQ-submodule-add-name** (behavior): Add with a name already declared for
another path MUST refuse as submodule lifecycle refused unless forced,
in which case it selects the first unused name made by appending a
positive decimal integer starting at 1, applying declaration safety
and mapping collision checks to the resulting name.

**REQ-submodule-add-url** (behavior): Add MUST resolve `./` and `../` URLs
under REQ-submodule-relative-url, otherwise accept an absolute local path or
a URL with a colon, refusing other relative inputs as submodule
lifecycle refused, preserving the supplied URL in `.gitmodules` and
using the resolved URL for cloning and the parent's local choice, with
indirect URL origins preserved through REQ-submodule-url-policy.

**REQ-submodule-add-repository** (behavior): Add MUST initialise its mapping
under REQ-submodule-gitdir-initialise, then reuse an existing repository at
the selected worktree path without cloning or changing its checkout,
leaving an in-place `.git` directory in place; otherwise clone into the
resolver's gitdir location with its worktree at that path, forwarding
reference, dissociate, format and depth to clone, checking out the
requested branch from origin or the remote's default branch and, in
this clone branch alone, writing absorbed links under
REQ-submodule-absorb-links, with both branches subject to
REQ-submodule-gitdir-one-worktree.

**REQ-submodule-add-retained** (behavior): Add finding retained repository
storage at its gitdir destination but no populated worktree MUST
refuse as submodule lifecycle refused unless force authorises reuse,
including when its recorded remote URLs differ from the requested
URL, reporting those URLs and the proposed one before reuse, with
force never bypassing admission, declaration, overlap or
REQ-submodule-gitdir-one-worktree checks.

**REQ-submodule-add-records** (behavior): Successful add MUST write the
declaration's path and original URL and its branch when supplied into
`.gitmodules`, set local `submodule.<name>.url` to the resolved URL,
stage the child's checked-out commit as a mode-160000 gitlink and the
resulting `.gitmodules` blob through index-changes, leaving the
parent's HEAD unchanged.

**REQ-submodule-add-active** (behavior): Add MUST set local
`submodule.<name>.active=true` when `submodule.active` is absent or
none of its patterns matches the new path using native wildmatch
without the pathname flag, otherwise leaving the per-name active
setting unchanged.

**REQ-submodule-init** (behavior): Init MUST copy a selected declaration's URL
and update setting into local `submodule.<name>.url` and `.update`
only when each effective setting is absent, resolving a relative URL
under REQ-submodule-relative-url, refusing a needed missing URL as submodule
lifecycle refused, setting local `.active=true` when the current
choice is inactive and composing REQ-submodule-gitdir-initialise, without
cloning, fetching, checking out or editing `.gitmodules` or the index.

**REQ-submodule-init-selection** (behavior): Init with no path selection MUST
select only currently active index submodules when `submodule.active`
is configured, otherwise all index submodules, while explicit paths
select their matches regardless of their current active choice.

**REQ-submodule-deinit-input** (behavior): Deinit MUST accept force and either
an explicit nonempty path selection or all, refusing neither or both
as submodule lifecycle refused before writes, with all selecting every
index submodule regardless of active state.

**REQ-submodule-deinit-check** (behavior): Deinit MUST apply the noncached
removal dirtiness checks of REQ-submodule-remove-check unless forced,
including staged gitlink differences, tracked modifications and
nonignored untracked files independently of ignore suppression, then
absorb any in-place child or descendant repository under REQ-submodule-absorb
before depopulation, refusing failed absorption rather than deleting
repository history even under force.

**REQ-submodule-deinit** (behavior): Deinit MUST remove selected worktree
contents, leave or create an empty directory at each selected path,
unset the retained child's `core.worktree`, then remove the parent's
local `submodule.<name>.*` section through configuration editing under
REQ-submodule-gitdir-remove-choice, preserving the gitdir repository, parent
index and `.gitmodules`, with a missing declaration skipped as native
deinit does and an already depopulated path admitted unchanged.

**REQ-submodule-set-url** (behavior): Set-url MUST take one declared path and
a new URL, validate the resulting declaration before writing, edit
only its `.gitmodules` URL through configuration editing and then
synchronise under REQ-submodule-sync, without staging that file or cloning
or fetching, retaining inactive sync's unchanged local settings.

**REQ-submodule-set-branch** (behavior): Set-branch MUST take one declared
path and exactly one of a branch string or default, writing
`submodule.<name>.branch` in `.gitmodules` for the former and removing
that key for the latter through configuration editing, with `.`
retaining its parent-branch meaning and default selecting remote HEAD,
refusing contradictory choices as submodule lifecycle refused, without
staging, fetching or changing any checkout or local branch override.

**REQ-submodule-command-declaration** (behavior): Init, set-url and set-branch
MUST fail a selected path lacking a declaration as undeclared submodule,
with add instead supplying its prospective declaration and deinit
retaining its explicit missing-declaration skip.

**REQ-submodule-command-exclusion** (invariant): Add, init, deinit, set-url
and set-branch MUST use the lifecycle exclusion and revalidation rules
of REQ-submodule-lifecycle-exclusion for their parent and affected children,
performing input, declaration and applicable path and index checks
before the selected submodule's first write.

**REQ-submodule-command-guarantee** (invariant, refines
REQ-operations-guarantee-named): Add, init, deinit and set-url MUST proceed in
ordered phases over their clone, absorption and checkout operations under
those operations' guarantees, atomic durable configuration edits,
atomic index replacements and individual durable file removals or
directory creations; set-branch gives atomic over its declaration edit,
with results and failures reporting names, paths, gitdirs, old and new
settings and gitlinks, and completed, failed and unattempted steps,
honouring cancellation between steps after visible-step durability.

> Add's existing populated repository is reused even if its origin
> differs from the supplied URL, as native add does. Retained gitdir
> reuse without a populated worktree instead needs force even when
> URLs match. Native deinit absorbs before checking dirtiness; checking
> first here leaves dirty unforced children unchanged. Unsafe command
> updates in declarations fail under the common safety rule instead of
> being silently copied or executed. The local section edit does not
> remove overrides from other effective configuration scopes.
> Native set-url writes any supplied URL into the declaration before
> sync; here declaration safety is checked before that write.

### Status and summary

**REQ-submodule-status** (behavior): Status MUST return structured submodule
status records for selected paths carrying REQ-submodule-list's declaration,
safety, choice and change-flag data together with the typed commit
relation (distinguishing unmerged conflict, uninitialised, recorded-commit
match and checkout mismatch), the reported commit id (absent when
conflicted, the index gitlink id when uninitialised or in cached mode,
and the child `HEAD` commit id otherwise, with cached mode and dirty
flags not altering the commit relation), and an optional revision
description when requested and available for populated non-conflicted
entries.

**REQ-submodule-status-recursive** (behavior): Recursive status MUST apply
REQ-submodule-status to populated active descendants in parent-before-child
order, retaining immediate-parent gitlinks and paths alongside paths
relative to the originally selected parent, without opening children
of conflicted or not-initialised entries.

**REQ-submodule-summary-inputs** (structural): Summary MUST take an optional
parent commit, cached or files mode and an integer summary limit,
defaulting to HEAD, neither mode and an unlimited negative limit,
refusing files with cached or an explicit commit as submodule lifecycle
refused, with an unborn default HEAD selecting the empty tree and path
selection matching the compared paths on either side by git pathspec.

**REQ-submodule-summary** (behavior): Summary MUST return submodule summary
records for differences from the selected parent tree to child
worktrees, to index gitlinks in cached mode, or from index gitlinks to
child worktrees in files mode, including added, deleted, modified,
typechanged and conflicting paths with a submodule on either side,
ignoring child file dirtiness, omitting unpopulated added or modified
children while retaining deletion and typechange records.

**REQ-submodule-summary-commits** (behavior): Summary MUST attach the
first-parent symmetric-difference commit count and directional commit
ids and subjects in native first-parent log order, marked source-only
or destination-only, when both gitlink endpoints are available, using
the single submodule endpoint's first-parent history count for addition
or typechange with only one gitlink side, leaving deletion records
without a count or commit list even when the source commit is available,
with conflict records carrying index stages instead of inventing a
resolved endpoint.

**REQ-submodule-summary-limit** (behavior): Summary MUST return no records
for limit zero, at most the positive limit's number of commits per
modified child, or all such commits for a negative limit, and at most
one endpoint commit for added or typechanged children, with deleted
children carrying no commits or count at any limit, retaining the
untruncated count separately where known for the other records.

**REQ-submodule-summary-missing** (behavior): Summary MUST preserve a record
whose required submodule commit is unavailable with an unknown count
and no commit list, carrying a warning naming the path and missing
source, destination or both ids when the destination is a gitlink,
suppressing that warning on deletion or conversion to a blob as git's
"Warn: ... doesn't contain commit" cases do, without fetching, while
retaining operational read failures as errors with partial results.

**REQ-submodule-inspect-readonly** (invariant): Status and summary MUST leave
files, configuration, references, index and timestamps unchanged,
retaining each composed read's observation guarantee without claiming
a snapshot across parent and child repositories.

> Submodule status records and summary warnings are returned as structured
> values rather than human-formatted prefix characters or prose lines.
> Status retains list's undeclared-entry result rather than native Git's
> fatal refusal. Native summary ignores an explicit commit when combined
> with files mode; rejecting that combination as an invalid typed option
> preserves explicit-input fidelity instead of silently discarding a
> supplied commit. Update remains REQ-submodule-update and its creation and fetch
> rules below; absorption composes REQ-submodule-absorb and its descendant-link
> rules.

### Update and synchronisation

**REQ-submodule-update** (behavior): Updating an active submodule MUST make
its worktree hold the pointer's commit as the effective `update`
setting says: checkout detaches the worktree's `HEAD` at it; rebase
and merge bring the worktree's branch to contain it; none changes
nothing; a command from the parent's configuration is run under
program permission; a repository just created is always checked out.

**REQ-submodule-guarantee** (invariant, refines REQ-operations-guarantee-named):
Updating or synchronising a submodule MUST proceed in ordered steps, each composed
operation, creating the repository, fetching, checking out, running
the configured command, editing one configuration file, being a step
under its own guarantee, the result or error naming the steps
completed, and a stop between steps leaving a state the listing
reports by its commit relation and change flags.

**REQ-submodule-update-create** (behavior): Updating an active submodule with
no repository at its path MUST create one at the resolver's location
by cloning from the resolved URL, as transport specifies, writing the
`.git` file at the path, before checking it out, subject to
REQ-submodule-gitdir-one-worktree before creating, reusing or linking storage.

**REQ-submodule-update-fetch** (behavior): Updating a submodule whose
repository lacks the pointer's commit MUST fetch it from the
submodule's default remote, by its id where the remote allows,
before acting, failing with the kind transport names where it cannot
be had.

**REQ-submodule-update-inactive** (behavior): Updating a submodule that is not
active MUST change nothing and report it as not initialised.

**REQ-submodule-sync** (behavior): Synchronising an active submodule MUST set
the parent's `submodule.<name>.url` to the declaration's URL, resolved
where relative, and, where the submodule is populated, set the URL of
the submodule's default remote to that URL resolved for the submodule
as REQ-submodule-relative-url says, changing nothing else.

**REQ-submodule-undeclared** (behavior): Updating or synchronising a submodule
pointer with no declaration MUST fail with the undeclared submodule
error.

### Absorption, removal and movement

**REQ-submodule-lifecycle-inputs** (structural): Lifecycle operations MUST
take the parent worktree, named submodule and declaration,
or a gitlink path with no declaration for removal or movement,
resolver, explicit destination for a move, removal force or cached
choice, resolved typed options and file-tree capabilities, the caller's
local-path admission policy, finite lock-wait bounds and cancellation,
with recursion explicitly selected.

**REQ-submodule-lifecycle-check** (behavior): Lifecycle admission MUST check
source and destination path safety and any present declaration,
parent index and `HEAD`,
submodule identity and registration, and all operation-specific
preconditions before its first write, retaining unsafe declaration
precedence, with absence of a declaration refused as undeclared
submodule for absorption but admitted for removal and movement.

**REQ-submodule-lifecycle-exclusion** (invariant): Lifecycle writes MUST
retain parent and affected child operation exclusions and index locks
under the directory hold order, validating the observed paths again
before each step without recursively reacquiring held exclusions.

**REQ-submodule-absorb-check** (behavior): Absorption MUST refuse a resolver
destination occupied by unrelated storage or overlapping another
repository, a repository with linked
worktrees, or storage unable to durably rename the whole git directory
as submodule overlap when its cause holds and otherwise submodule
lifecycle refused, leaving an already absorbed module with valid links
or an unpopulated module without relocated storage unchanged.

**REQ-submodule-absorb** (behavior): Absorption MUST relocate an in-place
git directory to the resolver's submodule area, then write the
worktree's `.git` link and edit the relocated repository's
`core.worktree` through configuration editing, preserving all objects,
references, index and operation state and the parent's gitlink.

**REQ-submodule-absorb-repair** (behavior): Absorption asked after relocation
with a missing or dangling `.git` file or stale reverse link MUST
complete link and configuration publication from the resolver's
relocated repository, including affected descendant links, after
validating the declaration, destination and repository identity under
exclusion, without renaming the directory again or treating that
recognized repair destination as unrelated occupied storage.

**REQ-submodule-absorb-descendants** (behavior): Absorption MUST repair every
populated descendant's gitfile and reverse worktree link affected by
relocation of its storage inside the moved directory, checking those
paths and taking affected exclusions before relocation, independently
of whether recursive absorption of other git directories was selected.

**REQ-submodule-absorb-links** (wire): Absorbed directory links MUST encode
`.git` as `gitdir: ` followed by the relative path from the child
worktree to its repository and LF, with `core.worktree` the reverse
relative path, absorption placing that repository at `modules/<name>/`
without the extension or at its configured destination with it, with
publication subject to REQ-submodule-gitdir-one-worktree rather than replacing
another parent view's child's `core.worktree`.

**REQ-submodule-gitdir-lifecycle** (behavior): Absorption and its link repair
MUST preserve the selected mapping, editing any affected descendant
mapping whose resolved repository path changed with enclosing storage
through configuration editing before publishing its repaired links,
with the existing absorption guarantee covering those atomic edits.

**REQ-submodule-gitdir-remove-move** (behavior): Submodule removal and movement
MUST retain the gitdir mapping while retaining the absorbed repository
at its location, with movement changing the declaration's worktree
path and location-dependent links rather than the submodule name or
repository mapping, and cached removal changing no mapping.

**REQ-submodule-gitdir-remove-choice** (behavior): Explicit removal of a local
submodule configuration section MUST remove its gitdir mapping through
the same atomic configuration edit, without deleting repository
storage or making ordinary gitlink removal imply that edit.

> Native mv and rm retain the mapping. Native submodule deinit removes
> the whole local section, including gitdir; updating with initialisation
> enabled can write the default mapping again. Deleting a retained custom
> mapping is an explicit configuration change, not an effect of removing a
> gitlink.

**REQ-submodule-absorb-guarantee** (invariant, refines
REQ-operations-guarantee-named): Absorption MUST proceed in ordered steps over the atomic
durable directory rename, atomic location-file publication and atomic
configuration edit for the child and every affected descendant,
reporting the last completed step, both locations and unrepaired links
on a stop, without claiming recoverable whole-operation state.

**REQ-submodule-remove-storage** (behavior): Noncached removal MUST refuse
as submodule uses a git directory before depopulation when its cause
holds, independently of force, admitting populated worktrees only when
their repositories and populated descendants' repositories are safely
outside the removed file tree at their absorbed locations.

**REQ-submodule-remove-check** (behavior): Nonforced removal MUST refuse as
submodule lifecycle refused when staged or local changes exist for
noncached removal, or both exist for cached removal, with staged
meaning the gitlink differs from parent HEAD or HEAD lacks that entry,
local meaning the populated child's HEAD differs from the gitlink or
it has tracked changes or nonignored untracked files, ignoring status
suppression settings and admitting an absent worktree.

**REQ-submodule-gitmodules-check** (behavior): Removal and movement MUST
refuse unstaged edits against a stage-0 `.gitmodules` entry as submodule
lifecycle refused before changing paths, also refusing an unmerged
`.gitmodules` for movement or noncached removal but admitting it for
cached removal, which neither edits nor stages that file; declaration
edits use configuration editing on its selected file.

**REQ-submodule-remove** (behavior): Noncached removal MUST depopulate the
child through file-tree removals without deleting its absorbed git
directory, remove its section from `.gitmodules` when declared through
configuration editing, then atomically remove the gitlink and stage
the resulting `.gitmodules` blob only when edited through
index-changes, leaving the parent's `HEAD`
and the saved repository's local configuration unchanged.

**REQ-submodule-remove-cached** (behavior): Cached removal MUST remove only
the parent's index gitlink through index-changes, without absorption,
depopulation, declaration editing or a change to the child's storage.

**REQ-submodule-remove-guarantee** (invariant, refines
REQ-operations-guarantee-named): Removal MUST proceed in ordered steps over individual
atomic file-tree removals, the atomic declaration edit and atomic
parent index replacement, reporting removed paths and each completed
step on a stop, with cached removal atomic over the index alone.

**REQ-submodule-move-check** (behavior): Movement MUST refuse as submodule
lifecycle refused a conflicted or missing source gitlink, missing
destination parent, occupied destination, move into itself, or pending
child installation, preserving unrelated dirty child files and the
gitlink's staged object id rather than replacing it with child HEAD.

**REQ-submodule-move** (behavior): Movement MUST relocate the child worktree
through file-tree rename, edit its declaration's path when present,
repair the
absorbed child's `.git` link and `core.worktree`, then atomically
rename the parent gitlink and stage `.gitmodules` only when edited
through index-changes, keeping any submodule name and repository
location without inventing a declaration for an embedded repository.

**REQ-submodule-move-inplace** (behavior): Moving an unabsorbed child MUST
move its in-place `.git` directory with the worktree, preserving that
layout and repairing any explicit location-dependent configuration
without inventing an absorbed location or `.git` link file.

**REQ-submodule-move-links** (wire, refines REQ-submodule-absorb-links): An absorbed
move MUST apply the absorbed-link encoding to the new worktree and
unchanged repository, repairing affected populated descendants' links
before publishing the parent index.

**REQ-submodule-move-guarantee** (invariant, refines
REQ-operations-guarantee-named): Movement MUST proceed in ordered steps over atomic
durable worktree rename, atomic `.gitmodules` edit, each atomic
location-link and configuration edit, and atomic index replacement,
reporting a stopped relocation's actual paths and unrepaired links
without promising rollback or automatic resumption.

**REQ-submodule-lifecycle-result** (behavior): Lifecycle results and errors
MUST identify old and new paths, repository locations, declarations,
gitlinks and file effects, and applied, failed and unattempted steps,
with cancellation stopping before the next step after completing any
already-visible atomic publication's durability work.

> Native Git `rm` automatically absorbs an in-place git directory before
> removal, even before its dirtiness check. Its old diagnostic
> "uses a .git directory" is not the current behavior. Here absorption
> is explicit: callers compose absorb then remove, and force never
> authorizes losing repository history. Git mv supports both layouts;
> only an absorbed child needs a gitfile and core.worktree rewrite.
> These operations relocate or depopulate a submodule's main worktree;
> they do not invoke the linked-worktree-only move/remove operations.
> A stop after relocation can leave links needing caller-directed
> repair by asking absorption again. Native absorb repairs a dangling
> gitfile after enclosing storage relocation; this operation also
> completes its own missing-link stop. The reported completed prefix
> is not a persisted recovery record.
> Native mv also accepts an embedded repository added as a gitlink
> without .gitmodules. Cached removal checks only stage-0 .gitmodules for
> unstaged edits: with three unmerged stages, cached removal succeeds
> and removes the gitlink. In the same state native movement
> fails with "Cannot change unmerged .gitmodules" after moving the
> directory, leaving the index at sub. Refusing before that move here
> is deliberately stronger. Child dirtiness counts as a local difference
> even when the gitlink equals child HEAD. Ignored untracked files alone
> do not prevent removal.

**REQ-submodule-recursion** (structural): Recursion into submodules by the
parent's clone, fetch, checkout, status and push MUST be an explicit
typed option of higher-level compositions, not a behaviour of the
operations of this document.

## How an operation ends

**REQ-submodule-outcomes** (behavior): A submodule operation that ends MUST end
in success or in failure with an error of one of these kinds: unsafe
declaration, submodule overlap, url refused, undeclared submodule,
submodule uses a git directory, submodule lifecycle refused, submodule
program failed, invalid configuration, program refused,
unsupported format, untrusted, outside root, a kind the repository,
worktree, file-tree, configuration, checkout, index or transport
specifications name for the operations it composes, corrupt, storage
failure, outcome unknown or cancelled.

**REQ-submodule-truthful** (invariant): A submodule operation MUST NOT fail
with an error of any of those kinds unless the cause, or the condition
for reporting it, that the term defining the kind states was present.

**REQ-submodule-kinds** (behavior): The unsafe declaration, submodule overlap,
url refused, undeclared submodule, submodule uses a git directory,
submodule lifecycle refused and submodule program failed errors MUST be
distinguishable by a caller from every other and from every error kind
the other specifications define.

**REQ-submodule-safety-first** (behavior): An operation on a submodule whose
declaration meets the unsafe declaration cause MUST fail with that
error before any submodule repository is opened, any network request
made or any file written, and before cancellation, whether or not the
signal is raised.

**REQ-submodule-cancel** (behavior): A submodule operation that
REQ-submodule-safety-first does not fail, asked while its cancellation signal
is raised, MUST fail with the cancelled error before changing anything.

**REQ-submodule-live** (behavior): A submodule operation asked while its
cancellation signal is not raised MUST succeed when required
declarations are present except admitted undeclared listing entries or
deinit skips, and all acted-on declarations safe, its URLs
and local paths admitted, its locations do not overlap, its options and
selected lifecycle preconditions pass, required exclusions arrive within
their bounds, required programs are permitted and exit successfully, the
repositories it opens and the operations it composes meet
their own conditions for success, and the signal is not raised before
it ends.

**REQ-submodule-command-endings** (behavior): Add, init, deinit, set-url,
set-branch, status and summary MUST use REQ-submodule-outcomes and
REQ-submodule-live, with success returning their specified changes
or observations, partial results retained on a stop, and missing-commit
summary warnings and skipped paths remaining result data, not errors.

## Interoperation

**REQ-submodule-native** (behavior): The commit relations a listing or status
query reports MUST equal the pinned Git oracle's submodule status classifications for
the same parent, declarations, choice and submodule worktrees, and the
change flags its machine-readable worktree status submodule fields, with
the absorbed layout at `modules/<name>/` or the configured gitdir and
the `.git` file being the forms git writes, and absorbed and in-place
layouts being the ones it reads.

> `git submodule status` dies on a pointer with no declaration; here
> the listing reports it as undeclared and goes on, a listed
> divergence. Git ignores a declared path beginning with `-`; here it is
> an unsafe declaration.
