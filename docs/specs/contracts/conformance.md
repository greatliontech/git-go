# Conformance

Native git is the oracle for formats, the wire protocol and repository
operations:
where this library promises bytes or results equal to git's, a test
runs both sides and compares; where it knowingly differs, a test
runs both sides and asserts both halves; and for non-wire internal
heuristics, tests verify domain invariants and cross-read
interoperability where an artifact is produced. This document pins how such a
test names the oracle, the environment both sides run in, how it makes
the repositories they work on, what it compares and how, and what a
divergence test owes. Every other specification's oracle statements and listed divergences are
instances of these rules.

[Architecture](architecture.md) distinguishes default operation
conformance from exact compatibility profiles and from direct API and
provider-substitution evidence. A missing optional leaf is not a failed
core capability, nor evidence that its exact profile was tested.

## Terminology

**oracle** (term): the native program whose behaviour a conformance
test compares against: git at the pinned version for everything but
LFS, and the LFS tool at its pinned version for LFS.

**oracle pin** (term): what each oracle binary must report before any
conformance test runs: Git's exact version, source commit, and required
build options (including its linked zlib compressor and the runtime libc
loaded by the binary), and the LFS tool's exact leading `git-lfs/<version>`
token on its version line, all held in one authoritative place read by the
test harness.

**oracle binary** (term): the executable a test runs as the oracle,
named by an explicit path the test harness receives, never found on the
caller's search path.

**oracle environment** (term): the closed environment an oracle run is
given, built from empty: a home and configuration directory the test
owns and leaves empty, no global or system configuration, the C
locale, UTC, fixed identities and times, accelerators, replacements
and automatic maintenance off, non-interactive editors and prompts, no
network, and the variables named below and no other.

**conformance fixture** (term): a repository, worktree or set of files
a test makes for both sides to work on, built by a deterministic recipe
whose steps are oracle commands and, where named, raw file operations.

**oracle recipe** (term): a conformance fixture recipe whose steps run
through the oracle binary, so that what the recipe writes is what git
writes, with any raw file operation it contains named as such.

**conformance comparison** (term): the test's judgement of the two
sides' outcomes, one of: byte equality of named files or streams, data
equality of named values, set equality of named collections, a cross
read in which one side reads what the other wrote, or the two halves
of a divergence test.

**divergence test** (term): a test for a listed divergence that runs
both sides on one recipe and asserts what this library does and what
the oracle does, so that a change in either half fails the test.

## Naming the oracle

**REQ-conformance-profile** (structural): A conformance comparison MUST identify
whether it tests a default operation, a named provider's semantic profile
or an exact Git-compatible composition, with the relevant version, build,
platform and locale recorded as its oracle selection.

**REQ-conformance-profile-exact** (invariant): An exact-profile comparison MUST
include its defined quirks and partial effects rather than reuse the
default operation's divergence exclusions.

**REQ-conformance-provider-suite** (behavior): A provider-specific suite MUST
require only the oracles and providers selected by that suite, reporting
itself refused if a required provider or oracle is absent rather than
making unrelated core or direct-construction tests require that leaf.

**REQ-conformance-api-evidence** (structural): Verification MUST include direct
construction and external-provider substitution evidence under the
architecture contract in addition to native-oracle comparisons.

**REQ-conformance-syntax-independent** (behavior): Direct API evidence MUST exercise
underlying capabilities without constructing a Git revision expression:
reference lookup and ancestry selection, caller-computed reference mappings,
supplied path selectors and local object filters, including literal data
resembling operators and choices without Git spellings.

**REQ-conformance-direct-handoffs** (behavior): End-to-end conformance MUST carry those
direct inputs through their complete selected workflows, testing private
acquisition and verification before publication, guarded mapped-reference
updates, unpersisted object/artifact ownership after return, capture-before-clean and
restore-before-consume ordering, source/selector/provider failures, and truthful
partial outcomes without requiring a parser merely to reach a composition.

**REQ-conformance-adapter-boundary** (invariant): Conformance MUST distinguish local
capability admission from Git grammar and wire expressibility, testing that an
unencodable local object filter fails before the protocol exchange rather than
being weakened, and that a selected Git adapter retains its native inference
and wire-encoding rules without imposing them on literal direct operations.

**REQ-conformance-transformation-evidence** (behavior): Merge and sequence
conformance MUST exercise store-free in-memory analysis without markers
or a store, unchanged conflict status whether or not conflict markers are
synthesized, separate persistence and reference publication, and sequence
resumption alongside the Git-profile oracle tests.

**REQ-conformance-comparison-evidence** (behavior): Comparison conformance MUST
exercise in-memory tree comparisons, supplied scorers/pairers,
preselection versus postselection, and line-difference algorithms
alongside cross-read patch and interoperation comparisons.

**REQ-conformance-graph-evidence** (behavior): Commit-walk and ancestry
conformance MUST exercise standalone commit traversal, parent overrides,
invalid ids and raised cancellation, comparing both checksum-trusted and
verified-correspondence commit-graph and bitmap acceleration with authoritative
object-store results on truncated-time, damaged, and undamaged cache fixtures.

**REQ-conformance-graph-native-profile** (behavior): Native graph comparisons
MUST explicitly select the profile's graph and bitmap settings, preserving
cache-dependent answers as that profile's behavior instead of treating
them as exceptions to transparent acceleration.

**REQ-conformance-raw-evidence** (behavior): Object-store conformance MUST exercise
policy-checked refusal and raw/structural persistence
acceptance over the same malformed and incomplete fixtures, comparing
stored bytes and ids, persistence failure effects, subsequent
interpretation errors and collection behavior rather than treating raw
storage success as graph validity.

**REQ-conformance-binary-explicit** (behavior): A conformance test MUST run the
oracle only through the oracle binary the harness was given, ending
refused when none was given, rather than resolving `git` or `git-lfs`
on the search path.

**REQ-conformance-pin-check** (behavior): The harness MUST run the oracle binary
once per test process to read its version and build options and end
every conformance test refused, reporting what was found and the pin,
when they do not match the oracle pin.

**REQ-conformance-pin-one-place** (structural): The oracle pin MUST be held in
one authoritative place read by the test harness, so that no specification,
library or test source outside the oracle harness, repository
documentation, or divergence listing carries a copy of an upstream
oracle version, commit hash, or upstream source filename or symbol
citation.

The managed Git source is an unmodified checkout at the full upstream commit
recorded in that same pin. The pin also records its acquisition repository,
build arguments and required runtime feature lines. Provisioning is a developer
verification operation, separate from running a conformance fixture.

**REQ-conformance-bootstrap** (behavior): Provisioning the native oracle MUST meet these
conditions:

- An explicitly supplied executable is checked against the pin and either used
  or refused, without silently substituting the managed build.
- Without an override, native-consuming verification tasks prepare a
  repository-local ignored source/build cache before executing their witnesses;
  ordinary library checks do not acquire or build native Git.
- Source acquisition selects the pinned full commit, without patches to upstream
  source. Runtime admission checks the pinned version, source commit, required
  features, compressor and loaded libc.
- A complete cached generation is validated and reused without fetching or
  rebuilding. A changed source or executable is refused rather than reset or
  silently rebuilt in place.
- Concurrent provisioning serializes publication. A failed or cancelled attempt
  publishes no partial generation. Changing the pin or recipe leaves previously
  published generations intact so already selected executables remain usable.

Provisioning may acquire source from upstream or a supplied local clone and use
installed build tools. These prerequisites do not relax the runtime pin. The
managed source/build cache is not a conformance fixture; fixture location and
isolation remain governed by REQ-conformance-fixture-isolated below.

**REQ-conformance-lfs-path** (behavior): An LFS oracle run MUST see a search
path whose first directory holds the pinned git, with the pin check
verifying the git version the tool reports it uses.

> A Git executable can match the pinned version while using a different
> compressor or libc. Finding `git` on the search path establishes none
> of those properties. The LFS tool's Git selection likewise belongs to
> its supplied environment. Compressed bytes of archives and binary patches
> depend on the linked compressor, so a version-only match is insufficient.

## The oracle environment

**REQ-conformance-env-closed** (invariant): An oracle run MUST receive an
environment built from empty holding only `PATH`, `HOME`,
`XDG_CONFIG_HOME`, `LC_ALL`, `TZ`, the `GIT_*` variables this section
names and those a test names for its own purpose, so that no variable
of the harness's own process, `GIT_DIR`, `GIT_WORK_TREE`,
`GIT_INDEX_FILE` or `GIT_CONFIG_COUNT` among them, reaches the oracle.

**REQ-conformance-env-home** (behavior): An oracle run MUST have `HOME` and
`XDG_CONFIG_HOME` set to an empty directory the test owns, so that no
global attributes, ignore rules, credentials or configuration are
read, with `GIT_CONFIG_GLOBAL` and `GIT_CONFIG_SYSTEM` naming an absent
file and `GIT_CONFIG_NOSYSTEM` and `GIT_ATTR_NOSYSTEM` set.

**REQ-conformance-env-locale** (behavior): An oracle run MUST run with
`LC_ALL=C` and `TZ=UTC`, so that collation, case folding, messages and
rendered dates are the C locale's, unless the test is about the locale
and sets `LC_ALL=C.UTF-8` as its subject.

**REQ-conformance-env-identity** (behavior): An oracle run MUST have
`GIT_AUTHOR_NAME`, `GIT_AUTHOR_EMAIL`, `GIT_AUTHOR_DATE`,
`GIT_COMMITTER_NAME`, `GIT_COMMITTER_EMAIL` and `GIT_COMMITTER_DATE`
set to the recipe's values for each step, deterministic per step, and
the library side given the same identities and times as inputs, so
that object ids on both sides are reproducible.

**REQ-conformance-env-clock** (behavior): A test of a rule that reads the clock
or file times MUST set `GIT_TEST_DATE_NOW` for the oracle and give
every expiry the rule reads as an explicit date-string setting, so the
fixed instant applies where git would otherwise read the real clock,
give the library a clock answering the same instant, and set the
modification times of every file the rule reads explicitly on both
sides after the step that wrote or freshened it.

**REQ-conformance-env-accelerators** (behavior): An oracle run MUST have
`core.commitGraph=false`, `fetch.writeCommitGraph=false`,
`gc.writeCommitGraph=false`, `pack.useBitmaps=false`,
`core.multiPackIndex=false`, `core.useReplaceRefs=false`,
`maintenance.auto=false`, `gc.auto=0` and `pack.threads=1` set unless
the test is about one of those and sets it otherwise, since git's
answers and bytes change with them.

**REQ-conformance-env-noninteractive** (behavior): An oracle run MUST have
`GIT_TERMINAL_PROMPT=0`, `GIT_PAGER=cat` and `GIT_EDITOR` and
`GIT_SEQUENCE_EDITOR` set to a program the test supplies, so that no
command waits on a terminal.

**REQ-conformance-env-no-network** (behavior): An oracle run MUST reach only the
fixture and, for transport tests, a server the test itself started on
the loopback interface.

**REQ-conformance-env-hooks** (behavior): An oracle run MUST see no hooks but
those the test installs, `core.hooksPath` pointing at an empty
directory otherwise.

**REQ-conformance-library-host** (behavior): The library side of a
conformance test MUST run with host environment and configuration inputs
built from the same closed environment, home directory and clock as the
oracle's, identities and times passed as inputs, never the ambient host
environment of the developer's machine.

> `GIT_CONFIG_GLOBAL` replaces both `~/.gitconfig` and the XDG
> configuration, but git still reads `$XDG_CONFIG_HOME/git/attributes`
> and `.../ignore`: an attributes file saying `* text eol=crlf` changes
> the blob a recipe writes, which is why the home is an empty
> directory and not merely a redirected configuration. `pack.threads`
> defaults to the machine's CPU count and changes pack bytes.
> `GIT_TEST_DATE_NOW` is honoured by a release build but fixes only the
> instant git's date strings are parsed against; `reflog expire`'s
> default cutoffs, automatic maintenance's history condition and object
> freshening read the real clock (for example, entries dated 1700000000
> all expire under `GIT_TEST_DATE_NOW=1700000100`), which is why expiries
> are given as date strings and stamped files are re-stamped.

## Fixtures

**REQ-conformance-fixture-deterministic** (invariant): A conformance fixture
recipe MUST produce, on every run, identical bytes in everything a
comparison reads, with no clock, randomness or environment read beyond
the oracle environment; bytes no comparison reads, stat data in an
index among them, are outside the promise.

**REQ-conformance-fixture-oracle-made** (behavior): A conformance fixture a
test reads through the library MUST be made by an oracle recipe, so
that what the
library reads is what git wrote, with any raw file operation the recipe
needs — damage, a missing link, a malformed object — named as such in
the recipe beside the oracle steps it follows.

**REQ-conformance-fixture-two-sided** (behavior): A test of an operation that
changes a repository MUST make two conformance fixtures from one
recipe, run the
library on one and the oracle on the other, and compare the two
outcomes.

**REQ-conformance-fixture-cross** (behavior): A test of a format one side writes
and the other reads MUST run the writer on its fixture, hand the
written bytes to the other side as its fixture, and compare what the
reader yields with what the writer was given, in both directions where
both sides write the format.

**REQ-conformance-fixture-isolated** (invariant): A conformance fixture MUST
live under a directory the test creates and removes, outside any
repository the
harness itself runs in, so that no test reads or changes another's
state or the project's.

**REQ-conformance-fixture-layouts** (behavior): A test of a rule that is per
reference layout or per hash format MUST run on each layout and format
the rule names, the recipe parameterised by reference storage format and
object hash format.

> A fixture checked in as bytes would freeze git's output at one
> version; a recipe run through the pinned oracle follows the pin. The
> integrity check's fixtures need what git will not write, so a recipe
> may hold a raw step, named, after the oracle steps that built the
> rest. The cross read is the shape most format promises need: the
> index git wrote read here, packed-refs written here read by git, a
> pack written here verified by native strict pack indexing, a bundle verified
> by git, a push served by one side and sent by the other.

## Comparisons

**REQ-conformance-compare-bytes** (behavior): A conformance comparison of a
format whose
specification promises bytes identical to git's — an object, a
commit-graph, a tar archive, a stash commit, `info/refs` — MUST compare the
complete bytes of the named files or streams, reporting the first differing
offset and both sides' bytes around it on failure.

**REQ-conformance-compare-data** (behavior): A conformance comparison of an
operation's result MUST compare data, not rendered text: reference
names and
values, object ids, index entries, history entries, findings by type
and subject, the fields the operation's specification names, with the
oracle's rendering parsed into that data by a parser the test owns.

**REQ-conformance-compare-sets** (behavior): A conformance comparison a
specification states as a set equality — the objects a store holds and
their reachability
after automatic maintenance, a walk's result where order is not promised, the
packs the repository's `info/packs` names — MUST compare the sets and
report the symmetric difference.

**REQ-conformance-compare-qualified** (behavior): A conformance comparison a
specification qualifies — compressed bytes, pointer-ordered entries,
times the oracle
clamps, the LFS request fields transfer.md names as different — MUST
compare only what the qualification leaves and name the qualification
in the test, never compare the whole and accept a failure.

**REQ-conformance-compare-exit** (behavior): A conformance comparison MUST NOT
compare the oracle's exit status, diagnostic wording or output order
where the specification promises data, since git's messages and
ordering are not contract; refusal as a fact, a non-zero exit, and the
presence of a diagnostic are facts a divergence test's oracle half may
assert.

> Error wording, progress lines and the order of `fsck` findings differ
> between git versions without any contract changing; comparing them
> would make the suite a changelog of git's prose. That git refused is
> a fact worth asserting; what it said is not.

**REQ-conformance-nonwire-heuristics** (behavior): Conformance for non-wire
internal algorithms and heuristic defaults — delta match and base selection,
line-difference tie-breaking and hunk shifting, rename and copy similarity
scoring, three-way conflict coalescing, built-in diff-driver patterns, bitmap
commit and XOR selection, bisection midpoint and skip-away selection, blame
attribution heuristics, describe candidate search, notes fanout layout, fetch
negotiation rhythm, human date parsing, version sorting, patch-mail splitting
and formatting heuristics, config URL-matching normalization heuristics, and
maintenance auto-triggers — MUST verify domain invariants and, wherever an
interchange, protocol, or on-disk artifact is produced, cross-read
interoperability (`git apply`, `git index-pack --strict`, `git fsck`,
`git notes`, `git fast-import`, `git am`, and equivalent native checks) rather
than exact output or tie-breaking identity with native Git's internal
heuristics.

> On-disk and wire formats, canonical object identities, protocol framing, and
> security admission rules require strict conformance because deviations break
> interoperability or repository integrity. Non-wire internal heuristics carry
> no format contract; verifying domain correctness and native cross-read
> acceptance keeps every subsystem independently maintainable without locking
> implementations to another codebase's private tie-breakers or limits.

## Divergence tests

**REQ-conformance-divergence-two-halves** (behavior): Every divergence claimed covered
MUST have a divergence test that runs both
sides on the same recipe and asserts both halves: the
library's behaviour as its specification states it, and the oracle's
state after the command, refusal or diagnostic presence as the listing
describes it.

**REQ-conformance-divergence-fails-both-ways** (invariant): A divergence test
MUST fail when either half changes.

**REQ-conformance-divergence-named** (structural): A divergence test MUST be
named for the behaviour it pins and carry the listing entry's heading
in its description, taking the oracle version from the pin.

**REQ-conformance-tested-marked** (behavior): Coverage reports MUST derive evidence
from test bindings and recorded executions with their selected oracle/input
identities, distinguishing an unexecuted obligation from a passing comparison
without storing a second manually maintained Tested mark in the contract.

**REQ-conformance-build-capabilities** (structural): Oracle selection MUST record its
component availability as well as its version, including NO_PERL, NO_PYTHON,
PCRE support, compressor and native locale/provider dependencies, with command
comparisons selected only for a build that supplies those commands.

**REQ-conformance-build-outside** (behavior): The pinned NO_PERL/NO_PYTHON profile MUST
classify send-email, svn, p4, cvsimport, cvsexportcommit, cvsserver and archimport
as outside that oracle profile rather than executed, passed or dependency-refused;
an explicitly selected profile claiming one of those comparisons instead requires
an oracle build containing it and retains ordinary refusal when unavailable.

**REQ-conformance-wrapper-scope** (structural): Native gui, gitk, citool, scalar and
filter-branch entrypoints MUST remain distinguished from their underlying public
library operations, with UI/process orchestration supplied by the selected host
or executable composition and no claim of whole-command equality inferred from
testing only an underlying operation.

## Performance evidence

Performance verification accompanies a capability's first acceptance and
subsequent changes. Benchmark measurements, diagnostic profiles and
resource-guarantee tests answer different questions: cost under a stated
workload, attribution of sampled work, and compliance with a stated bound.

**REQ-conformance-performance-surface** (structural): Each delivered capability
MUST have a reproducible benchmark population covering its meaningful
public operations and workload dimensions, with representative composed
workloads added as their participating capabilities become available.
Hash formats, selected interpretation and verification policies, supplied
providers, input size and structure, and concurrency are distinct workload
dimensions where they change the work performed.

**REQ-conformance-performance-workload** (invariant): A benchmark MUST perform
and check the declared work, including terminal validation and resource
release where the operation requires them, retaining equivalent semantics
on comparison sides and disclosing setup, teardown, fixture generation
and validation included in or excluded from its timed region. Input or
result reuse does not permit eliding the operation being measured.

**REQ-conformance-performance-evidence** (behavior): Performance evidence MUST
identify its workload and completed work, fixture recipe and scale,
producing source and tool identities, machine, toolchain and build/runtime
selection, limits, concurrency, warm/cold state and observed run conditions,
reporting elapsed cost, bytes allocated and allocation count separately
and retaining unavailable observations as unavailable. Relevant workloads
include existing-object comparison, received-link checking and verified
reads when those capabilities are delivered; historical timings without
reproducible inputs establish no absolute acceptance threshold.

**REQ-conformance-performance-harness** (structural): Benchmark execution,
statistical comparison, and CPU/allocation profile capture and inspection MUST
use Go's standard benchmark harness, `benchstat`, and `go tool pprof`, keeping
raw measurement logs and binary `.prof` profiles in ephemeral gitignored scratch
storage rather than committing profile blobs or adopting external benchmark
harnesses. This is verification tooling, not a runtime dependency of the library
or its public providers.

**REQ-conformance-performance-baseline** (behavior): Acceptance of a capability
or performance-relevant change MUST compare clean before-and-after benchmark
measurements across its affected benchmark population using statistical
significance testing, keeping ephemeral measurement and profile files out of
version control while recording summarized comparison deltas in commit history.
A first baseline without a comparable predecessor establishes measured cost,
not absence of regression; omitted, failed, or noisy contended measurements do
not establish complete performance acceptance.

**REQ-conformance-performance-profiles** (behavior): Performance verification MUST
request CPU and allocation diagnostics for declared representative workloads
at first acceptance and keep the relevant diagnostics current when changed
work or a regression needs attribution, capturing them separately from
statistical measurement processes and retaining each requested diagnostic's
capture, integrity, freshness and compatibility outcome. Missing, failed,
empty or incompatible captures remain explicit incomplete diagnostic
evidence; they neither erase completed measurements nor count as successful
fulfilment of a required diagnostic request.

**REQ-conformance-performance-profile-scope** (invariant): A profile-derived
claim MUST retain the profiler's actual sampling scope and evidence class,
including harness/setup work within the captured process, unresolved
attribution and identity-only support, without interpreting raw totals or
normalized shares as per-operation cost, causal proof, intended-subject
dominance or proof that unsampled work did not occur.

**REQ-conformance-performance-comparison** (behavior): A performance comparison
MUST name its baseline, selected benchmark and metric population, equivalent
completed work, statistical policy and compatibility conditions, keeping
informational comparisons distinct from enforcing regression gates. A
native-Git comparison includes the comparable operation's process, storage
and validation costs or states the measured boundaries' differences; where
no comparable native operation exists, the evidence records that fact
rather than treating a library helper and an entire Git process as equal work.

**REQ-conformance-performance-gate** (behavior): An enforcing performance gate
MUST explicitly select complete requested coverage, admissible fresh
working-tree evidence, compatible known measurement conditions and its
gated metrics, significance and magnitude policy, treating missing or
ineligible required evidence as incomplete rather than clean. Detected
regressions require an explicit acceptance decision or correction; observed
historical variation does not automatically relax the policy. Informational
or explicitly partial comparisons do not establish a complete gate pass.

**REQ-conformance-performance-acceptance** (behavior): A capability's performance
acceptance MUST fulfil its declared measurement and diagnostic obligations
and, wherever a comparable predecessor exists, obtain a complete regression
judgment under REQ-conformance-performance-gate, correcting or explicitly accepting
detected regressions while preserving the gate's actual result. A workload
with no comparable predecessor follows the first-baseline path; missing or
inadmissible evidence for a required predecessor comparison is instead an
acceptance gap, not permission to rename that comparison a first baseline.
Retaining incomplete measurements, profiles or comparisons does not complete
performance acceptance.

**REQ-conformance-performance-resources** (invariant): Evidence for a resource
guarantee MUST observe that guarantee's own accounting boundary and peak
or cumulative quantity, without substituting per-operation allocation
counts, total allocated bytes, sampled profiles or process resident memory
for a differently defined live-memory bound. Benchmark and profile evidence
can supplement, but does not replace, correctness tests of that bound.

**REQ-conformance-performance-isolation** (behavior): Benchmark and diagnostic
executions MUST exclude competing managed heavy work through the machine's
shared/exclusive coordination, retaining observed conditions and explicit
measurement concurrency; CPU affinity alone does not establish isolation
or remove the effects of unrelated host activity from the evidence.

**REQ-conformance-performance-tool-authority** (behavior): Performance acceptance
MUST identify the installed tool and execution path used, respecting that
path's supported evidence and known limitations rather than inferring
authority from a planned tool capability, a successful process exit or
another path's validation. An unavailable required evidence path remains
an explicit acceptance gap, without silently substituting weaker evidence.

## The LFS oracle

**REQ-conformance-lfs-oracle** (behavior): A test of the LFS specifications MUST
use the LFS tool at its pin as the client oracle: the tool against the
library's server, and the tool's client and the library's client each
against one server the test scripts, their requests compared as the
data lfs/transfer.md names under its stated differences, and pointer
and payload bytes exactly.

**REQ-conformance-lfs-both-pins** (behavior): The pin check MUST verify both
oracles when a test process runs LFS tests.

## Non-PCRE oracle composition guard

**REQ-conformance-pcre-composition** (behavior): A default-operation
pattern-matching composition test of the fixed-byte, basic POSIX or extended
POSIX dialect profile MUST verify via an explicit probe that the pinned git
oracle binary does not build in Perl-compatible routing (since a PCRE-built
git routes literal patterns through PCRE2), ending refused otherwise.

> The pinned git is built without PCRE2 and its build-options output does
> not record that choice; probing Perl-compatible pattern execution in the
> oracle environment verifies the non-PCRE build assumption.

## How a conformance test ends

**REQ-conformance-outcomes** (behavior): A conformance test MUST end in pass, in
fail with the comparison's report, or in refused when the pin check
fails or a required oracle binary or selected provider is absent.

**REQ-conformance-refused-reported** (invariant): A suite holding a refused
conformance test MUST report itself as not run against the oracle, with
a non-zero exit, distinct from pass, fail and skip, so that a machine
without the oracle never reports conformance.

> A test that silently skips when git is missing reports a green suite
> that proved nothing. The test runner knows pass, fail and skip;
> refused is reported at the suite level.
