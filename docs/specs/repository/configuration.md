# Configuration

Configuration (`config`) is a standalone toolbox package and optional
repository part, not a file-shaped requirement on every repository. This
document defines its ordered sources, native Git's configuration files
as one realisation (`config` and `config/file`), like-git vs. isolated
configuration profiles (`config/file`), and translation of `git config`
keys into pure typed options for toolbox packages (`config/*`, Design
Law 4). [The directory assembly](directory.md) supplies repository config
file paths; [host environment, trust, and external program
execution](host.md) (`host`) supply explicit
environment snapshots, discovery trust, and subprocess authorization.
Reads, typed conversion and edits have success, permitted errors, success
owed and error precedence below.

## Terminology

**configuration** (term): an ordered collection of named settings from
sources labelled system, global, local or worktree, preserving
repeated values and the distinction between no value and an empty one.

**configuration source** (term): an ordered sequence of settings with
a scope and an origin identity, supplied as a value or read from a file.

**configuration origin** (term): a setting's scope, source kind and
identity, and physical line number for a file, or an explicit absence
of line information for a non-file source.

**invalid configuration** (term): the error kind caused by malformed
configuration syntax, an invalid typed value, an invalid include
directive or excessive include depth, or an edit value containing a zero byte.

**invalid key** (term): the error kind caused by a caller-supplied key
or section name outside the syntax specified here.

**configuration conflict** (term): the error kind caused by a set or
single unset selecting multiple entries, or an unset, section rename
or section removal selecting no entry in its target source, or a
worktree edit selection while worktreeConfig is off and the registry
lists a linked worktree.

**expiry cutoff** (term): the result of shared expiry-date conversion:
an epoch-second instant, never-expire, or positive infinity meaning
expire regardless of age; comparison with the cutoff belongs to its
consumer.

**include permission** (term): the explicit authorizer on `config`
include expansion (`config/file`) that specifies which files a
configuration `include.path` or `includeIf.*.path` directive may follow:
any readable file, only files within given root directories, or only
files within the repository's own directories.

**no identity** (term): the error kind (`config/repo`) whose cause
is that an operation records a person identity, was given none as an
explicit option, and the configured fallback identity source supplies
none.

**like-git profile** (term): the compatibility configuration profile
(`config/file`) that loads from an explicit [host environment
snapshot](host.md) the system and global configuration files native Git
reads, applies Git's ownership trust rules, permits unrestricted include
paths, and permits configured external programs via an explicit runner
unless overridden.

**isolated profile** (term): the hermetic configuration profile
(`config/file`) that consults no host environment variable or external
configuration file, carries only the explicit clock, default
person identity, and configuration sources supplied by the caller, confines
includes to repository directories, and refuses all external program
execution.

## Sources, scopes and answers

**REQ-config-sources** (structural, refines REQ-repository-parts): A
configuration MUST admit sources supplied as values as well as files,
without requiring a directory or filesystem for value sources.

**REQ-config-order** (behavior): Reading a configuration MUST enumerate
settings in system, global, local, worktree scope order,
preserving caller-specified source order (including caller-supplied
value sources in their declared scope) within a scope and entry
order within a source.

**REQ-config-repository-sources** (structural, refines
REQ-host-core-resolved): An assembled repository MUST receive its
configuration sources as values, with no implicit ambient sources.

**REQ-config-directory-sources** (behavior, refines
REQ-config-like-git-reads): Directory configuration MUST combine its
local and enabled worktree files with the system and global
sources supplied by its configuration profile.

**REQ-config-isolated** (behavior, refines REQ-config-isolated-profile): Directory
configuration under an isolated profile MUST read only repository
sources and permitted repository-contained includes, adding no system or
global source from the process environment.

**REQ-config-global-order** (behavior): Like-git global sources MUST read
`$XDG_CONFIG_HOME/git/config` before `$HOME/.gitconfig`, using
`$HOME/.config` when XDG_CONFIG_HOME is unset or empty, unless
`GIT_CONFIG_GLOBAL` selects the single replacement source.

**REQ-config-system-selection** (behavior): Like-git system selection
MUST use `GIT_CONFIG_SYSTEM` in place of the installation's
`etc/gitconfig` when supplied, omitting system scope when
`GIT_CONFIG_NOSYSTEM` is true.

**REQ-config-optional-sources** (behavior): An absent optional system,
global, local or enabled worktree file MUST contribute no settings,
without creating the file.

**REQ-config-lookup** (behavior): A successful single-value lookup MUST
yield the last matching setting and its origin, or an explicit absent
answer when no setting matches.

**REQ-config-all** (behavior): A successful all-values lookup MUST yield
every matching setting in source order, including duplicates, with
each setting's origin, or an empty sequence when none matches.

**REQ-config-origin** (behavior): File-origin information MUST name the
file actually containing the setting and its last physical line after
continuations, with included entries retaining the including scope.

**REQ-config-readonly** (invariant): Reading or converting configuration
MUST perform no storage writes and run no program.

**REQ-config-file-read** (invariant): A file-source read MUST take its
bytes from one opened file instance, allowing concurrent atomic
replacement without combining bytes from the old and new files.

**REQ-config-core** (structural, refines REQ-host-core-resolved): Core
operations MUST take resolved options without reading configuration;
translation from keys to options is specified with each feature.

## Keys and file syntax

**REQ-config-key-value** (structural): Configuration access and editing
MUST accept keys directly as section, optional subsection and variable
values, preserving subsection bytes without dotted-key construction.

**REQ-config-typed-options** (structural): Feature configuration adapters
MUST yield typed resolved options and provenance usable independently of
configuration lookup, with direct callers supplying those same values.

**REQ-config-key** (wire): A lookup or edit key MUST consist of a
nonempty section, a dot and a variable, optionally with a subsection
between the first and last dots; section bytes are ASCII letters,
digits or `-`, variable bytes are ASCII letters, digits or `-` with
an initial letter, and a subsection contains no newline or zero byte.

**REQ-config-key-case** (wire): Key comparison MUST fold ASCII case in
the section and variable and preserve subsection bytes exactly.

**REQ-config-section-input** (wire): An edit's section argument MUST be
a nonempty section or `section.subsection`, using the key's section
and subsection syntax and case rules without a variable component.

**REQ-config-section** (wire): A file section header MUST accept
`[section]`, `[section "subsection"]` and legacy
`[section.subsection]`, with letters, digits, `-` and `.` in the
unquoted header, and quoted subsections retaining case while legacy
subsections are folded to lowercase.

**REQ-config-subsection-escapes** (wire): Quoted subsection reading MUST
drop a backslash before the following byte, including `\"` and `\\`,
and reject a newline before the closing quote and adjacent `]`.

**REQ-config-file-lines** (wire): File parsing MUST accept LF and CRLF
line endings, a UTF-8 byte-order mark only at the start, blank lines,
space and tab indentation, and a final line without a newline.

**REQ-config-assignment** (wire): A setting in a section MUST parse as a
variable optionally followed by space or tab and `= value`, with no
equals denoting a valueless setting and an equals with no text denoting
an empty string, including a setting after the header on the same line.

**REQ-config-comments** (wire): Unquoted `#` and `;` in a value, or at
the start of a non-whitespace line, MUST begin a comment lasting to
the physical newline.

**REQ-config-whitespace** (wire): Value parsing MUST remove leading and
trailing unquoted whitespace, preserve internal whitespace verbatim,
and concatenate adjacent quoted and unquoted fragments without adding
separators.

**REQ-config-value-escapes** (wire): Value parsing MUST decode `\n`,
`\t`, `\b`, `\\` and `\"` both inside and outside double quotes,
rejecting every other backslash escape except line continuation.

**REQ-config-continuation** (wire): A backslash immediately followed by
a line ending in a value MUST remove both, retaining indentation on
the next line as value text and retaining the current quote state.

**REQ-config-invalid-syntax** (behavior): A file rejected by git's
configuration grammar, including a variable outside a section, an
invalid variable name, partial byte-order mark or unterminated quote,
MUST fail reading with invalid configuration naming file and line.

## Includes and permitted reads

**REQ-config-include-position** (behavior): A followed `include.path` or
matching `includeIf.<condition>.path` MUST insert the included file's
settings immediately after the directive, retaining the directive
itself in enumeration.

**REQ-config-include-path** (behavior): Include resolution MUST expand
the pathname using supplied [host environment snapshot](host.md) inputs, resolve relative
paths against the including file's directory, and reject relative
includes from a non-file source with invalid configuration.

**REQ-config-include-depth** (behavior): Reading includes MUST accept at
most ten nested include edges below a top-level source, reporting
invalid configuration on an attempted eleventh readable permitted
include, including cycles that reach that depth.

**REQ-config-include-gitdir** (behavior): `gitdir:` conditions MUST match
the selected repository directory, not its `.git` pointer file, using
git pathname wildcards, testing canonical and absolute spelling, with
`gitdir/i:` adding ASCII case-insensitive matching.

**REQ-config-include-pattern** (behavior): A path condition MUST expand
`~/` through the supplied home, replace initial `./` with the
including file's canonical directory matched literally, prepend `**/`
to a nonabsolute pattern, and append `**` to a trailing `/`, treating
embedded `../` literally.

**REQ-config-include-wildcards** (wire): Conditional matching MUST give
`?` and bracket classes one non-separator byte, `*` zero or more
non-separator bytes, and component-boundary `**` the recursive
pathname meaning of git's wildmatch, with backslash escaping pattern
metacharacters.

**REQ-config-include-worktree** (behavior): `worktree:` and `worktree/i:`
conditions MUST apply the path-condition rules to the selected
worktree root, the latter folding ASCII case, with neither matching
when there is no worktree.

**REQ-config-include-branch** (behavior): `onbranch:` MUST match the
resolved symbolic `HEAD` target below `refs/heads/`, without that
prefix, using pathname wildcards and appending `**` to a trailing
`/`, including an unborn branch whose target does not yet exist, with
detached or unreadable `HEAD` not matching.

**REQ-config-include-url** (behavior): A
`hasconfig:remote.*.url:` condition MUST match its pathname wildcard
pattern against any `remote.<name>.url` in the complete permitted
configuration, including later sources, without allowing files
included through that condition to supply URL candidates.

**REQ-config-include-url-cycle** (behavior): A remote URL declaration in
a file reached directly or indirectly through any `includeIf`
condition true during the URL scan MUST fail reading with invalid
configuration, with hasconfig conditions treated as true during that
scan even when they would not match the resulting URL set.

**REQ-config-include-unknown** (behavior): An unknown condition prefix,
or a condition needing repository context that was not supplied, MUST
evaluate false without reading its target.

**REQ-config-include-boundary** (invariant, refines
REQ-host-nothing-ambient): Include reading MUST be confined to paths
authorised by the supplied include permission, resolving targets
through symlinks before reading bytes: any readable file for like-git;
files within the repository and common directories for isolated; or
files within the given roots when the permission names roots.

**REQ-config-include-skip** (behavior): A conditionally active include
outside the permitted paths, or a permitted include whose target is
absent, MUST contribute no entries and produce a skip record with
directive origin, requested path, resolved path when available, and
reason `not permitted` or `missing`.

**REQ-config-include-report** (behavior): Every lookup or enumeration
MUST return the ordered skip records encountered while constructing
its configuration, including with an absent answer, without treating
an unelected conditional include as a skip.

**REQ-config-include-read-failure** (behavior): A permitted include whose
target exists but cannot be read MUST fail reading with storage
failure naming target and directive origin.

> Git silently ignores a missing include and follows readable paths
> outside the repository; here missing and denied includes are
> observable skips. Unreadable permitted files still fail, as git does.
> A disallowed path is not probed for existence. Scope is inherited
> through includes; an absolute include from local scope is still local.

## Protected settings

**REQ-config-protected** (behavior): Honour of `safe.directory`,
`safe.bareRepository`, `uploadpack.packObjectsHook` and
`init.templateDir` MUST select values only from system and global
scopes, retaining local and worktree occurrences in raw
lookups without allowing them to affect those protected consumers.

**REQ-config-protected-includes** (invariant): Protected configuration
evaluation MUST read nothing of the candidate repository, including
repository-local or worktree configuration and reference state, even
for hasconfig URL lookahead.

**REQ-config-protected-context** (behavior): Protected configuration
evaluation MUST supply no repository context to include conditions,
making `gitdir:`, `gitdir/i:`, `worktree:`, `worktree/i:` and
`onbranch:` false.

**REQ-config-ssh** (behavior): `core.sshCommand` MUST remain an ordinary
scoped setting, with running its value subject separately to the
supplied [program permission](host.md).

> Protection is per key, not every key beginning `safe.`. A repository
> cannot whitelist itself through local `safe.directory` or an include
> from that file. Program permission is not implied by any setting.

## Typed values

**REQ-config-boolean** (behavior): Boolean conversion MUST interpret a
valueless entry as true, case-insensitive `true`, `yes`, `on` as true,
`false`, `no`, `off` and an empty value as false, and a valid signed
32-bit git integer as false exactly when zero, rejecting other values
with invalid configuration.

**REQ-config-integer** (behavior): Integer conversion MUST accept an
optional sign and a base-zero integer (decimal, leading-zero octal,
or `0x` hexadecimal), optionally suffixed by one case-insensitive
`k`, `m` or `g` multiplying by 1024, 1024 squared or 1024 cubed,
rejecting absent digits, trailing text and overflow of the requested
signed width, default 64 bits, with invalid configuration.

**REQ-config-path** (behavior): Path conversion MUST replace initial
`~/` using the supplied home, `~user/` using supplied user-home data,
and `%(prefix)/` using the supplied Git installation prefix, leaving
other paths literal and relative paths relative for their consumer.

**REQ-config-path-missing-input** (behavior): Path conversion needing
home, named-user home or installation-prefix data not supplied MUST
fail with invalid configuration rather than querying the machine.

**REQ-config-path-optional** (behavior): A path beginning `:(optional)`
MUST convert to an absent value when the expanded permitted path does
not exist, reporting storage failure on a failed permitted access.

**REQ-config-conversion-origin** (behavior): A typed-conversion error
MUST carry the key, requested type, original value and origin.

**REQ-config-expiry** (behavior): Expiry-date conversion MUST accept a
setting, its origin, an explicit evaluation instant and local
timezone rules, yielding an expiry cutoff without reading an ambient
clock or timezone.

**REQ-config-expiry-special** (behavior): Conversion MUST interpret
case-insensitive `never` and exact lowercase `false` as never-expire,
and exact
lowercase `now` and `all` as
positive infinity, corresponding to native Git's zero and maximum 64-bit
signed timestamp expiry sentinels rather than interpreting expiry `now`
as the evaluation instant.

**REQ-config-expiry-grammar** (behavior): Expiry-date conversion of other
values MUST accept ISO 8601 dates and timestamps, RFC 2822 dates, ANSI C
calendar timestamps, `@<epoch>` and `<epoch> <zone-offset>` forms,
relative `<N> <unit> ago` expressions (with integer or English word counts,
singular or plural second, minute, hour, day, week, month, year, or weekday
units, dots or whitespace as separators, chained relative clauses, and
optional time-of-day overrides), `last <weekday>`, partial calendar dates
and times of day, and the keywords `today`, `yesterday`, `noon`, `midnight`,
`now`, and `never`, rejecting ambiguous or malformed fragments such as
fractional relative counts or undocumented slang.

**REQ-config-expiry-calendar** (behavior): Conversion MUST apply calendar
arithmetic for months and years under the supplied local timezone rules
(preserving wall-clock time across DST transitions where no zone is supplied),
honor explicit numeric or standard named zones where supplied, and evaluate
bare `yesterday` as one day prior to the evaluation instant rather than
rounding to midnight unless an explicit time of day is supplied.

**REQ-config-expiry-absolute** (behavior): Absolute expiry parsing MUST
accept `T` or space between ISO date and time, compact ISO timestamps,
fractional seconds truncated to whole seconds, date parts `YYYY-MM-DD`,
`YYYY.MM.DD`, `YYYY/MM/DD`, `MM/DD/YYYY`, and `DD.MM.YYYY`, optional 12-hour
AM/PM markers, and raw `@<epoch> <zone-offset>` and `<epoch> <zone-offset>`
forms as well as bare `@<epoch>` under REQ-config-expiry-at, without
requiring a stricter RFC-only parser.

**REQ-config-expiry-at** (behavior): Conversion of a bare `@N` for any
non-negative signed 64-bit integer `N` MUST interpret `N` directly as Unix
epoch seconds (using the supplied local timezone's offset at `N`, falling
back to the evaluation instant's offset outside representable calendar
years, when an offset is requested), while `@N <zone-offset>` interprets
`N` as Unix epoch seconds with the explicit zone offset.

> Anchors at evaluation time 1700000000: `@0` → 0, `@1` → 1, `@100` → 100,
> `@1700000000` → 1700000000.

**REQ-config-expiry-invalid** (behavior): A valueless, empty, unparseable,
or out-of-range expiry setting, or missing evaluation or timezone facts
needed for conversion, MUST fail as invalid configuration with key, original
bytes, requested expiry type and origin under REQ-config-conversion-origin.

**REQ-config-expiry-shared** (structural): Translation of maintenance
expiry settings, including gc.pruneExpire, gc.worktreePruneExpire,
gc.reflogExpire, gc.reflogExpireUnreachable, their per-reference
variants and gc.logExpiry, and worktree-prune and graph-expiry date
options MUST use this conversion before supplying resolved cutoffs
to their core operations, mapping never-expire to epoch-zero cutoff
for worktree pruning under REQ-worktree-directory-prune-input rather than disabling
that operation's non-age eligibility checks.

> With evaluation time 1700000000 and UTC, `2.weeks.ago` yields
> 1698790400 and `yesterday` yields 1699913600. ISO timestamp
> `2023-11-14T22:13:20Z`, RFC date
> `Tue, 14 Nov 2023 22:13:20 +0000` and `@1700000000` all yield
> 1700000000. Special values remain tagged cutoffs, not machine-width
> sentinels leaked into core operations. Pathname expansion facts come
> from the [host environment snapshot](host.md).
> `Never` and other case variants yield zero. Bare `@0` yields 0 directly
> as Unix epoch zero. Fractional-looking relative inputs such as
> `1.5.weeks.ago` are rejected as invalid.

## Patterns, URL matching and blob sources

**REQ-config-key-pattern** (behavior): A key-pattern lookup MUST match
the supplied extended regular expression, under the
[POSIX engine](../contracts/regex.md), against each setting's canonical
key, the section and variable in lowercase and the subsection as
stored, yielding every matching setting with its key and origin as
REQ-config-all yields them.

**REQ-config-value-pattern** (behavior): A value pattern MUST select,
among the settings a key or key pattern selects, those whose value,
the empty string for a valueless setting, the extended regular
expression matches, or does not match when the pattern begins with
`!`, that byte removed; a fixed value instead selects the settings
whose decoded value equals the supplied bytes exactly.

**REQ-config-pattern-invalid** (behavior): A key or value pattern that
does not compile as an extended regular expression MUST fail the
operation with the POSIX engine's invalid pattern error before any
source is read.

**REQ-config-pattern-edit** (behavior): A set, replace-all, unset or
unset-all given a value pattern MUST take the direct entries the
pattern selects as its selection, in place of selection by exact
value, with the cardinality rules of each edit unchanged.

**REQ-config-url-lookup** (behavior): A URL-matched lookup of
`section.key` MUST yield the value of the `section.<url>.key` setting
whose URL best matches the supplied URL under REQ-config-url-match, else
the value of `section.key`, else an absent answer; a lookup of
`section` alone yields, for every key with such a matching or plain
setting, that best value with its key.

**REQ-config-url-match** (behavior): A configuration URL MUST match the
supplied URL when, after git's URL normalization of both, their
schemes agree, their ports agree, a user name in the configuration
URL equals the supplied one, their hosts agree with `*` standing for
one whole host component, and the configuration path equals the
supplied path or is a prefix of it ending at a `/` boundary; among
matches the longest host wins, then the longest path, then one with
a user name, and a configuration URL that does not normalize matches
nothing.

**REQ-config-blob-source** (behavior): A blob configuration source MUST
read its bytes from the blob a supplied
[revision expression](../revisions/expressions.md) names, with origin
kind blob and the expression as identity, failing the read with the
expression's or read's error when it names nothing or not a blob.

**REQ-config-blob-readonly** (invariant): A blob source MUST NOT be the
target of an edit.

**REQ-config-comment** (wire): An edit given a comment MUST place, after
the value on each line it writes or replaces, the comment as is when
it begins with ASCII blanks followed by `#`, one space and the comment
when it begins with `#`, and ` # ` and the comment otherwise, refusing
a comment containing LF as invalid configuration before changing
storage.

**REQ-config-lock-timeout** (behavior, refines REQ-config-core): Like-git
translation MUST resolve `core.configLockTimeout`, in milliseconds
with default 1000, to the edit's lock wait bound, zero meaning one
attempt and -1 refused as invalid configuration.

**REQ-config-lock-pid** (behavior): Like-git translation of
`core.lockfilePid` set to true MUST have each native lock file the
library creates under REQ-filesystem-lock-create accompanied by a file named
with `~pid` inserted before `.lock`, holding `pid `, the process id in
decimal and LF, created exclusively and removed with the lock.

**REQ-config-index-version-choice** (behavior): Like-git translation of `pack.indexVersion` MUST refuse a version other than 1 or 2 as invalid pack options, and otherwise select version 2.

**REQ-config-reverse-read-choice** (behavior): Like-git translation of `pack.readReverseIndex` set to false MUST have the store derive every reverse mapping in memory, leaving present `.rev` files unread.

**REQ-config-shared-translation** (behavior, refines REQ-config-core): Like-git translation MUST resolve `core.sharedRepository` as `umask` or false to umask, `group`, true or a valueless setting to group, `all`, `world` or `everybody` to everybody, octal `0`, `1` and `2` to umask, group and everybody, and another octal number to that exact mode, refusing a mode without owner read and write as invalid configuration.

**REQ-config-durability-translation** (behavior, refines REQ-config-core): Like-git translation MUST parse `core.fsync` as a comma-separated list applied to the platform default `pack`, `core.fsyncMethod` as `fsync`, `writeout-only` or `batch`, and `core.fsyncObjectFiles` as a boolean adding or removing `loose-object`, reporting them as resolved values while the store's durability rules apply unchanged.

**REQ-config-creation-translation** (behavior, refines REQ-config-core): Like-git translation MUST accept `core.createObject` as `link` or `rename`, both resolving to the store's publication under REQ-object-directory-publish-loose and REQ-object-directory-publish-name-exists.

**REQ-config-memory-translation** (behavior, refines REQ-config-core): Like-git translation MUST accept `core.packedGitWindowSize`, `core.packedGitLimit` and `core.deltaBaseCacheLimit` as git integers with unit suffixes, defaults 1 GiB, 32 TiB and 96 MiB, reporting them as resolved values on which no read result depends.

**REQ-config-compat-format** (behavior): Compatibility-format configuration validation MUST accept an undeclared `extensions.compatObjectFormat` extension as disabled and, when declared, require repository format version `1` and a non-empty format name that parses to a valid hash format distinct from the native storage hash format, failing as an unsupported format with declaration `"extensions.compatObjectFormat"` on any violation.

**REQ-config-prefer-symlink-refs** (behavior, refines REQ-config-core): Like-git translation MUST accept `core.preferSymlinkRefs` as a boolean setting that resolves to the files reference store's textual `ref:` symbolic-reference encoding (REQ-reference-files-symlink-write), never enabling filesystem symlink creation.

**REQ-config-files-ref-timeouts** (behavior, refines REQ-config-core): Like-git translation MUST resolve `core.filesRefLockTimeout`, in milliseconds with default 100, to the files reference store's per-reference and reflog lock wait bound, and `core.packedRefsTimeout`, in milliseconds with default 1000, to the `packed-refs.lock` wait bound, with zero meaning one attempt and any negative value (including `-1`) refused as invalid configuration.

**REQ-config-reftable-translation** (behavior, refines REQ-config-core): Like-git translation MUST resolve `reftable.blockSize` to the reftable writer's block size (REQ-reftable-writer-options), zero or absence meaning 4096 and a value below 0 or above 16777215 refused as invalid configuration; `reftable.restartInterval` to the restart interval, zero or absence meaning 16 and a value below 0 or above 65535 refused; `reftable.indexObjects`, default true, to whether object blocks are written; `reftable.geometricFactor`, zero or absence meaning 2 and a value below 0 or above 255 refused, to the compaction factor of REQ-reftable-auto-select; and `reftable.lockTimeout`, in milliseconds with default 100, to the list-lock wait bound, zero meaning one attempt and any negative value (including `-1`) refused as invalid configuration.

> These are `git config get --regexp`, `--value=<pattern>`,
> `--fixed-value`, `--url=<url>`, `--blob` and `--comment`; `--show-names`
> is rendering of the key a lookup already carries, and the url
> listing prints keys. For example, a `cookieFile` set under the
> subsection `https://example.com/path/` answers
> `--url=https://example.com/path/x`, the plain `http.sslVerify`
> answers `--url=https://other.com/`; `--value='!^b'`
> selects the non-matching values; a comment `why` is written ` # why`,
> `# why2` as ` # why2`, `  # why3` as is, and an empty comment as
> ` # `. Git waits without bound for `core.configLockTimeout=-1`,
> `core.filesRefLockTimeout=-1`, `core.packedRefsTimeout=-1`, and
> `reftable.lockTimeout=-1`, listed divergences. The pid file beside a lock is git's
> `index~pid.lock` form; the library's own coordination files take no
> pid file, since they are locks on open descriptions, not lock files.

## Editing one source

An edit selects one source explicitly. Edits match direct entries of
that source, not expanded includes.
Selection by value below means exact decoded-value equality, including
the valueless distinction; omission selects every occurrence of a key.

**REQ-config-edit-local-source** (behavior): A directory's local edit
selection MUST target common `config`.

**REQ-config-edit-worktree-source** (behavior): A worktree edit selection
MUST target the selected repository directory's `config.worktree`
when worktreeConfig is on, otherwise target common `config` when the
registry lists no linked worktree, or fail with configuration conflict
when it lists one.

**REQ-config-set** (behavior): A successful set MUST replace its single
selected direct entry, or append one when none matches, failing with
configuration conflict when more than one matches.

**REQ-config-add** (behavior): A successful add MUST append one direct
entry for its key without removing an existing occurrence.

**REQ-config-unset** (behavior): A successful single unset MUST remove
its one selected direct entry, failing with configuration conflict
when the number selected is not one.

**REQ-config-unset-all** (behavior): A successful unset-all MUST remove
every selected direct entry, failing with configuration conflict when
none matches.

**REQ-config-replace-all** (behavior): A successful replace-all MUST
replace all selected direct entries with one new entry at the last
selected position, or append it when none matches.

**REQ-config-rename-section** (behavior): A successful section rename
MUST change every matching direct section header to the supplied new
section, retaining its settings and order, including when the target
section name already occurs.

**REQ-config-copy-section** (behavior): A successful section copy MUST
append, after the last matching direct section, a copy of each matching
section under the supplied new section name with its settings and order
retained, as `git config --rename-section`'s copying form and `branch
--copy` write it, leaving the source sections as they were.

**REQ-config-remove-section** (behavior): A successful section removal
MUST remove every matching direct header and its settings, leaving
unselected sections and standalone comments unchanged.

**REQ-config-section-absent** (behavior): A rename or remove-section
selecting no direct section MUST fail with configuration conflict.

**REQ-config-edit-zero** (behavior): An edit given a value containing a
zero byte MUST fail with invalid configuration before changing storage.

**REQ-config-edit-preserve** (invariant): Editing MUST preserve every
byte outside selected setting records or renamed or removed headers,
including unrelated comments, spacing, order, line endings and BOM.

**REQ-config-edit-records** (wire): A selected setting record MUST span
its indentation through its final physical line ending, including
continuations and its inline comment, but excluding a same-line
section header and preceding standalone comments.

**REQ-config-edit-insertion** (wire): New entries MUST be inserted at
the position after the last setting of the last matching section,
before its trailing comments, or after its header if it has no
settings, or in a new section appended to the file when none matches,
adding a separating newline when required for valid syntax.

**REQ-config-edit-encoding** (wire): New or replaced values MUST use git
double-quote and escape syntax preserving their decoded bytes,
including leading or trailing whitespace, comment characters, quotes,
backslashes, tabs, backspaces and newlines.

**REQ-config-edit-header-encoding** (wire): New or renamed section
headers MUST use `[section]` without a subsection, or
`[section "subsection"]` with one, escaping each subsection quote as
`\"` and backslash as `\\`, preserving the subsection's decoded bytes.

**REQ-config-edit-origin** (behavior): Changed entries in a value source
MUST carry that source's scope and identity with absent line
information, with file edits obtaining new origins from their new
physical lines on the next read.

**REQ-config-edit-includes** (invariant): Editing a file MUST change only
that file, never an included file, even when the selected key's
winning value came from an include.

**REQ-config-edit-lock** (structural, refines REQ-filesystem-lock-create): A file
edit MUST exclusively create `<target>.lock` before reading the direct
entries it will change, holding it until publication or abandonment.

**REQ-config-edit-absent-file** (behavior): An absent edit target MUST
be treated as an empty source, allowing set, add and replace-all to
create it while unset and section edits apply their absence rules.

**REQ-config-edit-wait** (behavior, refines REQ-filesystem-lock-wait): A file edit
unable to acquire its lock within the caller's finite nonnegative wait
bound MUST fail with lock held carrying the lock path, with zero
allowing one attempt.

**REQ-config-edit-publish** (wire, refines REQ-filesystem-publish-bytes): A changed
file MUST be published by writing complete replacement bytes to its lock
file, syncing them, atomically renaming the lock over the target and
syncing the containing directory before success.

**REQ-config-edit-noop** (behavior): An edit producing identical bytes
MUST leave the target unchanged and remove only its own lock.

**REQ-config-edit-guarantee** (invariant, refines REQ-operations-guarantee-named):
An edit of one source MUST be atomic, its subject being that source's
file, published whole by REQ-config-edit-publish.

**REQ-config-edit-abandon** (invariant, refines REQ-filesystem-publish-abandon): An
edit failing before rename MUST leave the target unchanged and remove
only its own lock file.

**REQ-config-edit-unknown** (behavior, refines REQ-filesystem-publish-unknown): An
edit whose rename may have taken effect but cannot establish durability
MUST report outcome unknown carrying the target and whether rename is
known to have completed.

**REQ-config-edit-late-cancel** (behavior, refines
REQ-filesystem-publish-late-cancel): Cancellation observed after rename MUST
leave the edit completing durability, reporting success when established
and outcome unknown otherwise.

**REQ-config-value-edit** (behavior): Editing a writable non-file source
MUST apply the same selection and value changes atomically to that
source, preserving origins of unselected entries.

> Git also rewrites the selected line and its inline comment. Section
> removal here retains standalone comments even inside that section;
> native section removal can discard them. Mandatory durability and
> explicit outcome unknown strengthen git config's ordinary lock and
> rename. Exact value selectors are values; the native pattern
> selectors are REQ-config-value-pattern and REQ-config-pattern-edit.

## Endings, success owed and precedence

**REQ-config-read-outcomes** (behavior): Reading, enumeration or lookup
that ends MUST end in its specified answer or invalid key, invalid
pattern, invalid configuration, storage failure, cancelled or, for a
blob source, an error of the expression or object read it needs, each
only when its defined cause is present.

**REQ-config-convert-outcomes** (behavior): Typed conversion that ends
MUST end in the specified value or invalid configuration, storage
failure for a permitted optional-path read, or cancelled, each only
when its defined cause is present.

**REQ-config-edit-outcomes** (behavior): An edit that ends MUST end in
success or invalid key, invalid pattern, invalid configuration,
configuration conflict, lock held, storage failure, outcome unknown or
cancelled, each only when its defined cause is present.

**REQ-config-kinds** (behavior): The error kinds defined here MUST each
be distinguishable from every other library error kind.

**REQ-config-error-origin** (behavior): Invalid configuration MUST name
the failing source and physical line where available, and a
configuration conflict the selected source and key or section, or the
worktree selection and linked registration preventing that selection.

**REQ-config-precedence** (behavior): A configuration operation MUST
reject invalid caller keys, section names or patterns first, then
already raised cancellation before source access, then syntax errors
before selection conflicts or typed-value conversion errors.

**REQ-config-read-live** (behavior): Reading, enumeration or lookup MUST
succeed when keys are valid, all selected and followed sources decode,
permitted reads succeed or qualify as missing skips, include rules
are met, and cancellation remains unraised.

**REQ-config-convert-live** (behavior): Conversion MUST succeed for an
admissible value when its needed expansion facts are supplied,
permitted path reads succeed and cancellation remains unraised.

**REQ-config-edit-live** (behavior): Editing MUST succeed when its key,
section and value are valid, its source selection is permitted,
direct input records decode, its entry selection has the required
cardinality, storage accepts the replacement, its lock becomes
available within the supplied bound, durability demands succeed and
cancellation remains unraised.

**REQ-config-termination** (behavior): A configuration operation MUST end
when its finite inputs and required reads, writes and lock demands
are answered.

## Interoperation

**REQ-config-native-write** (wire): Every configuration file written
here MUST parse in the pinned Git oracle with the same ordered decoded
settings.

**REQ-config-native-read** (behavior): For the same permitted sources
and repository context, raw enumeration MUST match
`git config --list --show-origin --show-scope` in keys, values, order
and scopes, apart from the separately returned include-skip records
and physical line data not displayed by that command.

## Identity resolution and ready-made profiles

**REQ-config-identity** (behavior): An operation that records an author,
committer, tagger or reflog person identity and was not given one as
an explicit typed input MUST resolve it from the supplied identity
resolver (or like-git translation of `GIT_AUTHOR_*`, `GIT_COMMITTER_*`,
`author.*`, `committer.*`, `user.name`, `user.email`, and
`user.useConfigOnly`, stripping Git identity crud characters), and fail
with the no identity error when none is available.

**REQ-config-identity-error** (behavior): The no identity and
unsupported format errors MUST each be distinguishable by a caller from
every other error kind this library defines, reported only when their
defined cause is present, with a no identity error carrying the
operation and role that needed an identity.

**REQ-config-like-git-reads** (behavior): The like-git configuration
profile MUST translate the supplied host environment snapshot and the
system and global configuration sources native Git reads (including
those selected by `GIT_CONFIG_SYSTEM`, `GIT_CONFIG_NOSYSTEM`, and
`GIT_CONFIG_GLOBAL`) together with repository local and enabled worktree
configuration files into expanded configuration views and typed
options for toolbox packages.

**REQ-config-like-git-programs** (behavior): The like-git configuration
profile MUST permit configured external programs unless the caller
overrides program permission on the profile.

**REQ-config-like-git-includes** (behavior): The like-git configuration
profile's include permission MUST allow following `include.path` and
`includeIf.*.path` targets to any readable file, matching native Git.

**REQ-config-isolated-profile** (behavior): The isolated configuration
profile MUST consult no environment variable, no configuration source
outside the repository, no home directory and no external credential
source; it uses only the clock, default person identity, and extra
configuration sources the caller built it with, a trust rule that accepts
discovered repositories, an include permission confined to the
repository's own directories, and a program permission and runner that
refuse all external subprocesses without probing live host process IDs.

**REQ-config-isolated-reads** (structural): Constructing or using an
isolated configuration profile or isolated store-option translation MUST
read nothing from the host environment or filesystem outside the
explicitly supplied repository directories.
