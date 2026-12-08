# Interpreting movement and similarity

Renames and copies are interpretations of snapshots, not stored history
events. Detection consumes structural tree-difference observations and
explicit source inventories. Git's scoring, passes, limits and tie rules
are the supplied profile in [comparison](compare.md); callers can supply
other policies without reimplementing structural traversal.

## Values

**detection policy** (term): the explicitly selected source eligibility,
scoring, search, pairing, source-reuse and result-order rules for movement
interpretation, including a declared score scheme and any search bounds.

**detection evidence** (term): the policy identity, source/destination
occurrences, score and its scheme, selected passes, consumed occurrences
and search-completion or limit facts supporting a reported pairing.

**detection bounds** (term): optional limits on scoring invocations and
content bytes delivered through the operation's supplied content
capability, unbounded when unset, with zero admitting none and negative
values invalid.
They do not measure arbitrary work in caller-owned closures or storage
prefetch beneath the content capability.

**detection limit exceeded** (term): the error kind caused by a required
scoring invocation or content delivery exceeding a supplied detection
bound, carrying the bound, observed count and established partial evidence.

## Inputs and results

**REQ-rename-detect-inputs** (structural): Detection MUST accept structural
observations, the original-side inventories its policy needs, optional
content access, a detection policy, explicit bounds and cancellation as
values, without requiring Git score units or command options.

**REQ-rename-detect-seams** (structural): Scoring and pairing MUST be independently
replaceable supplied behaviors, with a whole detection policy also
available as a supplied composition and Git's profile available as a
ready-made selection.

**REQ-rename-detect-score-scheme** (invariant): A score MUST retain its declared
scheme and comparison semantics, with thresholds interpreted in that
scheme rather than assuming every provider uses Git's 0..60000 scale.

**REQ-rename-detect-facts** (invariant): Detection MUST leave its structural
inputs unchanged and preserve their occurrence identities and side
facts in its evidence, without presenting an inferred pairing as proof
that a historical rename or copy command occurred.

**REQ-rename-detect-destination** (invariant): A destination occurrence MUST be
consumed by at most one reported movement pairing.

**REQ-rename-detect-source-reuse** (invariant): Reusing a source occurrence MUST
be permitted only under the selected policy's explicit copy or retained
source rules, with the result distinguishing reuse from withdrawal.

**REQ-rename-detect-coverage** (invariant): Every selected structural occurrence
MUST remain represented by its original observation or by explicit
pairing-consumption evidence, with unrelated and unconsumed changes
retained rather than disappearing during detection.

**REQ-rename-detect-answer-validation** (behavior): An answer using an unknown
occurrence, conflicting consumption, an invalid score or an unsupported
result kind MUST fail as invalid comparison options with the offending
answer before any affected pairing is yielded.

**REQ-rename-detect-content** (behavior): Scoring MUST obtain content only through
the supplied capability when its policy requests it, propagating failures
rather than converting them to zero similarity and reporting a missing
required content capability as capability unavailable.

**REQ-rename-detect-lifecycle** (structural): Detection callbacks MUST obey the
architecture ownership, cancellation, concurrency and error contracts,
with their score and pairing answers validated before consumption.

## Search scope and interpretation

**REQ-rename-detect-stage-order** (invariant): Detection MUST use exactly its
explicitly supplied candidate domain, with preselection restricting that
domain and postselection restricting only the visible result, retaining
the stage order and domain provenance without silently rerunning pairing
or pruning possible sources according to an output-only selector.

**REQ-rename-detect-search-report** (behavior): Results MUST identify configured
candidate caps, skipped passes, degraded inventories and exhausted
caller bounds, retaining observed counts or explicit unknown remaining
counts rather than claiming an exhaustive search after a cutoff.

**REQ-rename-detect-bound-enforcement** (behavior): Detection MUST enforce its
supplied bounds before the disallowed scoring invocation or content
delivery, ending as detection limit exceeded with partial evidence rather
than treating that refusal as zero similarity or a nonmatch; intrinsic
Git search caps retain their profile's reported limited-result behavior.

**REQ-rename-detect-completeness** (invariant): Detection completion MUST mean
completion under the selected search policy and reported limits, not
proof of a globally best pairing or an unrecorded historical operation.

**REQ-rename-detect-git-profile** (behavior): The supplied Git detection profile
MUST satisfy the scoring, pass-order, limit, and tie-breaking rules of its
comparison contract, while retaining those policy choices in detection evidence.

**REQ-rename-detect-score-rendering** (behavior): Rendering a non-Git score as a
Git similarity percentage MUST require an explicit supplied conversion
with retained scheme provenance, failing as capability unavailable when
none is supplied rather than silently relabeling its numeric value.

**REQ-rename-detect-endings** (behavior): Detection MUST return complete results
with evidence or detection limit exceeded or its source, provider,
validation or cancellation failure,
with finite completion owed when all required demands finish successfully
within supplied bounds and cancellation remains unraised, without implicit
repository writes.

**REQ-rename-detect-precedence** (behavior): Detection MUST reject invalid known
policy options and known candidate descriptors before initial cancellation,
then check cancellation before provider or content invocation, without
converting cancellation to a limited but successful search result.

**REQ-rename-detect-evidence** (behavior): Conformance MUST exercise alternative
scorers and pairers, rejected consumption conflicts, content failures and
limited searches independently of Git-profile equality tests.
