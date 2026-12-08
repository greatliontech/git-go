# Git CLI Compatibility Stack

Demonstrates assembling `git-go`'s opt-in CLI compatibility layer explicitly: protected-before-local configuration loading, `safe.directory` trust checks, lossless INI edits, layered `.gitignore` and `.gitattributes` evaluation, clean/smudge filters, strict object/ref/index admission policies, `fsck`, `rev-parse` with reflog dates, and `.mailmap` canonicalization.

## Packages Used

- `host` + `config`, `config/file`, `config/repo`, `config/stores` — explicit `host.Environment`, protected-first config loading, `includeIf`, lossless `EditBytesContext`, and option translation
- `gitdir` and `worktree` — `gitdir.Discover`, `Layout.Open`, `worktree.OpenWithOptions`
- `rules/gitignore`, `rules/attr`, `rules/filter`, `rules/mailmap` — layered ignore/attribute evaluation, CRLF/`$Id$` clean-smudge conversion, and author canonicalization
- `policy/objpolicy`, `policy/refpolicy`, `policy/fsck` — opt-in write-time admission guards and full repository `fsck.CheckRepository`
- `syntax/revparse` and `syntax/gitdate` — `HEAD~1`, `HEAD@{0}`, `HEAD@{1}`, and `HEAD@{date}` reflog resolution

## Where to Look

- [`main.go`](main.go) — High-level orchestration tying config discovery, rules, policy guards, commits, `fsck`, `rev-parse`, and `.mailmap` together.
- [`config_host.go`](config_host.go) — Sandboxed `host.Environment`, protected-before-local config loading, `gitdir.Discover`, option translation, and identity resolution.
- [`rules_policy.go`](rules_policy.go) — Layered ignore/attr/filter assembly, admission store wrappers, clean/smudge inspection, `rev-parse`, and `.mailmap`.
- [`setup.go`](setup.go) — Temporary workstation seeding, lossless `.git/config` edit, rule file fixtures, commit helper, and summary formatting.

## Run

```sh
go run .
```

## Related Docs

- [Compatibility & Policy](../../docs/compatibility-and-policy.md)
