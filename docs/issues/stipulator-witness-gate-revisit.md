# Revisit `Taskfile.yml` verification gates and witness execution once `stipulator` is fixed

Lands: immediately after `stipulator` resolves witness-discovery and selective-execution blowups (and view-verb non-zero exit / unified `check` ergonomics); user-authorized deferral while `Taskfile.yml` runs `go test -race -count=1 ./...`, `task test:examples`, `task test:oracle`, `stipulator compile`, and fail-closed `stipulator verify --no-test`.

## Affected files

- `Taskfile.yml` (`spec:verify`, `check`)
- `.stipulator/policy.textproto`

## Context and blocking causes

Running `stipulator verify` (with witness execution enabled) inside `task check` currently takes ~51–55 minutes per pass despite `task vet`, `task test` (all packages with `-race -count=1`), `task test:examples`, and `task test:oracle` (all `gitgo_oracle` packages with `-race -count=1`) completing end-to-end in ~92 seconds:

1. **Witness/freshness discovery overhead:** `phase discovery` builds witness and freshness seeding graphs across both `oracle` (`75` packages) and `race` (`131` packages across the `132`-package module) build selections before executing any test. Even `stipulator verify --no-test` takes ~3–3.5 minutes at the current `132`-package scale (though far below full witness execution's ~50+ minutes).
2. **Redundant `oracle` and `race` witness execution:** `phase execution` re-runs the `oracle` selection (with `.ref/git-oracle` path bracketing and uncacheable `rapid` property witnesses that re-execute on every invocation) and the `race` selection across all packages immediately after `task test` and `task test:oracle` have already executed 100% of both suites uncached.
3. **View-verb zero exit code on broken/stale bindings:** `stipulator verify` reports summary counters as a view command and exits `0` even when `broken`, `stale`, `shapeMismatch`, `shapeUnpinned`, `problems`, `rehash`, `unverified`, or `outsidePolicy` is non-zero, requiring an explicit fail-closed JSON counter assertion in `Taskfile.yml` unless `stipulator check -q` is used.

While `stipulator` is being fixed upstream, `task check` executes `task vet`, `task test`, `task test:examples`, `task test:oracle`, `stipulator compile`, and `stipulator verify --no-test` with a fail-closed check requiring all eight error counters (`broken`, `outsidePolicy`, `problems`, `rehash`, `shapeMismatch`, `shapeUnpinned`, `stale`, `unverified`) to equal `0`.

## Resolution checklist

1. Upgrade to the fixed `stipulator` release once witness discovery, `.ref/git-oracle` bracketing / `rapid` witness execution overhead, and gate exit semantics are resolved.
2. Re-evaluate the unified `Taskfile.yml` `check` / `spec:verify` workflow (e.g., whether `stipulator check -q` or `stipulator check --full -q` should drive test + oracle execution directly instead of running `go test` twice, or how `test`, `test:oracle`, and `spec:verify` should compose without duplicate test runs) and review `.stipulator/policy.textproto` `bracket_paths` / timeouts.
3. Verify both clean passes and deliberate failure modes (broken symbol binding, stale spec pin, failing `race` witness, failing `gitgo_oracle` witness) exit with the expected status codes in bounded wall time.
4. Delete this issue doc and its entry in `docs/issues/README.md`.
