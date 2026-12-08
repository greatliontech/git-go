# Pathspecs and path matching

Pathspecs select paths for [tree comparison](compare.md), listings
and walks. They operate on [tree paths](../worktree/filesystem.md)
from the tree's root, with an explicit command prefix rather than a
process current directory. Parsing produces a reusable value; matching
does not parse again. The conformance baseline is the pinned Git oracle.

## Terminology

**pathspec** (term): a finite collection of byte patterns with git's
optional magic, an explicit command prefix and a scope for the case
where no positive pattern is supplied.

**parsed pathspec** (term): the value obtained by interpreting a
pathspec's syntax and prefix, independent of any tree's entries or
attribute answers.

**path selection** (term): a directly constructed selection over paths
and entry kinds, with explicit scope, inclusion, exclusion and attribute
predicates; a parsed pathspec supplies Git-compatible path selection.

**invalid pathspec** (term): the error kind caused by invalid magic
syntax, an unknown magic word or signature, incompatible literal and
glob magic, an empty input item, invalid attribute requirements,
an embedded zero byte, an absolute host path, or a prefix or normalised
pattern path that escapes the tree root.

**attribute rules unavailable** (term): the error kind caused by
matching an attribute-dependent pathspec without supplied attribute
rules, or by supplied rules unable to answer requested attributes,
including those needed for comparison's binary classification.

**path match** (term): the classification of one subject against a
parsed pathspec: no match, recursive match through a literal leading
directory, wildcard match, or exact match, in increasing specificity.

## Parsing and values

**REQ-pathspec-construct** (structural): Path selection MUST admit direct
construction of literal paths, matching choices, positive and negative
items, attribute predicates, command prefix and empty-positive scope,
without magic strings or escaping literal data.

**REQ-pathspec-construction-equivalence** (invariant): Every parsed pathspec
MUST have an equivalent directly constructed selection.

**REQ-pathspec-selector** (structural): Consumers accepting pathspec selection
MUST also accept a supplied selector over root-relative path, entry kind
and explicitly requested attribute answers, yielding selection and
subtree interest or failure, without requiring Git pattern syntax.

**REQ-pathspec-structural-selector** (structural): Tree comparison MUST
also admit selectors over literal entry components,
without flattening a stored slash-containing name into several components
or requiring a filesystem-representable path.

**REQ-pathspec-selection-placement** (invariant): A selector used to restrict
final detected differences MUST NOT implicitly restrict the earlier
detection candidate universe or authorize pruning of possible sources,
with preselection and postselection distinct composition choices.

**REQ-pathspec-compiled-reuse** (invariant): Reusing a library-compiled pattern
or directly constructed selection MUST retain its parsed semantics
without reparsing its original text on each match, independently of the
particular matching implementation chosen.

**REQ-pathspec-selector-answers** (structural): Matching a directory and
admitting its descendants MUST be separate answers.

**REQ-pathspec-selector-interest** (behavior): Unknown descendant interest MUST
permit traversal; a selector may exclude a subtree only when its contract
establishes no descendant can be selected.

**REQ-pathspec-selector-failure** (behavior): Consumers MUST preserve selector
failure causes.

**REQ-pathspec-selector-lifecycle** (behavior): A selector MUST follow the
architecture callback contract, receiving borrowed immutable input and
cancellation, without mutation authority.

**REQ-pathspec-selector-answer-semantics** (behavior): Its answers MUST distinguish
no match from failure and use the same shape-aware traversal and pruning
guarantees as supplied pathspec selections, with early sibling termination
honored only for selectors that explicitly opt into that capability.

**REQ-pathspec-value** (invariant): A parsed pathspec MUST retain the same
meaning across repeated matches and concurrent uses, independently of
changes to the caller's input buffers.

**REQ-pathspec-parse-no-read** (invariant): Parsing MUST NOT read trees,
attribute rules, configuration or the process environment.

**REQ-pathspec-long-magic** (behavior): Parsing MUST recognise
`:(<words>)<pattern>`, with comma-separated words drawn from `top`,
`literal`, `icase`, `glob`, `attr:<requirements>` and `exclude`,
including combinations, repeated flag words and empty word lists.

**REQ-pathspec-bare-attr** (behavior): The bare `attr` word without a colon
MUST be accepted as carrying no attribute predicates, as in git's
parser, rather than treated as the invalid empty `attr:` clause.

**REQ-pathspec-short-magic** (behavior): Parsing MUST recognise git's short
magic after `:`, where `/` means top, `!` and `^` mean exclude, and
an optional terminating `:` separates the signature from the pattern.

**REQ-pathspec-colon** (behavior): A sole `:` MUST select everything under
the explicit command prefix, or the whole tree at the root, as an
empty positive pattern rather than an empty item collection.

**REQ-pathspec-colon-combined** (behavior): A `:` among other items MUST
act as native Git's empty positive pattern at the command prefix,
rather than discard the other items or fail parsing.

> The glossary advises against combining `:` with other items, but
> the pinned parser accepts it. It supplies a positive match; exclude
> items can still remove paths. `::name` spells a pattern beginning
> with `name`, whereas `:(literal):name` names a literal leading colon.

**REQ-pathspec-prefix** (behavior): Non-top patterns MUST be interpreted
relative to the supplied command prefix, defaulting to the root,
normalising `.` and `..` as git does without escaping that root.

**REQ-pathspec-top** (behavior): Top magic MUST disregard the command prefix
and interpret its pattern from the tree root.

**REQ-pathspec-prefix-exact** (behavior): In direct path matching, the
prefix supplied by the caller MUST remain literal and case-sensitive
even when the pattern has icase magic.

> Absolute host paths have no root-independent meaning here; callers
> translate them to tree-relative patterns before parsing.

**REQ-pathspec-no-positive-scope** (behavior): The no-positive scope MUST
be an explicit choice of whole tree or command-prefix subtree,
defaulting to whole tree, as commands differ on their no-argument
scope; an empty pathspec and an exclude-only pathspec use that scope.

**REQ-pathspec-parse-errors** (behavior): Parsing syntactically invalid
input MUST fail with invalid pathspec and no parsed value.

## Literal and wildcard matching

**REQ-pathspec-whole-path** (behavior): Matching MUST use the whole
root-relative subject path, without stripping arbitrary leading
directories or consulting the process current directory.

**REQ-pathspec-literal-first** (behavior): An item's literal path comparison
MUST precede wildcard interpretation, recognising equality as exact
and a leading path ending at a component boundary as recursive.

**REQ-pathspec-directory-prefix** (behavior): A plain directory pattern
MUST match that directory exactly and every descendant recursively,
without matching a merely shared byte prefix such as `a` against `ab`.

**REQ-pathspec-literal** (behavior): Literal magic MUST disable wildcard
and backslash interpretation while retaining literal equality and
directory-prefix matching.

**REQ-pathspec-default-wildcards** (behavior): Without glob or literal
magic, wildcard matching MUST verify the case-sensitive command prefix
and match the remaining pattern against the remaining subject with byte
wildmatch without its pathname flag, so `*`, `?`, and bracket classes can
match `/`.

**REQ-pathspec-wildcard-prefix** (behavior): Wildcard matching MUST verify
and remove only the literal, case-sensitive command prefix (when present)
before matching the item's full relative pattern against the remaining
subject, applying icase only outside the command prefix rather than stripping
mid-component literal prefixes ahead of wildcards.

**REQ-pathspec-one-star** (behavior): Without glob magic, a pattern
remainder consisting of one leading `*` followed by literal non-wildcard
bytes MUST match exactly when the remaining subject is at least as long as
that suffix and ends with its literal bytes, using icase when requested.

**REQ-pathspec-glob** (behavior): Glob magic MUST use byte wildmatch with
its pathname flag on the full item pattern after the command prefix,
so ordinary stars, question marks, and bracket classes do not consume
`/`, and component-boundary `**` rules evaluate against full pattern
components.

**REQ-pathspec-icase** (behavior): Icase magic MUST use git's ASCII case
rules: literal comparisons fold both operands outside the command
prefix; wildmatch folds subject bytes and unescaped pattern letters,
but not escaped letters or individual bracket members, while ranges
also test a folded lowercase subject's uppercase counterpart and
`[:upper:]` accepts folded lowercase letters; bytes outside ASCII
and Unicode normalisation remain unchanged.

**REQ-pathspec-directory-subject** (behavior): A pattern ending in `/`
MUST match the same subject without that slash exactly when the
subject is a directory or submodule tree entry, and not by that rule
when the subject is a regular file, executable file or symbolic link.

**REQ-pathspec-match-class** (behavior): Direct matching of a subject MUST
return the most specific positive path match, or no match if an
exclusion matches, preserving the distinction between matching a
directory exactly and matching one of its descendants recursively.

> For `a/b`, the subject `a/b` is exact and `a/b/c` recursive.
> For `a/b/`, directory or submodule subject `a/b` is exact and regular
> file subject `a/b` does not match. A directory `a` leading toward
> pattern `a/b` has no direct path match, but tree-entry selection
> below retains that directory. Direct subject classification treats
> trees and submodules as directory subjects when matching a trailing
> `/` and classifies component-boundary prefix matches beneath a
> directory pattern as recursive, whereas tree selection combines
> positive and negative entry interest and subtree pruning rather than
> direct path matches alone.

## Attribute predicates and exclusions

**REQ-pathspec-attribute-forms** (behavior): Attribute requirements MUST
mean set for `ATTR`, unset for `-ATTR`, unspecified for `!ATTR`, and
an equal byte-string value for `ATTR=VALUE`, with all requirements
within one attr clause conjoined with the path match.

**REQ-pathspec-attribute-syntax** (behavior): Attribute syntax MUST follow
git's space-separated requirement list, valid attribute names and
escaped attribute values, rejecting empty `attr:`, repeated attr
clauses and invalid names or values as invalid pathspec, but accepting
a nonempty all-space body such as `attr: ` with no predicates.

**REQ-pathspec-attribute-source** (invariant): Attribute-dependent matching
MUST use only the supplied attribute-reader capability for the subject
path, without loading attribute rule files or inferring attributes from
the compared tree or the host worktree.

**REQ-pathspec-attribute-missing** (behavior): Direct matching with
attribute predicates and no supplied attribute rules MUST fail with
attribute rules unavailable, rather than treating every attribute as
unspecified.

**REQ-pathspec-attribute-failure** (behavior): Supplied rules failing to
answer a required attribute request MUST fail matching with attribute
rules unavailable carrying the subject path and the underlying cause.

> An available empty rule set answers unspecified and is not an error.
> Attribute rules themselves are specified in [rules.md](../worktree/rules.md).
> Git's command-line tree comparisons obtain attributes from its
> worktree/index attribute context, not the compared tree. Passing
> equivalent rules reproduces that behaviour; silently consulting
> those locations is deliberately absent here.

**REQ-pathspec-positive-union** (behavior): Positive items MUST combine
by union, with the explicit no-positive scope supplying the candidate
set only when there are no positive items.

**REQ-pathspec-exclude** (behavior): Every candidate matching any exclude
item in direct path matching MUST be removed, regardless of
positive-item specificity or item ordering, with no later inclusion
reinstating it; tree-directory interest is determined separately below.

> Exclude-only means unrestricted candidates in the operation's
> no-positive scope, minus exclusions. There is no exception that
> lets a more specific positive override an exclusion.

## Byte matcher

**REQ-pathspec-byte-unit** (behavior): Wildcard matching MUST operate on
unsigned bytes, not Unicode code points, and match the entire supplied
string rather than an unanchored substring.

**REQ-pathspec-star** (behavior): An ordinary `*` MUST match zero or more
bytes, excluding `/` under the pathname flag.

**REQ-pathspec-question** (behavior): `?` MUST match exactly one byte,
excluding `/` under the pathname flag.

**REQ-pathspec-brackets** (behavior): Bracket expressions MUST match one
byte from their members or inclusive byte ranges, with leading `!`
or `^` complementing the set, an initial `]` literal, and `/` always
excluded under the pathname flag.

**REQ-pathspec-named-classes** (behavior): POSIX bracket classes MUST use
git's ASCII definitions for `alnum`, `alpha`, `blank`, `cntrl`,
`digit`, `graph`, `lower`, `print`, `punct`, `space`, `upper` and
`xdigit`, including git's casefold behaviour for `upper` and ranges.

**REQ-pathspec-escape** (behavior): Backslash MUST escape the following
byte as git wildmatch does, including inside brackets, without shell
unquoting or brace expansion.

**REQ-pathspec-double-star** (behavior): With the pathname flag, a run of
at least two stars occupying a whole component MUST cross directory
separators, with leading `**/` and interior `/**/` matching zero or
more directory components and trailing `/**` matching all below its
leading slash.

**REQ-pathspec-other-stars** (behavior): Other star runs not occupying a
whole path component MUST behave as ordinary stars under the pathname flag
and as unrestricted stars without it, judged against the full pattern
components after the command prefix without rejecting them as parse errors.

**REQ-pathspec-malformed-pattern** (behavior): A malformed wildcard
expression, including an unterminated bracket, trailing escape or
unknown named class, MUST give no wildcard match, not a parsing error.

> Pathspec literal comparison precedes this matcher. Thus pathspec
> `[` matches a file literally named `[` even though the wildcard
> expression `[` matches nothing. This holds with glob magic too.
> Wildmatch itself gives neither braces nor a leading dot any special
> expansion or exclusion. Escaped `/` retains separator rules.
> Because component boundaries are evaluated on the full pattern after the
> command prefix, `:(glob)di**/b.txt` treats `**` as an ordinary star inside
> component `di**` and matches `dir/b.txt` rather than `dir/sub/b.txt`,
> consistent with ignore rules and `:(glob)d*r**/b.txt`.

**REQ-pathspec-wildmatch-native** (behavior): The byte matcher MUST satisfy the
documented byte-level glob semantics across all combinations of the pathname
and casefold flags (literals, `*`, `?`, bracket sets and ranges, POSIX ASCII
character classes, backslash escapes, component-bounded `**`, and non-matching
malformed patterns) in linear time without exponential backtracking, and agree
with native Git ignore and pathspec behavior on well-formed patterns.

## Selection and subtree reads

**REQ-pathspec-tree-shape** (behavior): Tree comparison pathspec selection
MUST evaluate entry interest with recursion off for top-level and on for
both expanded shapes, yielding interesting directories only for top-level
and recursive directory-listing shapes, and descending only for expanded
shapes subject to subtree pruning.

**REQ-pathspec-tree-early-stop** (behavior): Pathspec tree selection MUST
evaluate each stored entry independently without terminating sibling scans
early on out-of-order entries, so noncanonical stored entry sequences such
as `z`, `a` select `a` for pathspec `a` rather than discarding `a` after
visiting `z`, while an explicit sorted-tree selector capability may still
opt into early sibling termination independently.

> For stored entries `z`, `a`: an empty pathspec yields both `z`, `a`;
> `-- a` yields `a`; `-- a z` yields both `z`, `a`; `-- 'a*'` and
> `-- ':(icase)a'` yield `a`. Tree traversal preserves stored entry order
> without sorting entries.

**REQ-pathspec-leading-directory** (behavior): A directory whose path is
equal to, or a literal component-boundary prefix of, an item's path
MUST have entry interest for that item even with recursion off,
without requiring a direct path match or a matching descendant,
comparing its containing path with command-prefix case preserved and
its entry name with icase when requested, even within that prefix;
for a submodule entry, this literal interest applies only to equality
or equality after removing a single trailing slash from the pattern.

> A submodule `sub` has interest for `sub/`, but not for `sub/x`;
> accepting the trailing slash does not permit descent into a submodule.

**REQ-pathspec-wildcard-directory** (behavior): With recursion on, a
directory MUST have entry interest for a wildcard item whenever its
containing directory is compatible with the item's non-wildcard
prefix, even if the entry itself fails wildcard matching; compatibility
compares the common prefix of the containing path and the item's
non-wildcard prefix with the item's prefix and icase rules.

**REQ-pathspec-tree-attributes** (behavior): Attribute predicates MUST NOT
remove a directory's tree-entry interest or trigger attribute lookup
for that directory; predicates apply when considering non-directories.

**REQ-pathspec-tree-exclusion** (behavior): Tree-entry selection MUST select
a non-directory entry when at least one positive item matches and no exclude
item matches regardless of item ordering, and retain positive directory
entry interest unless an unconditional attribute-free exclude item covers
the containing directory or an ancestor, while pruning descent whenever an
unconditional exclude item covers the directory itself or no descendant can
be selected.

> Literal directory-prefix matches and successful wildcard matches
> also give interest, in either recursive setting. With recursion
> off, a wildcard miss alone does not retain a directory. With it on,
> the containing path at the root is empty, so even `Dir` has interest
> for `:(glob)dir/*.txt`; this does not assert a descendant matches.
> Thus `-- dir/a.txt` yields `dir` in top-level, `dir/a.txt` in
> files-only, and both in recursive directory-listing comparisons.
> `-r -t -- '*.txt'` also yields leading `dir` and `dir/sub` rows.
> `-r -t -- dir :!dir` retains `dir` but excludes its descendants.
> Retaining a directory row does not itself require reading its tree;
> selected descendant directory rows can still require that read.

**REQ-pathspec-pruning** (invariant): A pathspec-limited tree comparison
or listing MUST NOT read a subtree when no descendant entry can be
selected by its shape-aware pathspec rules after inclusions and
exclusions, including directory interest in directory-listing shapes.

**REQ-pathspec-pruning-sound** (invariant): Pruning MUST NOT omit a
potentially selected descendant merely because its directory entry
does not itself match, or because an attribute value for the
directory differs from values possible for its descendants.

> A subtree's directory entry can be inspected in its parent without
> reading the subtree object. Unknown descendant attributes permit
> traversal; they are not evidence of exclusion. The read restriction
> does not require probing excluded objects to verify their existence.

## How operations end

**REQ-pathspec-parse-success** (behavior): Successful parsing MUST yield
one parsed pathspec representing every input item and the supplied
prefix and no-positive scope.

**REQ-pathspec-match-success** (behavior): Successful matching MUST yield
the path match determined by this document, with no match being a
successful answer rather than an error.

**REQ-pathspec-parse-outcomes** (behavior): Parsing MUST end in success,
invalid pathspec or cancelled, each only with its defined cause.

**REQ-pathspec-match-outcomes** (behavior): Matching MUST end in success,
outside root, attribute rules unavailable or cancelled, each only
with its defined cause.

**REQ-pathspec-errors-distinct** (behavior): Invalid pathspec and attribute
rules unavailable MUST be distinguishable from one another and from
every inherited error kind.

**REQ-pathspec-parse-error-data** (behavior): Invalid pathspec MUST carry
the offending input item or prefix and the invalid syntax or value.

> Operations using the matcher also retain their own source and
> storage errors. Parsing a malformed wildcard is successful; it is
> malformed magic or attribute syntax that makes a pathspec invalid.

## When success is owed

**REQ-pathspec-parse-live** (behavior): Parsing MUST succeed for valid
syntax and prefix when cancellation remains unraised, irrespective
of whether any tree contains a matching path.

**REQ-pathspec-match-live** (behavior): Matching MUST succeed for a tree
path when required attribute answers are available, selected matching or
selector providers return valid successful answers and cancellation remains
unraised, with no match distinct from provider failure.

**REQ-pathspec-finite** (behavior): Parsing and matching finite inputs
MUST end after finitely many steps when each required attribute
request ends.

## Errors owed ahead of others

**REQ-pathspec-parse-first** (behavior): Invalid pathspec syntax or prefix
MUST fail ahead of already-raised cancellation and without consulting
attribute rules.

**REQ-pathspec-path-first** (behavior): A matching subject that is not a
tree path MUST fail with outside root before cancellation or
attribute access.

**REQ-pathspec-cancel-first** (behavior): A parse or match whose inputs
pass its preceding validation, begun with cancellation already
raised, MUST fail with cancelled before attribute access.

## Interoperation

**REQ-pathspec-native-selection** (behavior): With equivalent prefixes,
no-positive scope and attribute rules, valid pathspec selection MUST
equal the pinned Git oracle's `git ls-files -- <pathspec>` and
`git diff-tree --raw <old> <new> -- <pathspec>` for the same paths,
using no recursion flags, `-r`, or `-r -t` for the corresponding
comparison shape.

> This is a demanding conformance point, including literal-first
> matches of wildcard-looking names, exclude-only selections,
> malformed wildcard expressions and directory subjects. Use byte
> filenames and disable ambient pathspec environment switches in the
> oracle. For a prefixed command, compare root-relative output names,
> not the command's display-relative paths. Directory subject
> classification evaluates direct path matching with directory-subject
> mode enabled.
