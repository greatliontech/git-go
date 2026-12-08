# Matching providers and regular expression profiles

This document specifies the regular-expression and literal byte-pattern
provider contract (`regex`) and the shipped pure-Go matching
providers (`regex`'s fixed-byte literal matcher and `regex/stdlib`'s Go RE2
and opt-in C-locale POSIX BRE/ERE compiler) under
[architecture](architecture.md) and
[operations](operations.md). External pattern engines (such as PCRE2 or
native-libc/backreference POSIX providers) plug into consumers through the
provider interfaces below without being implemented or shipped in `git-go`.
Fixed strings and the Go-regexp engine retain their grep-level contracts in
[grep](../porcelain/grep.md).
The command baseline is the pinned Git oracle; locale is an explicit input.
The locale profiles are C and C.UTF-8; UTF-8 below names the latter.

## Values

**POSIX engine** (term): a supplied pattern engine implementing
POSIX.1-2017 basic and extended regular expressions in the C locale, with
the GNU extensions specified here.

**Perl-compatible engine** (term): an externally supplied pattern engine
implementing the `PCRE2` dialect selected through compilation options.

**dialect** (term): the grammar, character interpretation and matching
rules identifying an engine's pattern language, including its enabled
extensions.

**match semantics** (term): an engine's rule for selecting an occurrence
and its captures among successful parses, such as POSIX leftmost-longest or
leftmost-first backtracking.

**regex limits** (term): explicit finite bounds on compilation pattern
bytes and nesting, matching steps, backtracking depth and working heap,
carried with an engine request rather than obtained from global state.

**invalid pattern** (term): the error kind whose cause is invalid
pattern syntax or options, or a construct outside the selected
dialect, carrying engine, dialect, pattern, origin and byte error
offset or explicit absence of an offset.

**pattern too costly** (term): the error kind whose cause is an
engine's selected compilation-size, work, depth or memory bound being
insufficient to produce its answer, carrying engine, dialect, phase,
exhausted limit and bound, the observed count when available, and
pattern origin; grep adds path and line for a matching failure.

**engine failed** (term): the error kind whose cause is an allocation
or internal engine failure, an invalid engine answer, a runtime
recursion loop, or a malformed subject requiring UTF validation,
carrying engine, dialect, cause and pattern origin.

## Provider contract and shipped C-locale POSIX profile

**REQ-regex-provider** (structural): Matching consumers MUST accept a
directly supplied immutable matcher independently of a pattern compiler.

**REQ-regex-provider-capabilities** (structural): Its declared capabilities
MUST distinguish boolean matching, occurrence
ranges, captures, byte or character interpretation and required subject
context.

**REQ-regex-provider-boolean** (structural): A boolean-only predicate MUST
be usable where only admission is
needed, without fabricated ranges or a named regex language.

**REQ-regex-provider-unavailable** (behavior): A request
needing unavailable range, dialect, locale, backreference or context
capabilities MUST fail as capability unavailable before producing a result
that claims those capabilities.

**REQ-regex-provider-context** (structural): A matching request MUST be
able to supply the original byte subject, a search interval, line and
buffer boundaries and the permitted surrounding context, with all
returned offsets relative to that subject.

**REQ-regex-provider-slicing** (structural): A sliced-subject request MUST
be an explicit choice, not irreversible loss of the original
subject in the generic matching contract. Consumers select their own
line, suffix or buffer matching policy.

**REQ-regex-provider-lifecycle** (behavior): Matchers MUST state whether
they permit concurrent matching.

**REQ-regex-provider-serialization** (invariant): A consumer MUST serialize
a matcher
that does not, or obtain independent instances from an explicitly
supplied factory.

**REQ-regex-provider-answer** (behavior): Matching MUST preserve exact
bytes, distinguish no
match from failure, retain the provider's cause and obey the architecture
callback contract.

**REQ-regex-profile-selection** (behavior): Git-compatible consumers MUST
receive the provider implementing their selected dialect and locale profile
explicitly, and neither a Go-regexp matcher nor a C-locale backreference-free
POSIX matcher may silently satisfy `PCRE2`, UTF-8 POSIX, or backreference
requests when those capabilities are not supported.

**REQ-regex-posix-dialect** (behavior): When POSIX dialect support is enabled
on the shipped `regex/stdlib` compiler, it MUST implement backreference-free
POSIX.1-2017 BRE and ERE in the C locale with the GNU extensions below,
taking locale as an explicit value without process-locale lookup,
interpreting each character as one byte with byte offsets, and failing as
capability unavailable when UTF-8 locale or a syntactically valid POSIX
back-reference (`\1` through `\9` referring to a closed capture group) is
requested.

**REQ-regex-posix-grammar** (behavior): POSIX compilation MUST recognize
literal bytes, dot, bracket expressions, concatenation, anchors and
repetition, with BRE groups `\(...\)` and intervals `\{m,n\}`,
ERE groups `(...)`, alternation `|`, repetition `*`, `+`, `?` and
intervals `{m,n}`, including exact and open-upper-bound intervals,
and BRE `\+`, `\?`, `\|` as the corresponding GNU operators, with
empty patterns, groups and alternation branches matching empty bytes.

**REQ-regex-posix-escapes** (behavior): Both POSIX dialects MUST implement
GNU `\w`, `\W`, `\s`, `\S`, `\b`, `\B`, `\<`, `\>`, `\'` and
`` \` ``, with C-locale word bytes ASCII letters, digits and underscore,
space bytes HT, LF, VT, FF, CR and space, complements over C-locale bytes,
word/non-word boundaries and word starts/ends, and absolute subject
end/start anchors respectively, with ordinary escaped characters
literal when no operator rule applies and backslash literal inside
bracket expressions.

**REQ-regex-posix-brackets** (behavior): POSIX brackets MUST support
positive and negated lists, unsigned-byte ordered ranges in C, literal
initial `]` and initial or final `-`, and classes `[:alnum:]`,
`[:alpha:]`, `[:blank:]`, `[:cntrl:]`, `[:digit:]`, `[:graph:]`,
`[:lower:]`, `[:print:]`, `[:punct:]`, `[:space:]`, `[:upper:]` and
`[:xdigit:]` with C-locale definitions, plus equivalence classes
`[[=a=]]` and collating symbols `[[.x.]]`, each denoting its single
enclosed byte in the C locale rather than a multibyte collation unit,
a multibyte character there being refused as invalid pattern.

**REQ-regex-posix-newline** (behavior): POSIX matching MUST apply
newline-sensitive semantics by default: dot and negated lists exclude LF,
`^` and `$` match line boundaries as well as subject boundaries,
and a not-beginning-of-line request suppresses only the initial BOL,
with GNU dot also excluding NUL and explicit-length subjects retaining
NUL for other matching constructs, with an explicit disabled-newline
option instead permitting LF in dot and negated lists and restricting
line anchors to subject boundaries.

**REQ-regex-posix-anchors** (behavior): POSIX anchors MUST be recognized
outside brackets everywhere in ERE, with BRE `^` special only at an
expression or branch start and `$` only at an expression or branch
end, including group boundaries, retaining GNU absolute anchors
independently of line-anchor suppression.

**REQ-regex-posix-case** (behavior): Case-insensitive matching MUST fold
ASCII A through Z with a through z in the C locale while leaving other
bytes distinct and applying case matching before bracket negation, and in
the shipped fixed-byte matcher under the UTF-8 locale treat two valid UTF-8
scalar values as equal exactly when Unicode simple single-codepoint uppercase
mapping maps both to one value (so `k` and `K` match each other
but not U+212A, `i`, `I` and `ı` match each other but not `İ`, `ſ`, `s` and
`S` match, and `σ` matches `ς`), leaving malformed UTF-8 bytes distinct
opaque bytes.

**REQ-regex-posix-selection** (behavior): POSIX matching MUST choose the
earliest successful start, then the longest whole match at that start,
then POSIX subexpression priority in opening-parenthesis order with
enclosing groups before their children, giving each subexpression its
leftmost-longest match consistent with the preceding choices and
preferring an empty participating capture to a nonparticipating one.

**REQ-regex-posix-errors** (behavior): POSIX compilation MUST fail as
invalid pattern for a NUL-containing pattern, unclosed group or
bracket, trailing backslash, absent or not-yet-closed back-reference
target, descending range, overlapping ranges such as `[a-c-e]`,
a class or equivalence-class range endpoint such as `[[:digit:]-z]`
or `[[=a=]-z]`, unknown class or collating element, malformed interval
or interval bound above 32767, with unmatched ERE `(` and BRE `\(`
invalid, unmatched ERE `)` literal and unmatched BRE `\)` invalid,
with `a{` and `a{x` invalid, `a{32767}` valid and `a{32768}` invalid,
`[[.-.]]` valid and `[[.space.]]` invalid.

**REQ-regex-posix-repetition** (behavior): POSIX compilation MUST retain
GNU context rules: BRE `*`, `\+` and `\?` are literal at expression
start, after `\(` or `\|`, including after a leading `^`, whereas
BRE `\{` there and ERE `*`, `+`, `?`, `{` at expression start, after
`(` or `|`, or after `^`, are invalid pattern, consecutive BRE
repetitions followed by `*` or an interval are invalid, ERE consecutive
repetitions compose rather than
become lazy or possessive, and `{,n}` in ERE or `\{,n\}` in BRE
denotes a zero lower bound, including `a{,}` as `a*`.

> Native Git compiles POSIX regexes with newline-sensitive mode, adds
> extended mode for `-E` and ignore-case for `-i`. Unlike GNU grep, Git
> rejects `[a-c-e]`. Capture partitioning is not a grep result: glibc can
> return `a`, `a` for `(a|aa)(a?)` on `aa`, whereas POSIX capture priority
> gives `aa`, empty. Both give the same overall range; `regex/stdlib`'s
> capture priority is POSIX.

## Compilation and matching contracts

**REQ-regex-inputs** (structural): Engine requests MUST accept pattern
bytes and origin, dialect, case and newline choices, resolved byte/UTF
and locale options, regex limits and cancellation as values, with
matching taking
an explicit-length subject and BOL status, without reading files,
configuration or ambient locale or using a shared mutable registry.

**REQ-regex-compile-success** (behavior): Successful compilation MUST
return an immutable matcher bound to the exact pattern, dialect,
resolved options and limits, owning all retained pattern data and
safe for concurrent matching without shared per-match mutable state.

**REQ-regex-compile-endings** (behavior): Compilation MUST end only in
that matcher, invalid pattern for grammar or option admission
failure, pattern too costly for exhausted compilation bounds,
engine failed for an engine allocation or internal failure, or
cancelled, returning no partially usable matcher on failure.

**REQ-regex-compile-live** (behavior): Compilation MUST succeed for a
valid pattern and option combination in its declared dialect when
compilation fits the selected limits, allocations succeed and
cancellation stays unraised.

**REQ-regex-compile-precedence** (behavior): Compilation MUST validate
dialect and option values including positive finite bounds first,
then perform bounded syntax admission before checking initial
cancellation, reporting the first encountered admission or bound
failure ahead of that check, then construct the matcher with
cancellation checkpoints.

**REQ-regex-compile-limits** (behavior): Compilation requests MUST carry
non-negative pattern-byte, nesting, compilation-heap, match-step, match-depth
and match-heap limit fields (with default limits supplying `1048576` pattern
bytes, `256` nesting depth, `20 MiB` compile heap, `10000000` match steps,
`10000000` match depth and `20 MiB` match heap, while zero fields leave
provider-specific defaults in effect) and, in shipped pure-Go compilation,
enforce the pattern-byte limit (default `1048576`) in both fixed-byte and
`regex/stdlib` compilation plus the nesting limit (measuring simultaneously
open groups, default `256`) and syntax program/repetition size caps in
`regex/stdlib`, failing as pattern too costly before exceeding an enforced
bound without implicit pattern-size truncation or partial compilation.

**REQ-regex-match-success** (behavior): Successful matching MUST return
either no occurrence or the selected occurrence and its participating
captures as zero-based half-open ranges within the supplied bytes,
distinguishing nonparticipating captures and retaining zero-width
occurrences for grep's own enumeration rules and applying grep's
word filtering and suffix retry rules outside engine selection.

**REQ-regex-match-endings** (behavior): Matching MUST end only in that
answer, cancelled, pattern too costly for an exhausted selected
limit, or engine failed for malformed subjects requiring UTF
validation, runtime recursion loops, allocation failure or an engine
fault, preserving its cause and never converting failure to no match.

**REQ-regex-match-live** (behavior): Matching MUST return its declared
answer for a valid compiled matcher and finite subject when the
required work fits its limits, allocations succeed and cancellation
stays unraised, including successful no-match as an ordinary answer.

**REQ-regex-match-precedence** (behavior): Matching MUST check initial
cancellation before evaluating the subject, then return the first
observed execution failure or exhausted limit, checking cancellation
again before delivering an otherwise successful answer.

**REQ-regex-posix-limits** (behavior): Shipped POSIX NFA matching in
`regex/stdlib` MUST enforce the supplied positive match-step bound
(default `10000000` per start position, whose unit is one NFA state transition
restarting at each candidate start position), failing as pattern too costly
upon step exhaustion, while match-depth and match-heap limits remain
provider-enforced bounds for backtracking or custom-allocator engines.

**REQ-regex-limits-enforcement** (invariant): Engine optimization MUST
preserve successful match semantics and enforce every requested bound
using the engine's documented accounting, with pattern too costly a
resource ending whose reach may differ between conforming
implementations, not a grammar refusal or a no-match answer.

**REQ-regex-cancel** (behavior): Engine cancellation MUST release all
per-call work, leave compiled matchers reusable, and stop before the
next match call, checking after admission during long compilation
or matching at bounded work intervals as well as between match calls,
with grep additionally checking between lines, and with
no worker, timer, process or borrowed subject bytes retained after
return.

**REQ-regex-readonly** (invariant): Compilation and matching MUST leave
caller inputs and repository state unchanged on every ending, with
no persistent cache or side effect and no changing-operation guarantee
needed for these read-only calculations.

## Conformance

**REQ-regex-posix-oracle** (behavior): Shipped C-locale backreference-free
POSIX grammar admission, matching presence and whole-match byte ranges MUST
equal the pinned git's `grep -G` and `grep -E` when that binary shows no
Perl-compatible support under REQ-conformance-pcre-composition's probe in
the C locale, under matching flags and sufficient limits, excluding
searches where git's buffer look-ahead changes the per-line answer, with no
line after the final LF, direct matcher checks for multiline engine subjects
and embedded NULs, and capture priority governed by the POSIX subexpression
rule rather than libc capture partitions.
