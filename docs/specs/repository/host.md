# Host Environment, Trust, and External Program Execution

Native git reads a great deal of its machine without being asked: the
process environment, system and user configuration paths, the home
directory, the clock, who the current user is; and it runs programs that
its configuration names. Core toolbox packages in this library read none
of that on their own (Design Law 4). Instead, individual toolbox packages
accept explicit typed options and narrow callback seams (clocks,
person identities, signers, signature verifiers, external
program hooks, and repository path trust callbacks), while the explicit
host boundary (`host`) and [configuration
translation](configuration.md) (`config/*`) translate host environment
snapshots, system/global configuration sources, and native-Git
compatibility profiles into those typed options. This document defines
the ambient-isolation invariants, host environment snapshots, repository
discovery trust checking, and role-gated external program execution.

## Terminology

**host environment snapshot** (term): an immutable value (`host`)
capturing the explicit environment variables, home and prefix
directories, working directory, effective user identity, process
identity, clock, and filesystem inspection callbacks supplied to an
operation without reading unrequested machine state.

**program permission** (term): the explicit authorizer or callback seam
(`host`) that controls whether an operation may spawn an external
program on the host machine.

**program refused** (term): the error kind whose cause is that an
operation reached a step at which it would spawn an external program, was
not asked to skip that step, and the supplied program permission or
runner did not permit running it.

**trust rule** (term): the explicit callback or like-git ownership
check (`host`) that decides, for a repository found by directory
discovery, whether it may be opened and its local configuration honoured;
the specification of [a repository in a directory](directory.md) says
where it is applied.

**untrusted** (term): the error kind whose cause is that the trust rule
refused a repository that discovery found or that an operation opens
for a caller who did not choose its exact location.

**resolved input** (term): a pure typed option or callback (person identity,
timestamp or clock, signer, signature verifier, or
package-specific options structure) that a core toolbox package accepts
directly without reading host environment variables or `git config` keys.

## Nothing ambient

**REQ-host-nothing-ambient** (structural): Core toolbox packages MUST NOT
read a process environment variable, the identity of the current user,
the wall clock, or an unrequested host file; operations read only the
explicit typed options and callbacks they are given, the confined file tree
(`lib/filetree`) of the repository they operate on (and paths explicitly
referenced by admitted repository metadata such as `objects/info/alternates`,
permitted `config` includes, a `.git` file's `gitdir:` target, or `commondir`),
storage file modification times where a store brick's contract specifies
them, and monotonic elapsed durations for caller-supplied timeouts.

**REQ-host-no-default** (structural): Core toolbox packages MUST NOT
silently fall back to reading host environment variables or global/system
configuration files when an option is omitted; callers opt into host
environment capture and configuration translation explicitly through
`host` and `config/*`.

**REQ-host-core-resolved** (structural): Operations on core toolbox
packages (`lib/*`, Tier 1 domains and protocols, Tier 2 `stores/*` and
`gitdir`, and Tier 3 `policy/*`, `syntax/*`, and `rules/*`) MUST accept
pure typed options and narrow capability seams (such as include
authorizers, trust checkers, program authorizers and runners, and
identity resolvers) with zero ambient environment lookups and zero
`git config` key names outside `gitdir`'s `[core]`/`[extensions]` format
header and `rules/submodule`'s `.gitmodules` parser (Design Law 4).

**REQ-host-immutable** (invariant): A constructed host environment
snapshot or configuration profile MUST NOT mutate after construction;
its settings reflect the snapshot of inputs from which it was built.

**REQ-host-no-import-state** (structural): Importing any package of this
library MUST read nothing from the host machine and register no mutable
process-wide state.

**REQ-host-clock** (behavior): An operation that records a timestamp and
was not given an explicit timestamp value MUST obtain it from the
supplied clock callback seam.

**REQ-host-like-git-variables** (invariant): Like-git translation
(`host` and `config/*`) MUST honour a `GIT_*` environment variable
in a host environment snapshot exactly where the specification of the
feature it belongs to names it, while system configuration path
resolution honours an unset installation prefix rather than probing an
implicit host path when no system path or host snapshot default was supplied.

> Core toolbox packages take pure typed structures and narrow
> interfaces (clocks, person identities, signers, and
> signature verifiers); `host` and `config/*` translate host
> environment snapshots and configuration files into those typed options
> when the caller asks for native-Git compatibility.

## Running programs

**REQ-host-program-permission** (invariant): An operation of this library
MUST NOT spawn an external program on the host machine unless both the
caller's supplied program-execution authorizer permits it and an explicit
program runner is supplied.

**REQ-host-program-refused** (behavior): An operation that reaches a step
at which it would spawn a configured external program, when external
program execution is not permitted or no program runner was supplied,
MUST fail with the program refused error, carrying as data the program it
would have run and the role it would have run it in.

**REQ-host-no-silent-skip** (invariant): An operation MUST NOT silently
pass over a step at which it would run a configured external program
without either running it, failing with program refused, or having been
explicitly asked by the caller's options to skip that step.

**REQ-host-skip-explicit** (behavior): An operation explicitly asked by
caller options to skip a step at which it would run a program (such as
skipping commit hooks or GPG signing) MUST neither run the program nor
fail with program refused for that step.

**REQ-host-own-function** (invariant): An in-process callback or
capability implementation the caller supplies in place of an external
program (for a hook, content filter, merge driver, signer,
signature verifier, or credential helper) MUST be invoked directly without
requiring external program permission.

> Reading a configuration setting and executing a subprocess are distinct
> levels of trust. A caller may translate a user's `user.name` and ignore
> rules via configuration translation while withholding external program
> execution so a cloned repository's config cannot execute arbitrary
> commands.

## Trust

**REQ-host-trust** (behavior): An operation that discovers a repository
by walking directories MUST consult the supplied repository trust rule
for the discovered candidate before opening it or honouring any setting
of its repository-local configuration.

**REQ-host-trust-refused** (behavior): An operation that discovers a
repository that the trust rule refuses MUST fail with the untrusted
error, carrying the path found.

**REQ-host-trust-exact** (invariant): Opening a repository at an exact
directory location the caller explicitly gave MUST NOT consult the
discovery trust rule, except where another specification applies the
trust rule to a repository opened on behalf of a caller who did not
choose it directly (such as a local-path transport remote).

**REQ-host-like-git-trust** (behavior): The like-git ownership trust rule
MUST implement native Git's repository ownership and protected
`safe.directory` / `safe.bareRepository` rules as specified in
[a repository in a directory](directory.md).

## How a host check or program step ends

**REQ-host-kinds** (behavior): The program refused and untrusted errors
MUST each be distinguishable by a caller from every other error kind this
library defines.

**REQ-host-truthful** (invariant): An operation MUST NOT fail with the
program refused or untrusted error unless the cause the term defining the
kind states was present.

**REQ-host-error-data** (behavior): A program refused error MUST carry,
as data, the program and its role, and an untrusted error the path
found.
