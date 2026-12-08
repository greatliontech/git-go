# PCRE2 Grep and Pickaxe

Shows how to inject an external PCRE2 engine (`github.com/greatliontech/pcre-go`) behind `git-go`'s `regex.Compiler` seam and route `DialectPerl` patterns through `porcelain/grep`, `porcelain/log` commit-message filtering, and `diff/content` pickaxe searches using lookarounds and backreferences.

## Packages Used

- `regex` and `regex/stdlib` — `regex.Compiler`, `regex.Matcher`, `regex.NewRouter`, `regex.NewFixedCompiler`, `regexstdlib.NewCompiler`
- `porcelain/grep` — `grep.Search` with `DialectPerl` lookbehind and negative/positive lookahead
- `porcelain/log` and `revision` — `porclog.Log` with `revision.PatternPCRE` and `PickaxeOccurrences`
- `diff` and `diff/content` — `diff.Trees`, `content.ContentSearch` (`PickaxeChangedLines`) with a custom `RegexCompiler`

## Where to Look

- [`main.go`](main.go) — End-to-end walkthrough routing PCRE2 into direct matching, `porcelain/grep`, `porcelain/log`, and `diff/content` pickaxe.
- [`pcre_adapter.go`](pcre_adapter.go) — `pcreCompiler` and `pcreMatcher` adapting `pcre-go` to `regex.Compiler`, resource limits, sub-slice lookaround context, and typed error mapping.
- [`setup.go`](setup.go) — In-memory 3-commit repository seeder and small result extraction helpers.

## Run

```sh
go run .
```

## Related Docs

- [Compatibility & Policy](../../docs/compatibility-and-policy.md)
- [Architecture](../../docs/architecture.md)
