# Full `gomutant run` campaign across implemented public packages

Lands: immediately after `github.com/greatliontech/gomutant` resolves single-function mutant-schema SSA compile blowup and per-oracle overlay recompilation; deferral while targeted `gomutant ephemeral` probes cover changed invariants explicitly authorized by the user.

## Affected packages (`129` implemented public packages)

- **Tier 0 (`lib/*`):** `lib/{base85,check,ewah,filetree,fsio,iobound,lockfile,opt,quote,varint,whitespace,zlibstream}`
- **Tier 1 (`pattern`, `regex`, `object`, `reference`, `index`, `revision`, `diff`, `merge`, `worktree`, `repository`, `pktline`, `credential`, `transport`, `lfs`):**
  - `pattern`, `pattern/wildmatch`, `regex`, `regex/stdlib`
  - `object`, `object/{delta,gc,loose,midx,multi,notes,pack,pack/island,promisor,repack,replace,shallow,signature,signature/sshsig,translate}`
  - `reference`, `reference/{files,namespace,partition,reflog,reftable}`
  - `index`, `index/dirc`
  - `revision`, `revision/{bisect,bitmap,blame,commitgraph,describe}`
  - `diff`, `diff/{content,lines,patch}`
  - `merge`, `merge/{statefiles,text}`
  - `worktree`, `worktree/filterproto`, `repository`
  - `pktline`, `credential`
  - `transport`, `transport/{archive,bundle,fastimport,remotehelper,ssh,static,urlpolicy}`
  - `lfs`, `lfs/{agent,http,ssh}`
- **Tier 2 (`stores/*`, `gitdir`):**
  - `stores/object/{commitgraph,loose,looseidx,mem,midx,pack,shallow}`
  - `stores/reference/{files,mem,reftable}`
  - `stores/index/{file,mem}`
  - `stores/lfs/{fs,mem}`
  - `stores/credential/file`
  - `stores/worktree/fs`
  - `gitdir`
- **Tier 3 (`config/*`, `policy/*`, `syntax/*`, `rules/*`, `host`, `porcelain/*`) & Tier 4 (`git`):**
  - `config`, `config/{file,lfs,remote,repo,settings,stores}`
  - `policy/{fsck,objpolicy,refpolicy}`
  - `syntax/{gitdate,pathspec,refspec,revparse}`
  - `rules/{attr,driver,filter,gitignore,mailmap,submodule}`
  - `host`
  - `porcelain/{archive,bisect,blame,clone,describe,diff,grep,lfs,log,maintenance,notes,patchmail,refs,remote,remotesync,replace,rerere,stash,submodule,worktree}`
  - `.` (`package git`)

## Context and blocking causes

Running `gomutant run` across the repository's reverse-dependent oracle closure currently hits two bottlenecks in `gomutant` (while pinned native Git CLI interop suites are isolated behind `//go:build gitgo_oracle` via `internal/testoracle`):

1. **Single-function SSA blowup in mutant schemas:** `gomutant`'s schema builder clones the full function body inline for every candidate arm inside one `switch` statement per function and merges all window symbols per package. On large store operations (such as `stores/reference/reftable.(*Store).TransferHistory` with ~925 candidates, and `stores/reference/files` transfer/batch methods with 900–1,200+ candidates), the generated replacement file exceeds 540,000 lines (17 MiB) inside a single Go function, stalling single-core `cmd/compile` SSA passes for 27+ minutes per compile.
2. **Duplicate recompilation per downstream test package:** `SchemaCache` writes overlay replacements to distinct temporary directories per `testPkg`, causing large mutated packages and upstream dependencies whose reverse-dependent `testPkg` oracle sets include `stores/*`, `gitdir`, `config/*`, and `policy/*` to recompile downstream test binaries repeatedly.

Because of these blockers and package consolidations across the five tiers, the pre-refactor `.gomutant/findings.json` archive was removed so the campaign will start cleanly from scratch once `gomutant` lands those fixes. While `gomutant` resolves those bottlenecks, mutation verification for changed invariants uses targeted `gomutant ephemeral` probes against unit and regression tests (which compile single-mutant overlays in ~1–2s).

## Resolution checklist

1. Upgrade to the `gomutant` release containing top-level helper-dispatched / size-bounded mutant schemas and shared per-`schemaKey` overlay compilation.
2. Execute a fresh `gomutant run` across `./...` (excluding `./internal/...`), strengthening tests or attesting demonstrated equivalences for any surviving mutants until `gomutant findings --judge` reports all records current and verified across every public package.
3. Commit the generated `.gomutant/findings.json` and delete this issue doc and its entry in `docs/issues/README.md`.
