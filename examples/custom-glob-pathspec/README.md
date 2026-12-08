# Custom Glob and Pathspec

Adapts an external glob library (`github.com/greatliontech/glob`) to `pattern.Matcher`, `pattern.SubtreeMatcher`, and `pattern.GlobCompiler` to power subtree-pruned `diff.Trees` walks, attribute-aware `syntax/pathspec` matching, and `syntax/refspec` filtering.

## Packages Used

- `pattern` — `Matcher`, `SubtreeMatcher`, `GlobCompiler`, `Func`
- `diff` and `object` — `diff.Trees`, `diff.MatcherSelector`, `object.ReaderDecorator` (counting pruned child tree loads)
- `syntax/pathspec` and `rules/attr` — `pathspec.ParseWithCompiler` (`:(glob,attr:...)`, `:(exclude)`, `:(glob,icase)`), `SelectorWithAttrs`, `attr.MapReader`
- `syntax/refspec` — positive/negative fetch refspecs paired with custom glob destination filtering

## Where to Look

- [`main.go`](main.go) — `globAdapter` (`pattern.GlobCompiler`), `countingTreeReader`, and `runGlobShowcase` driving pruned tree diffs, pathspecs, and refspec mapping.

## Run

```sh
go run .
```

## Related Docs

- [Compatibility & Policy](../../docs/compatibility-and-policy.md)
- [Architecture](../../docs/architecture.md)
