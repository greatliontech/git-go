# Transport & Replication

`git-go` separates Git wire protocols (`transport`, `pktline`, `transport/bundle`) from byte carriers (`http`/`https`, `ssh`, `git://`, local stores, or custom transports) and from `.git` directory layout. Every client and replication operation runs over explicit, hermetic Go options.

For server-side HTTP/SSH/daemon hosting, see [Building a Git Forge](building-a-git-forge.md).

---

## 1. Choosing the Right Client Entry Point

| Entry Point | When to Use |
| :--- | :--- |
| **`git.Clone`** | Clone a URL or local path into a new on-disk `.git` repository (bare or with working tree). |
| **`git.CloneInto`** | Clone from `clone.FromURL`, `clone.FromStores`, or `clone.FromPeer` directly into an already-assembled in-memory or custom-store target (`clone.ForRepository` / `clone.ForWorktree`). |
| **`git.Copy`** | Mirror or sync refs and reachable objects across *any* pair of endpoints (`FromStores`/`ToStores`, `FromDir`/`ToDir`, `FromPeer`/`ToPeer`, `FromURL`/`ToURL`), including `Peer -> Peer` relay and `SHA-1 <-> SHA-256` translation. |
| **`porcelain/remotesync`** | Multi-remote `Fetch`, `Pull`, and `Push` with refspecs, tracking refs, and pre-push hooks. |
| **`transport.Dial` / `transport.Peer`** | Repository-free wire client: `ListRefs`, `ObjectInfo` (query types/sizes without fetching blobs), targeted `Fetch`, and compare-and-swap `Push`. |

### Safe `CopyHEAD` Default in `git.Copy`

`CopyOptions.CopyHEAD` uses `opt.Toggle` (`lib/opt`) so `DefaultCopyOptions()` is safe in both full-mirror and single-branch syncs:
- **`opt.ToggleUnset` (default):** Copies `HEAD` when `Specs` is empty (full mirror), and leaves destination `HEAD` untouched when explicit non-`HEAD` refspecs are given.
- **`opt.ToggleOf(true)` / `opt.ToggleOf(false)`:** Explicitly forces or suppresses `HEAD` replication.

```go
// Push one branch between repositories without overwriting destination HEAD:
spec, err := refspec.Parse("refs/heads/release:refs/heads/release", refspec.ModePush, object.SHA1)
if err != nil {
	return err
}
opts := git.DefaultCopyOptions()
opts.Specs = []refspec.Spec{spec}
opts.Atomic = true
_, err = git.Copy(ctx, remote.FromDir(srcDir), remote.ToDir(dstDir), opts)
```

Runnable starter: [`examples/basic-clone-fetch-push`](../examples/basic-clone-fetch-push/).

---

## 2. SSH & HTTP Authentication and Credentials

`git.DefaultCloneOptions()` and `transport.DefaultDialOptions()` are strictly hermetic: they never implicitly read `~/.ssh/*`, connect to `SSH_AUTH_SOCK`, or spawn credential helpers until you wire them explicitly.

### Pure-Go SSH (`transport/ssh` & `config/remote`)

`tssh.NewCarrier` requires an explicit `HostKeyVerifier` (`PinnedHostKeysVerifier`, `CertAuthorityHostKeyVerifier`, or `HostKeyCallbackVerifier`) and an `AuthProvider`:
- **SSH agent:** `cfgremote.NewHostSSHAgentDialer(host.SnapshotHostEnvironment())` resolves `SSH_AUTH_SOCK` on Unix and named pipes (including Windows' native OpenSSH agent pipe) for `tssh.NewAgentAuthProvider` / `tssh.AgentSigners`.
- **Key files + agent deduplication:** `cfgremote.NewSSHKeyFilesAuthProvider` loads unencrypted or passphrase-protected PEM/OpenSSH keys, zeroes raw key buffers after parsing, and optionally merges agent signers.
- **Chaining:** `tssh.ChainAuthProviders` tries multiple providers in order (e.g., key files + agent, falling back to `tssh.CredentialAuthProvider("git")`).

### Origin-Scoped HTTP Credentials (`credential`)

`credential.Destination` binds secrets to `(scheme, host[:port], path)` so tokens never leak across hosts, ports, or HTTPS-to-HTTP downgrades, and `credential.Credential` / `transport.Address` automatically redact secrets in logs and errors:

```go
dest, err := credential.NewDestination("https", "git.example.com", "")
if err != nil {
	return err
}
tok, err := credential.NewFixedTokenSource(dest, patToken, credential.FixedTokenOptions{Username: "oauth2"})
if err != nil {
	return err
}
cache, err := credential.NewCache(credential.DefaultCacheOptions())
if err != nil {
	return err
}

dial := transport.DefaultDialOptions()
dial.UserInitiated = true
dial.Credentials = []credential.Source{cache, tok}
```

Note that `transport.DefaultGitSchemePolicy()` requires `dial.UserInitiated = true` for local `file` paths (already set by `git.Clone`).

---

## 3. Custom `transport.Carrier`s (gRPC, WebSockets, Pipes, RPC)

Run unmodified `git.Clone`, `git.CloneInto`, `git.Copy`, `Fetch`, and `Push` over any custom byte channel by implementing `transport.Carrier`:

1. Parse custom URLs safely with `req.Address.ParseURL()` (redacting embedded credentials on error).
2. Admit your custom scheme without weakening built-in `ext`/`file`/`fd` guards via `transport.AllowRegisteredCarriers(carriers, transport.DefaultGitSchemePolicy())`.
3. Return either:
   - **`transport.NewStreamConversationWithHalfClose`** for full-duplex streams (gRPC bidi streams, WebSockets, QUIC, `io.Pipe`), or
   - **`transport.NewStatelessConversation`** for request/response RPC gateways.

```go
carriers := transport.NewCarrierSet(transport.CarrierEntry{Name: "mempipe", Carrier: myCarrier})
opts := git.DefaultCloneOptions()
opts.Dial.Carriers = carriers
opts.Dial.SchemePolicy = transport.AllowRegisteredCarriers(carriers, transport.DefaultGitSchemePolicy())
res, err := git.Clone(ctx, "mempipe://repo", dstDir, opts)
```

Full runnable implementation: [`examples/custom-transport-carrier`](../examples/custom-transport-carrier/) — see [`mempipe_carrier.go`](../examples/custom-transport-carrier/mempipe_carrier.go).

---

## 4. Partial Clone (`blob:none`) & On-Demand Backfill

Blobless (`FilterSpec: "blob:none"`) and treeless (`FilterSpec: "tree:0"`) fetches skip large blobs up front and hydrate missing objects lazily on demand:

1. **Quarantined fetch + promisor tracking:** Wrap your base store with `promisor.WrapStore(baseObjs)`, stage incoming packs in `transport.OpenFetchQuarantine`, fetch with `FilterSpec: "blob:none"` and `FromPromisor: true`, and promote via `transport.PromoteFetchQuarantine`.
2. **Lazy hydration:** Wire `porcelain/remote.NewPromisorFetcher` into `promisor.NewReader(promStore, fetcher)` (or `repository.ObjectOptions{PromisorFetcher: fetcher}`) so reads, diffs, and logs fetch missing blobs transparently. Pass `promisor.WithoutFetch(ctx)` whenever an inspection pass must stay offline.
3. **Coalesced batch backfill:** Use `promisor.Prefetch(ctx, lazyReader, ids...)` or `porcelain/remote.Backfill` to hydrate missing blobs in batches instead of one-by-one.

Full runnable implementation: [`examples/blobless-remote-inspector`](../examples/blobless-remote-inspector/) — see [`inspector.go`](../examples/blobless-remote-inspector/inspector.go).

---

## 5. Bidirectional `SHA-1 <-> SHA-256` Mirroring

`git.Copy` translates blobs, trees, commits, and tags streamingly in **both directions** across any endpoints when supplied a `translate.MappingTable`:

- **In-memory table:** `translate.NewMemoryTable(object.SHA256, "sync")` for ephemeral jobs.
- **Durable `.git/objects/loose-object-idx` table:** `stores/object/looseidx.Open(ctx, objectsDir, object.SHA256, object.SHA1, objlooseidx.DefaultOptions())` persists verified `(StorageID, CompatID)` pairs atomically so incremental sync rounds translate only newly arrived objects.
- **Dual-ID lookups in-process:** Wrap a native store in `translate.OpenTranslatingStore` to read or persist objects by either hash format.

```go
mapTable, err := objlooseidx.Open(ctx, objectsDir, object.SHA256, object.SHA1, objlooseidx.DefaultOptions())
if err != nil {
	return err
}
opts := git.DefaultCopyOptions()
opts.MappingTable = mapTable
_, err = git.Copy(ctx, remote.FromURL(sha1URL), remote.ToStores(sha256Objs, sha256Refs), opts)
```

Runnable examples:
- [`examples/sha1-sha256-bidirectional-sync`](../examples/sha1-sha256-bidirectional-sync/) — Live two-way `SHA-1 <-> SHA-256` sync with durable `loose-object-idx`.
- [`examples/stream-fastimport-pack-bundle-archive`](../examples/stream-fastimport-pack-bundle-archive/) — Repository-free `fast-import` → `object/pack` → v3 `transport/bundle` → `.tar`/`.zip` streaming pipeline.

---

## Next Steps

- **[Building a Git Forge](building-a-git-forge.md)** — Server-side Smart HTTP, `:22` SSH, `git://` daemon, push quarantine, and Git LFS servers.
- **[Compatibility & Policy](compatibility-and-policy.md)** — `.gitconfig` URL rewrites (`url.<base>.insteadOf`), `transport/urlpolicy` SSRF guards, and `policy/fsck`.
