# Building a Git Forge

`git-go` gives you pure-Go building blocks to run a multi-tenant Git and Git LFS forge with zero external CLI subprocesses and zero server-side working trees. Every listener, push quarantine, verdict hook, pack optimizer, pull-request merge engine, LFS server, and online GC loop composes over narrow store interfaces (`object.Reader`, `object.Persister`, `reference.Reader`, `reference.Updater`).

```mermaid
flowchart LR
    Client["Git / LFS Clients"] --> HTTP["Smart HTTP (:443)\ntransport + lfs/http"]
    Client --> SSH["Unified SSH (:22)\ntransport/ssh + lfs/ssh"]
    Client --> TCP["Git Daemon (:9418)\ntransport.ServeGitTCP"]

    HTTP --> Fetch["Upload-Pack\nBitmaps + Islands + Chunks + Bundle-URI"]
    SSH --> Fetch
    TCP --> Fetch

    HTTP --> Push["Receive-Pack\nStreaming Quarantine + Verdicts + Takeover"]
    SSH --> Push

    HTTP --> LFS["LFS Server\n32 KiB Holdback + Range + tus.io + Locks"]
    SSH --> LFS

    Fetch --> Stores["Bare Object & Reference Stores\nPackPinRegistry + MIDX + Namespace"]
    Push --> Stores
    PR["PR Merge Engine\nmerge.Trees + OpenTreeSession"] --> Stores
    GC["Online Repack & GC\nobject/repack"] --> Stores
```

Every section below pairs the core wiring model and production gotchas with a complete, CI-tested runnable module under `examples/forge-*`.

---

## 1. Multi-Protocol Serving (Smart HTTP, `:22` SSH, `git://` TCP)

All three server adapters enforce byte and idle bounds (`transport.CarrierBounds`) and forward caller identity (`AuthenticatedUser`, `PeerAddress`, `RepositoryPath`) into a single `transport.ServiceHandler`:

- **Dynamic Smart HTTP (`transport.NewDynamicHTTPHandler` + `transport.ParseHTTPRoute`):** Routes arbitrary `/{org}/{repo}.git` prefixes across `/info/refs`, `POST /git-upload-pack`, `POST /git-receive-pack`, and `/git-upload-archive` with streaming gzip/request bodies, `ResolveHTTPServiceEnablement` auth rules, and guaranteed per-request `Close` cleanup.
- **Single-port `:22` SSH (`transport/ssh.ServeConn`):** Wraps `golang.org/x/crypto/ssh` with handshake deadlines, `MaxConcurrentSessions`, and graceful `DrainTimeout`. `SessionContext.Conn.Permissions` carries a defensive deep copy of the auth extensions from `PublicKeyCallback`, letting one `SessionHandler` multiplex:
  1. `tssh.SessionShell` (`ssh -T`) → identity greeting banner (no system shell).
  2. `git-lfs-authenticate` → `lfs/ssh.ServeAuthenticate` (short-lived HTTPS batch tokens).
  3. `git-lfs-transfer` → `lfs/ssh.ServeTransfer` (pure-SSH pkt-line v3 transfer + locks).
  4. `git-upload-pack` / `git-receive-pack` / `git-upload-archive` → `transport.ServeSSH` (forwarding `GIT_PROTOCOL`).
- **Read-only `git://` TCP (`transport.ServeGitTCP`):** Share one `transport.NewDaemonConnectionLimiter` across connections on a listener—at capacity, it evicts only unadmitted duplicate-IP connections and never kills an active pack stream.

```go
handler := transport.NewDynamicHTTPHandler(transport.DynamicHTTPHandlerOptions{
	Resolver: transport.HTTPRequestResolverFunc(func(ctx context.Context, r *http.Request, route transport.ParsedHTTPRoute) (transport.HTTPRequestResolution, error) {
		repo, err := gitdir.Open(ctx, resolveDiskPath(route.BasePath), gitdir.DefaultOpenOptions())
		if err != nil {
			return transport.HTTPRequestResolution{}, err
		}
		srvOpts := transport.DefaultHTTPServerOptions()
		srvOpts.BasePath = route.BasePath
		srvOpts.AuthenticatedUser = authenticate(r)
		srvOpts.SmartHandler = buildServiceHandler(repo)
		return transport.HTTPRequestResolution{Options: srvOpts, Close: func() error { return gitdir.Close(repo) }}, nil
	}),
})
```

Full runnable implementation: [`examples/forge-http-ssh-and-git-daemon`](../examples/forge-http-ssh-and-git-daemon/) — see [`http.go`](../examples/forge-http-ssh-and-git-daemon/http.go), [`ssh.go`](../examples/forge-http-ssh-and-git-daemon/ssh.go), and [`daemon.go`](../examples/forge-http-ssh-and-git-daemon/daemon.go).

---

## 2. Push Quarantine, Policy Verdicts, & Virtual PR Refs

`transport.ServeReceivePack` stages every inbound push in an isolated quarantine and evaluates all policy verdicts *before* a single byte reaches live storage:

- **Streaming disk quarantine (`QuarantineOpener`):** Supply a `transport.QuarantineSession` backed by temporary `*os.File` handles (`pack.NewFileBackingStorage` + `FixedThinDest`) so multi-gigabyte pushes stream to disk with bounded RAM. If any verdict rejects the push, `Discard` unlinks the temp files with zero repository pollution; when accepted, `*objpack.Store` promotes the verified pack directly via `pack.PackStreamPublisher`.
- **Projected `References` vs. `AllReferences`:** Pass a tenant-confined or hidden-ref view (e.g., `reference/namespace.Wrap`) as `References` to control what clients can see and use as delta bases, while passing the full unprojected store as `AllReferences` so `PushObjectSets.RepositoryNew(ctx)` walks only objects genuinely new to the repository.
- **Composed verdicts (`transport.ComposePushVerdicts`):** Chain `NewCheckedOutBranchVerdict`, `DenyDeletesVerdict`, `DenyNonFastForwardsVerdict`, scoped `policy/fsck.CheckObjects(ctx, req.Objects, newIDs, ...)` over `RepositoryNew`, max-blob-size guards, and cryptographic push certificates (`SignatureVerifier`, `PushCertNonceOptions`, `StrictNoncePolicy()`, offline `VerifyPushCertificate`).
- **Virtual PR refs (`PushTakeover`):** Configure `TakeoverSelectors` (`transport.ParseTakeoverSelectors("refs/for")`) and `Takeover` to intercept pushes to `refs/for/<branch>`, allocate `refs/pulls/<id>/head`, stream review URLs on sideband-2 (`req.SendBand2.WriteBand2`), and report `TakeoverOutcomeAccepted`.

```go
opts := transport.DefaultReceivePackOptions()
opts.Objects, opts.Persister = objs, objs
opts.QuarantineOpener = newStreamingDiskQuarantine(tempDir)
opts.References, opts.AllReferences, opts.Updater = tenantRefs, allRefs, tenantRefs
opts.Verdict = transport.ComposePushVerdicts(
	transport.DenyDeletesVerdict(),
	transport.DenyNonFastForwardsVerdict(graphAccel),
	fsckAndPushCertVerdict,
)
opts.TakeoverSelectors = transport.ParseTakeoverSelectors("refs/for")
opts.Takeover = virtualPRTakeover
```

Full runnable implementation: [`examples/forge-push-quarantine-and-pr-refs`](../examples/forge-push-quarantine-and-pr-refs/) — see [`quarantine.go`](../examples/forge-push-quarantine-and-pr-refs/quarantine.go), [`verdicts.go`](../examples/forge-push-quarantine-and-pr-refs/verdicts.go), and [`takeover.go`](../examples/forge-push-quarantine-and-pr-refs/takeover.go).

---

## 3. High-Throughput Clones: Islands, Bitmaps, Chunk Reuse, & CDN Bundles

Four orthogonal layers keep clone and CI-fetch serving fast without per-request zlib recompression:

1. **Delta Islands (`object/pack/island`):** Compile fork-network regex rules via `island.Compile` and set `pack.WriteOptions.CoreIsland = opt.Of("upstream")` so upstream objects never delta-chain against fork-only objects and sit contiguously at the front of the pack.
2. **Reachability Bitmaps (`revision/bitmap`):** Call `fam.BindInventoryReader(store, isLive)` and wrap reads with `bitmap.WrapReader` so `ServeUploadPack` answers both full clones and `blob:none` / `tree:0` partial clones directly from compressed EWAH bitsets.
3. **Verbatim Pack-Slice Reuse (`transport.PackPlanProvider` + `pack.ChunkSource`):** `*objpack.Store` implements `pack.ChunkSource` (`PlanPackChunks`, `OpenPackChunk`). When a clone maps to a self-contained pack span (like the core upstream island), splice the raw compressed bytes straight onto the wire without inflating or re-deltifying.
4. **Protocol v2 `bundle-uri` CDN Offload (`transport/bundle`):** Stream standalone or incremental v3 bundles via `bundle.OpenWriteStream` to object storage/CDN and advertise them in `UploadPackOptions.OfferedBundles` (`HeuristicCreationToken`) so clients bootstrap from edge caches.

Full runnable implementation: [`examples/forge-cdn-bundles-and-delta-islands`](../examples/forge-cdn-bundles-and-delta-islands/) — see [`islands_and_pack.go`](../examples/forge-cdn-bundles-and-delta-islands/islands_and_pack.go) and [`bundle_server.go`](../examples/forge-cdn-bundles-and-delta-islands/bundle_server.go).

---

## 4. Bare-Store Pull Request Merge Engine

Compute PR diffstats, mergeability previews, merge commits, squashes, and multi-commit rebases with **zero on-disk checkouts**:

- **Instant mergeability & merge commits (`merge.Trees`):** Runs full rename-aware ORT 3-way merge purely in memory over `object.Reader` without writing temporary objects. Persist `res.Tree` + the 2-parent `object.Commit` only when landing, and advance the target branch with `reference.ExpectID(expectedTip)` CAS protection.
- **Rename-aware PR diffs (`diff.Trees` + `diff/content.RunPipeline`):** Walks only changed subtrees in O(changed paths) and runs break/rename/copy detection in memory.
- **Concurrent in-memory squash & rebase (`worktree.OpenTreeSession`):** Gives each PR operation its own ephemeral `idxmem` + `privateRefs` + lazy `TreeWorkspace` so concurrent PR rebases on the same bare repo never contend on `HEAD` or `.git/index.lock`.

```go
res, err := merge.Trees(ctx, objs, baseTree, targetTree, prTree, merge.DefaultTreeOptions())
if err != nil || !res.Clean() {
	return err // res.Conflicts lists exact conflicting paths; zero objects were written
}
// Build 2-parent commit from res.Tree, persist, and CAS-update targetRef with reference.ExpectID.
```

Full runnable implementation: [`examples/forge-bare-pr-merge-engine`](../examples/forge-bare-pr-merge-engine/) — see [`merge_engine.go`](../examples/forge-bare-pr-merge-engine/merge_engine.go).

---

## 5. Enterprise Git LFS Server (`lfs/http`, `lfs/ssh`, `stores/lfs/fs`)

- **Storage bricks (`stores/lfs/fs`):** `lfsfs.Open` (confined sharded payloads + `RangePayloadReader`), `lfsfs.OpenTusStore` (disk-backed resumable `tus.io` 1.0.0 `PATCH` uploads), and `lfsfs.OpenLockStore` (per-repo file locks).
- **Auth & presigned offload:** Share one `lfshttp.RequestAuthenticator` across `lfshttp.NewServer` and `lfshttp.NewLockServer`, and implement `ActionMinter` (`NewMintedAction`) to return either presigned S3/CDN URLs or HMAC-signed forge URLs verified by `ActionValidator`.
- **Single-pass `32 KiB` holdback `GET` & `Range`:** By default (`VerifyBeforeDownload: false`), `lfshttp.Server` serves `206 Partial Content` ranges and verifies full `GET` SHA-256 digests in one streaming pass while holding back `32 KiB` before flushing `200 OK` headers.

> [!IMPORTANT]
> **Always re-panic `net/http.ErrAbortHandler` in custom `recover()` middleware.**
> When `VerifyBeforeDownload` is `false` and a payload larger than `32 KiB` fails SHA-256 or size verification *after* `200 OK` headers flush, `lfs/http` panics with `http.ErrAbortHandler` so Go's `net/http` resets the stream instead of finishing a corrupt download as `200 OK`. Any recovery middleware wrapping `lfs/http` must re-panic it:
> ```go
> if rec := recover(); rec != nil {
> 	if rec == http.ErrAbortHandler {
> 		panic(http.ErrAbortHandler)
> 	}
> 	http.Error(w, "Internal Server Error", http.StatusInternalServerError)
> }
> ```

Full runnable implementation: [`examples/forge-lfs-batch-tus-locks-and-ssh`](../examples/forge-lfs-batch-tus-locks-and-ssh/) — see [`http_server.go`](../examples/forge-lfs-batch-tus-locks-and-ssh/http_server.go), [`auth.go`](../examples/forge-lfs-batch-tus-locks-and-ssh/auth.go), and [`ssh_server.go`](../examples/forge-lfs-batch-tus-locks-and-ssh/ssh_server.go).

---

## 6. Zero-Downtime Online Repack & GC

Avoid global read/write stop-the-world locks during compaction by pairing `*objpack.PackPinRegistry` with `object/repack`:

- **Stream-level pinning:** Pass `pins := objpack.NewPackPinRegistry()` in `objpack.Options.Pins`. Every active object stream and `OpenPackChunk` handle pins its backing pack until `Close()`.
- **Deferred retirement:** When `repack.GC` replaces old packs, unpinned packs unlink immediately (`RetiredPacks`), while pinned packs enter `DeferredPacks` (blocking new pins) and are unlinked on a subsequent maintenance sweep or zero-rewrite `repack.RunRemovalRound` once active streams close. (Direct `packStore.RetirePackfile` also supports registering an async on-zero retirement callback.)
- **Cruft packs, MIDX, & bitmaps:** Enable `SeparateCruft: true` (isolating unreachable objects within their grace window into `.mtimes`-annotated cruft packs) and `WriteMIDX: true`, then atomically refresh the multi-pack `.bitmap` with `midxStore.WriteActiveBitmap`.

```go
pins := objpack.NewPackPinRegistry()
packOpts := objpack.DefaultOptions()
packOpts.Pins = pins
packOpts.WriteReverseIndex = true
packStore, err := objpack.Open(ctx, packDir, format, packOpts)
```

Full runnable implementation: [`examples/forge-online-repack-and-gc`](../examples/forge-online-repack-and-gc/).

---

## Next Steps

- **[Transport & Replication](transport-and-replication.md)** — Client-side cloning, `git.Copy`, custom `Carrier`s, partial clones, and `SHA-1 <-> SHA-256` mirroring.
- **[In-Memory & Custom Stores](in-memory-and-custom-stores.md)** — Multi-tenant sandboxes, hybrid SQL/pack storage, and custom store contracts.
- **[Compatibility & Policy](compatibility-and-policy.md)** — Customizing `policy/fsck`, `policy/refpolicy`, and `policy/objpolicy` admission rules.
