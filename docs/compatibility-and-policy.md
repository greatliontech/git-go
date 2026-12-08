# Compatibility & Policy

By default, core engines, store bricks, and even root `package git` stay **hermetic**: they enforce structural invariants (wire framing, hash-format agreement, cycle detection, CAS integrity) without reading `/etc/gitconfig` or `~/.gitconfig`, reading ambient `GIT_*` environment variables, enforcing `check-ref-format`, or spawning subprocesses.

When your application wants native Git CLI fidelity—or selective security policies in a server or IDE—wire the explicit compatibility packages below at the edge of your program.

---

## 1. Configuration Loading & Typed Translation (`config/*`)

Configuration splits cleanly into three steps:

1. **Parse & edit (`config`):** Pure INI parsing (`config.Parse`), lossless byte-preserving edits (`config.EditBytesContext`), and `include.path` / `includeIf.<cond>.path` expansion (`config.ExpandView` + `config.StandardConditions`) with zero `"os"` imports.
2. **Choose a host profile (`config/file`):**
   - `cfgfile.IsolatedProfile(...)` — ignores `/etc/gitconfig` & `~/.gitconfig`, confines includes to `<GitDir>`/`<CommonDir>`, and denies external programs.
   - `cfgfile.LikeGitProfile(...)` — loads system/global config from an explicit `host.Environment`, enforces UID ownership + `safe.directory`, and allows configured program roles.
   - **Important security ordering:** Before discovering or opening an untrusted directory under `LikeGitProfile`, call `cfgfile.LoadProtectedView` (system + global only) so a hostile repo's `.git/config` cannot inject `safe.directory = *` before ownership checks run. Only after `gitdir.Discover` passes, call `cfgfile.LoadRepositoryView`.
3. **Translate to plain Go `Options`:**
   - `config/stores` — `TranslateDiscoverOptions`, `TranslateOpenOptions`, store & hook options.
   - `config/repo` — identity (`LikeGitIdentityResolver`), EOL (`TranslateEOLConfig`), diff/merge/log/grep/fsck options.
   - `config/remote` — `[remote "*"]`, `url.<base>.insteadOf`, HTTP/SSH/credential settings.
   - `config/lfs` — `.gitconfig` + `.lfsconfig` settings.
   - `config/settings` — pure enum parsers (`ParsePushDefaultMode`, `ParseAutoRebasePolicy`).

```go
env := host.SnapshotHostEnvironment()
profile := cfgfile.LikeGitProfile(cfgfile.LikeGitOptions{
	Environment:       env,
	ProgramAuthorizer: host.AllowProgramRoles(host.RoleSSH, host.RoleSigner),
})
protView, err := cfgfile.LoadProtectedView(ctx, profile)
if err != nil {
	return err
}
discOpts, err := cfgstores.TranslateDiscoverOptions(ctx, env, protView)
if err != nil {
	return err
}
layout, err := gitdir.Discover(ctx, startDir, discOpts)
if err != nil {
	return err
}
repoView, err := cfgfile.LoadRepositoryView(ctx, profile, cfgfile.RepositorySourceOptions{
	CommonDir: layout.CommonDir, GitDir: layout.GitDir, WorktreeRoot: layout.WorktreeRoot,
})
if err != nil {
	return err
}
openOpts, err := cfgstores.TranslateOpenOptions(ctx, repoView, env, profile.PIDLockOptions())
if err != nil {
	return err
}
repo, err := layout.Open(ctx, openOpts)
if err != nil {
	return err
}
defer repo.Close()
```

Full runnable implementation: [`examples/git-cli-compatibility-stack`](../examples/git-cli-compatibility-stack/) — see [`config_host.go`](../examples/git-cli-compatibility-stack/config_host.go).

---

## 2. Admission & Integrity Policies (`policy/*`)

Wrap any `object.Store`, `reference.Store`, or `index.Store` to enforce native Git admission checks at write time, or audit existing repositories offline:

- **`policy/refpolicy`:** `refpolicy.NewValidator` supports `ProfileStrict` (`check-ref-format`), `ProfileNativeUpdateRef`, and `ProfileNativeSymbolicRef`, plus optional `RequireHeldObjects: true`. Wrap with `reference.WrapValidator(store, val)`.
- **`policy/objpolicy`:** `objpolicy.WrapStore(base, opts)` validates unpersisted objects before writing (`GitDefaultOptions()`, `StrictFsckOptions()`, plus per-rule `Overrides: map[check.ID]check.Severity` using `lib/check`).
- **`policy/fsck`:**
  - `fsck.Check(ctx, fsck.Parts{...}, opts)` — store-agnostic connectivity & integrity audit (works in memory too).
  - `fsck.CheckObjects(ctx, objs, newIDs, opts)` — fast scoped audit of newly pushed or quarantined objects (used in push verdicts; see [Building a Git Forge](building-a-git-forge.md#2-push-quarantine-policy-verdicts--virtual-pr-refs)).
  - `fsck.CheckRepository(ctx, repo, opts)` — full `.git` audit including packs, MIDX, commit-graphs, bitmaps, `.gitmodules`, and `.gitattributes`.
  - `fsck.NewIndexEntryValidator(opts)` — wrap with `index.WrapValidator` to block ASCII/HFS+/NTFS `.git` path segments and symlinked `.gitmodules`/`.gitattributes`/`.gitignore`.

```go
objs := objpolicy.WrapStore(rawObjs, objpolicy.StrictFsckOptions())
refs := reference.WrapValidator(rawRefs, refpolicy.NewValidator(refpolicy.Options{
	Profile:            refpolicy.ProfileStrict,
	Objects:            objs,
	RequireHeldObjects: true,
}))
idx := index.WrapValidator(rawIdx, fsck.NewIndexEntryValidator(fsck.DefaultIndexPathOptions()))
```

---

## 3. In-Tree File Rules (`rules/*`)

Every repository rule engine runs identically over in-memory `object.Tree`s, `worktree.Workspace`s, or disk files:

- **`rules/gitignore`** — `gitignore.NewMatcher` implements `worktree.Ignore` (`IsIgnored`) plus rich provenance (`Check` returning source file, line, pattern, and negation) with `CacheSources: true`.
- **`rules/attr`** — `attr.NewRuleSet` evaluates `.gitattributes`, `[attr]` macros, and `builtin_objectmode` (`CheckAttrs`, `Query`).
- **`rules/filter`** — `filter.NewConverter` implements `worktree.Filter` for clean/smudge pipelines: CRLF/LF normalization, `working-tree-encoding`, `$Id$` expansion, and `worktree/filterproto` filter drivers.
- **`rules/driver`** — Built-in language diff drivers (`driver.BuiltinDriver`) plus caller-extensible registries and `driver.NewResolver` implementing `diff/content.ProfileResolver` for per-path hunk headers and `textconv`.
- **`rules/mailmap`** — `mailmap.Assemble` / `MapIdentity` canonicalizes author/committer names and emails.
- **`rules/submodule`** — Lossless `.gitmodules` parsing (`ParseDeclarations`), URL/path safety checks (`decl.Safe()`), and `.git/modules/<name>` layout helpers.

Full runnable implementation: [`examples/git-cli-compatibility-stack`](../examples/git-cli-compatibility-stack/) — see [`rules_policy.go`](../examples/git-cli-compatibility-stack/rules_policy.go) and [`examples/patch-and-mail-workflow`](../examples/patch-and-mail-workflow/).

---

## 4. CLI Grammars (`syntax/*`) & Pluggable Engines (`regex`, `pattern`)

- **`syntax/revparse`** — Parses `HEAD~2^{tree}`, `main@{u}`, `:/text`, `A..B`, `A...B`. Pass `ParseOptions{AllowedForms: ...}` and call `expr.RequiredDependencies(allowed)` to reject expensive or unsafe forms (like `@{...}` reflogs or `:/...` message searches) on public APIs before resolving.
- **`syntax/gitdate`** — Parses ISO-8601, RFC-2822, raw `<sec> <tz>`, and relative expiry expressions (`2.weeks.ago`, `never`).
- **`syntax/refspec`** — Parses fetch/push refspecs (`+refs/heads/*:refs/remotes/origin/*`, negative `^...`) and maps source ↔ destination names.
- **`syntax/pathspec`** — Parses CLI magic pathspecs (`:(glob,icase,attr:text,exclude)`) compiling into subtree-pruning `diff.Selector`s.
- **Pluggable Regex (`regex` + `regex/stdlib`) & Glob (`pattern` + `pattern/wildmatch`):** Use `regex.NewRouter` to route `regex.DialectPerl` to an external PCRE2 engine while keeping pure-Go `regex/stdlib` for Go/ERE/BRE, or plug a custom glob engine into `pattern.GlobCompilerFunc`.

Runnable examples:
- [`examples/pcre-grep-and-pickaxe`](../examples/pcre-grep-and-pickaxe/) — Routing `DialectPerl` to `pcre-go` via [`pcre_adapter.go`](../examples/pcre-grep-and-pickaxe/pcre_adapter.go).
- [`examples/custom-glob-pathspec`](../examples/custom-glob-pathspec/) — Plugging a custom subtree-pruning glob engine into `diff`, `pathspec`, and `refspec`.

---

## 5. Host Environment & Subprocess Governance (`host`)

`package host` is the single boundary where `git-go` touches ambient OS state or external processes:

- **Immutable environment snapshots:** Call `host.SnapshotHostEnvironment()` once in CLIs, or construct deterministic synthetic environments via `host.NewEnvironment(host.EnvironmentOptions{...})` in servers and tests.
- **Ownership trust (`host.LikeGitOwnershipTrust`):** Verifies `.git`/worktree UID ownership against protected `safe.directory` and `safe.bareRepository` rules; adapt to `gitdir.TrustFunc` via `cfgstores.AdaptTrustChecker`.
- **Role-scoped subprocess governance (`ProgramAuthorizer` + `ProgramRunner`):** Every external command request carries one of 14 explicit `host.ProgramRole` values (`RoleHook`, `RoleCredentialHelper`, `RoleFilter`, `RoleTextconv`, `RoleMergeDriver`, `RoleMergeStrategy`, `RoleSigner`, `RoleSSH`, `RoleGitProxy`, `RoleRemoteHelper`, `RolePackObjectsHook`, `RoleFsMonitor`, `RoleArchiveFilter`, `RoleLFSTransfer`) plus the `config.Origin` scope that configured it:
  - Deny all subprocesses with `host.DenyAllPrograms()` + `host.RefuseProgramRunner()` (`errors.Is(err, host.ErrProgramRefused)`).
  - Allow specific roles with `host.AllowProgramRoles(host.RoleSSH, host.RoleSigner)`.
  - Write custom policies with `host.ProgramAuthorizerFunc` (e.g., permitting `RoleFilter` only when `req.Origin.Scope.IsProtectedScope()`, never from a repo's `.git/config`).

---

## Next Steps

- **[Choosing Packages](choosing-packages.md)** — Decide when to use high-level `porcelain/*` vs. core engines.
- **[On-Disk Repositories](on-disk-repositories.md)** — Layouts, linked worktrees, `reftable`, and accelerators.
- **[Building a Git Forge](building-a-git-forge.md)** — Using `policy/fsck.CheckObjects` in quarantined push verdicts.
