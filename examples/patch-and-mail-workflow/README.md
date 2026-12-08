# Patch & Mail Workflow

Checks diff whitespace hygiene, formats a signed-off threaded RFC 2822 patch series, parses mail headers and structured diffs for an in-memory preview, and applies the mailbox onto a diverged branch with 3-way fallback.

## Packages Used

- `porcelain/diff` (`porcdiff`) — `CheckWhitespace` to flag trailing whitespace before formatting
- `porcelain/patchmail` — `ResolveAutoBase`, `FormatPatch`, `ParseMailInfo`, `ForWorktree`, and `Run` (3-way `am`)
- `diff` & `diff/patch` — `diff.Trees`, `patch.Parse`, `patch.ApplyWireBytes`, and `ThreeWayFallbackAfterFailure`
- `worktree` & `stores/*/mem` — `OpenTreeSession` over pure in-memory stores for applying the series without disk I/O

## Where to Look

- [`main.go`](main.go) — Full contributor-to-maintainer workflow (`runPatchMailShowcase`): whitespace check, `FormatPatch`, `ParseMailInfo` + `ApplyWireBytes` preview, and 3-way `patchmail.Run`.

## Run

```sh
go run .
```

## Related Docs

- [Cookbook](../../docs/cookbook.md)
- [Compatibility & Policy](../../docs/compatibility-and-policy.md)
