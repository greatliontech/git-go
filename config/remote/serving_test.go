package remote_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestNamespaceHideRefsUploadPackAndReceivePackTranslation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-like-git",
		"REQ-upload-pack-like-git-id",
		"REQ-upload-pack-pack-hook",
		"REQ-upload-pack-namespace",
		"REQ-upload-pack-promisor-advertise",
		"REQ-receive-pack-worktree-default",
		"REQ-receive-pack-like-git",
		"REQ-receive-pack-like-git-identity",
		"REQ-receive-pack-like-git-size",
		"REQ-receive-pack-like-git-unpack-limit",
		"REQ-receive-pack-like-git-http-identity",
		"REQ-receive-pack-namespace",
		"REQ-fast-import-unpack-limit",
	)

	ctx := context.Background()
	tmpDir := t.TempDir()

	// 1. Namespace prefix + HideRefRule (`!`, `^` full-space vs stripped-space, reverse order)!
	nsPfx, err := repo.ResolveNamespacePrefix("org//team/")
	if err != nil || nsPfx.String() != "refs/namespaces/org/refs/namespaces/team/" {
		t.Fatalf("ResolveNamespacePrefix = (%q, %v)", nsPfx, err)
	}
	if _, err := remote.TranslateUploadPackOptions(ctx, remote.TranslateUploadPackInputs{
		Environment: newTestEnv(tmpDir, tmpDir, map[string]string{"GIT_NAMESPACE": "bad..name"}),
		Format:      object.SHA1,
	}); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("invalid namespace err = %v, want ErrInvalidServingPolicy", err)
	}

	hideView := mustSingleView(t, config.ScopeLocal, `
[transfer]
	hideRefs = refs/secret
	hideRefs = !refs/secret/public
	hideRefs = ^refs/namespaces/org/refs/internal
`)
	rules, err := repo.TranslateHideRefRules(hideView, "uploadpack")
	if err != nil {
		t.Fatalf("TranslateHideRefRules: %v", err)
	}
	if !refpolicy.IsReferenceHidden("refs/secret/key", "refs/namespaces/org/refs/secret/key", rules) {
		t.Fatalf("expected refs/secret/key hidden")
	}
	if refpolicy.IsReferenceHidden("refs/secret/public/doc", "refs/namespaces/org/refs/secret/public/doc", rules) {
		t.Fatalf("expected !refs/secret/public negation to unhide")
	}
	if !refpolicy.IsReferenceHidden("refs/internal/x", "refs/namespaces/org/refs/internal/x", rules) {
		t.Fatalf("expected ^ full-space rule to hide")
	}

	// 2. TranslateUploadPackOptions:
	//    - Uniform authority refuses `allowTipSHA1InWant` when hidden refs exist (`REQ-upload-pack-like-git-id`)!
	//    - `UseNativeAuthority: true` succeeds and builds `NativeUploadAuthority`!
	//    - `promisor.advertise` + `promisor.sendFields` populates `Features.PromisorRemotes`!
	objs, refs, commitID, _ := mustSeedMemRepo(t, object.SHA1)
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/namespaces/ns1/refs/heads/main"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(commitID),
			},
			{
				Name: reference.MustNewName("refs/namespaces/ns1/refs/hidden/tip"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(commitID),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	upCfg := mustSingleView(t, config.ScopeLocal, `
[uploadpack]
	hideRefs = refs/hidden
	allowTipSHA1InWant = true
	allowFilter = true
	allowRefInWant = true
[uploadpackfilter "tree"]
	maxDepth = 5
[transfer]
	advertiseObjectInfo = true
	advertiseSID = true
[lsrefs]
	unborn = advertise
[promisor]
	advertise = true
	sendFields = partialCloneFilter, token
[remote "prom1"]
	url = https://cdn.example.com/objects.git
	promisor = true
	partialclonefilter = blob:none
	token = pub-tok
`)
	nsEnv := newTestEnv(tmpDir, tmpDir, map[string]string{"GIT_NAMESPACE": "ns1"})

	// Uniform authority refuses hidden-tip capability because uniform ServedView cannot represent hidden-tip access!
	_, unifErr := remote.TranslateUploadPackOptions(ctx, remote.TranslateUploadPackInputs{
		View:               upCfg,
		Environment:        nsEnv,
		Format:             object.SHA1,
		Objects:            objs,
		References:         refs,
		ProtocolVersion:    transport.ProtocolV0,
		Kind:               transport.ConversationStream,
		UseNativeAuthority: false,
	})
	if !errors.Is(unifErr, transport.ErrInvalidServingPolicy) {
		t.Fatalf("uniform authority with hidden tip err = %v, want ErrInvalidServingPolicy", unifErr)
	}

	// NativeUploadAuthority succeeds!
	upOpts, err := remote.TranslateUploadPackOptions(ctx, remote.TranslateUploadPackInputs{
		View:               upCfg,
		Environment:        nsEnv,
		Format:             object.SHA1,
		Objects:            objs,
		References:         refs,
		ProtocolVersion:    transport.ProtocolV2,
		Kind:               transport.ConversationStateless,
		UseNativeAuthority: true,
		SessionID:          "sid-123",
	})
	if err != nil {
		t.Fatalf("TranslateUploadPackOptions(native): %v", err)
	}
	if upOpts.NativeAuthority == nil || !upOpts.NativeAuthority.AllowTipSHA1InWant {
		t.Fatalf("NativeAuthority = %+v", upOpts.NativeAuthority)
	}
	if !upOpts.Features.Filter || upOpts.Features.MaxFilterTreeDepth != opt.Of(5) || upOpts.Features.SessionID != "sid-123" {
		t.Fatalf("upOpts.Features = %+v", upOpts.Features)
	}
	if len(upOpts.Features.PromisorRemotes) != 1 || upOpts.Features.PromisorRemotes[0].PartialCloneFilter != "blob:none" || upOpts.Features.PromisorRemotes[0].Token != "pub-tok" {
		t.Fatalf("PromisorRemotes = %+v", upOpts.Features.PromisorRemotes)
	}

	// 3. TranslateReceivePackOptions + ResolveHTTPCommitterIdentity!
	rpCfg := mustSingleView(t, config.ScopeLocal, `
[receive]
	hideRefs = refs/hidden
	denyDeletes = true
	denyNonFastForwards = true
	denyCurrentBranch = refuse
	denyDeleteCurrent = refuse
	fsckObjects = true
	maxInputSize = 0
	unpackLimit = 15
	advertiseAtomic = true
	advertisePushOptions = true
	certNonceSeed = test-seed-xyz
	certNonceSlop = 60
	shallowUpdate = true
`)
	rpOpts, err := remote.TranslateReceivePackOptions(ctx, remote.TranslateReceivePackInputs{
		View:               rpCfg,
		Environment:        nsEnv,
		Format:             object.SHA1,
		Objects:            objs,
		Persister:          objs,
		References:         refs,
		RepositoryArgument: "/srv/git/exact-arg.git",
		BehindHTTP:         true,
		AuthenticatedUser:  "",
		PeerAddress:        "",
		HostMaxPackBytes:   16 << 20,
	})
	if err != nil {
		t.Fatalf("TranslateReceivePackOptions: %v", err)
	}
	// `receive.maxInputSize = 0` retains HostMaxPackBytes (`REQ-receive-pack-like-git-size`)!
	if rpOpts.Limits.MaxPackBytes != 16<<20 {
		t.Fatalf("MaxPackBytes = %d, want %d", rpOpts.Limits.MaxPackBytes, 16<<20)
	}
	if rpOpts.UnpackLimit != 15 {
		t.Fatalf("UnpackLimit = %d, want 15", rpOpts.UnpackLimit)
	}
	if rpOpts.Nonce.Identity != "/srv/git/exact-arg.git" || string(rpOpts.Nonce.Secret) != "test-seed-xyz" || rpOpts.Nonce.Codec == nil {
		t.Fatalf("Nonce = %+v", rpOpts.Nonce)
	}
	gotNonce, nErr := rpOpts.Nonce.Codec.IssueNonce(object.SHA1, rpOpts.Nonce.Identity, rpOpts.Nonce.Secret, 1700001000)
	wantCompatNonce, _ := transport.GitCompatNonceCodec().IssueNonce(object.SHA1, rpOpts.Nonce.Identity, rpOpts.Nonce.Secret, 1700001000)
	if nErr != nil || gotNonce != wantCompatNonce {
		t.Fatalf("translated Nonce.Codec = (%q, %v), want GitCompatNonceCodec %q", gotNonce, nErr, wantCompatNonce)
	}
	// HTTP committer defaults to `anonymous <anonymous@http.(none)>` when unset (`REQ-receive-pack-like-git-http-identity`)!
	if comm, ok := rpOpts.Committer.Get(); !ok || comm.Name != "anonymous" || comm.Email != "anonymous@http.(none)" {
		t.Fatalf("HTTP Committer = %+v", rpOpts.Committer)
	}
	// Explicit GIT_COMMITTER_NAME/EMAIL overrides HTTP fallback, partial GIT_COMMITTER_NAME fills email from HTTP peer, and disallowed `<`/`>`/`\n` bytes are sanitized.
	explicitID, err := remote.ResolveHTTPCommitterIdentity(nil, newTestEnv(tmpDir, tmpDir, map[string]string{
		"GIT_COMMITTER_NAME":  "Explicit CI",
		"GIT_COMMITTER_EMAIL": "ci@example.com",
	}), "ignored-user", "10.0.0.1")
	if err != nil || explicitID.Name != "Explicit CI" || explicitID.Email != "ci@example.com" {
		t.Fatalf("explicit HTTP committer = (%+v, %v)", explicitID, err)
	}
	partialNameID, err := remote.ResolveHTTPCommitterIdentity(nil, newTestEnv(tmpDir, tmpDir, map[string]string{
		"GIT_COMMITTER_NAME": "Only Name",
	}), "alice<bad>\n", "10.0.0.1>evil")
	if err != nil || partialNameID.Name != "Only Name" || partialNameID.Email != "alicebad@http.10.0.0.1evil" {
		t.Fatalf("partial HTTP committer name = (%+v, %v)", partialNameID, err)
	}
	// HostMaxPackBytes: 0 remains literal 0 rather than silently rewriting to 2 GiB!
	zeroCapOpts, err := remote.TranslateReceivePackOptions(ctx, remote.TranslateReceivePackInputs{
		Format:           object.SHA1,
		Objects:          objs,
		Persister:        objs,
		References:       refs,
		HostMaxPackBytes: 0,
	})
	if err != nil || zeroCapOpts.Limits.MaxPackBytes != 0 {
		t.Fatalf("HostMaxPackBytes=0 gave (%d, %v), want 0", zeroCapOpts.Limits.MaxPackBytes, err)
	}
	// Read-only ReferenceSource (not implementing reference.Store) works with GIT_NAMESPACE on TranslateUploadPackOptions!
	roRefs := readOnlyRefSource{inner: refs}
	roUpOpts, err := remote.TranslateUploadPackOptions(ctx, remote.TranslateUploadPackInputs{
		Environment: nsEnv,
		Format:      object.SHA1,
		Objects:     objs,
		References:  roRefs,
	})
	if err != nil {
		t.Fatalf("TranslateUploadPackOptions(readOnlyRefSource + GIT_NAMESPACE): %v", err)
	}
	if gotVal, lErr := roUpOpts.References.Lookup(ctx, reference.MustNewName("refs/heads/main")); lErr != nil || gotVal.TargetID() != commitID {
		t.Fatalf("read-only namespaced Lookup = (%v, %v)", gotVal, lErr)
	}

	// Hidden ref push is denied by NamePolicy!
	if err := rpOpts.NamePolicy.CheckRefName(ctx, transport.NameCheckRequest{
		Stage: transport.NameCheckResolved,
		Name:  reference.MustNewName("refs/hidden/tip"),
	}); err == nil {
		t.Fatalf("expected NamePolicy to reject push to hidden ref")
	}

	// `receive.denyCurrentBranch = updateInstead` fails deterministically at policy translation (`REQ-receive-pack-worktree-default`)!
	updInsteadView := mustSingleView(t, config.ScopeLocal, "[receive]\n\tdenyCurrentBranch = updateInstead\n")
	if _, err := remote.TranslateReceivePackOptions(ctx, remote.TranslateReceivePackInputs{
		View:       updInsteadView,
		Format:     object.SHA1,
		Objects:    objs,
		Persister:  objs,
		References: refs,
	}); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("updateInstead err = %v, want ErrInvalidServingPolicy", err)
	}

	// 4. TranslateFastImportUnpackLimit precedence: fastimport.unpackLimit > transfer.unpackLimit > 100!
	if lim, err := remote.TranslateFastImportUnpackLimit(nil); err != nil || lim != 100 {
		t.Fatalf("default fastimport unpackLimit = (%d, %v)", lim, err)
	}
	fiView1 := mustSingleView(t, config.ScopeLocal, "[transfer]\n\tunpackLimit = 77\n")
	if lim, err := remote.TranslateFastImportUnpackLimit(fiView1); err != nil || lim != 77 {
		t.Fatalf("transfer.unpackLimit fallback = (%d, %v)", lim, err)
	}
	fiView2 := mustSingleView(t, config.ScopeLocal, "[transfer]\n\tunpackLimit = 77\n[fastimport]\n\tunpackLimit = 12\n")
	if lim, err := remote.TranslateFastImportUnpackLimit(fiView2); err != nil || lim != 12 {
		t.Fatalf("fastimport.unpackLimit = (%d, %v)", lim, err)
	}
}

func TestArchiveConfigGenerationFilterAndUploadArchiveTranslation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-archive-config",
		"REQ-archive-command-refusal",
		"REQ-archive-native-filter-config",
		"REQ-archive-native-filter",
		"REQ-remote-archive-like-git-policy",
		"REQ-remote-archive-formats",
	)

	ctx := context.Background()
	tmpDir := t.TempDir()
	objs, refs, _, treeID := mustSeedMemRepo(t, object.SHA1)
	treeObj, err := objs.Object(ctx, treeID)
	if err != nil {
		t.Fatal(err)
	}
	tree := treeObj.(object.Tree)

	archView := mustSingleView(t, config.ScopeLocal, `
[core]
	bigFileThreshold = 1m
[tar]
	umask = user
[tar "zip"]
	remote = false
[tar "tgz2"]
	command = git archive gzip
	remote = true
[tar "customxz"]
	command = my-xz-filter --threads=2
	remote = true
`)
	cfg, err := remote.TranslateArchiveConfig(archView, 0o027)
	if err != nil {
		t.Fatalf("TranslateArchiveConfig: %v", err)
	}
	if cfg.TarUmask != 0o027 || cfg.BigFileThreshold != 1<<20 {
		t.Fatalf("TarUmask/BigFileThreshold = (%#o, %d)", cfg.TarUmask, cfg.BigFileThreshold)
	}
	// `tar.zip.remote = false` omits `zip`, while `tgz2` and `customxz` with `remote = true` are offered!
	if slices.Contains(cfg.OfferedRemote, "zip") || !slices.Contains(cfg.OfferedRemote, "tgz2") || !slices.Contains(cfg.OfferedRemote, "customxz") {
		t.Fatalf("OfferedRemote = %v", cfg.OfferedRemote)
	}

	// Under default ProfileConfinedExport, selecting `customxz` or `tgz2` with a configured command fails as ErrInvalidArchiveOptions!
	confOpts := archive.DefaultGenerateOptions()
	confOpts.Profile = archive.ProfileConfinedExport
	confOpts.Format = "customxz"
	if err := remote.ResolveArchiveGenerationFormat(cfg, newTestEnv(tmpDir, tmpDir, nil), &confOpts, nil, nil, nil); !errors.Is(err, archive.ErrInvalidOptions) {
		t.Fatalf("confined command refusal err = %v, want ErrInvalidArchiveOptions", err)
	}

	// Under ProfileNative, `"git archive gzip"` runs in-process without subprocess launch!
	var gzOut bytes.Buffer
	natGzipOpts := archive.DefaultGenerateOptions()
	natGzipOpts.Profile = archive.ProfileNative
	natGzipOpts.Format = "tgz2"
	natGzipOpts.Tree = tree
	natGzipOpts.Objects = objs
	natGzipOpts.Output = &gzOut
	if err := remote.ResolveArchiveGenerationFormat(cfg, newTestEnv(tmpDir, tmpDir, nil), &natGzipOpts, nil, nil, nil); err != nil {
		t.Fatalf("ResolveArchiveGenerationFormat(tgz2): %v", err)
	}
	if _, err := archive.Generate(ctx, natGzipOpts); err != nil {
		t.Fatalf("archive.Generate(tgz2): %v", err)
	}
	gr, err := gzip.NewReader(&gzOut)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	unpacked, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !bytes.Contains(unpacked, []byte("readme.txt")) {
		t.Fatalf("in-process gzip tar missing readme.txt (len=%d, err=%v)", len(unpacked), err)
	}

	// Under ProfileNative, external command filter checks RoleArchiveFilter permission and appends ` -N` compression level!
	var invokedArgs []string
	auth := host.ProgramAuthorizerFunc(func(_ context.Context, req host.ProgramRequest) (bool, error) {
		return req.Role == host.RoleArchiveFilter, nil
	})
	streamer := host.ProgramStreamerFunc(func(_ context.Context, req host.ProgramRequest) (host.RunningProgram, error) {
		invokedArgs = slices.Clone(req.Args)
		return newUpperEchoFilterProcess(), nil
	})
	var extOut bytes.Buffer
	natExtOpts := archive.DefaultGenerateOptions()
	natExtOpts.Profile = archive.ProfileNative
	natExtOpts.Format = "customxz"
	natExtOpts.CompressionLevel = opt.Of(6)
	natExtOpts.Tree = tree
	natExtOpts.Objects = objs
	natExtOpts.Output = &extOut
	if err := remote.ResolveArchiveGenerationFormat(cfg, newTestEnv(tmpDir, tmpDir, nil), &natExtOpts, auth, streamer, nil); err != nil {
		t.Fatalf("ResolveArchiveGenerationFormat(customxz): %v", err)
	}
	if _, err := archive.Generate(ctx, natExtOpts); err != nil {
		t.Fatalf("archive.Generate(customxz): %v", err)
	}
	if len(invokedArgs) != 2 || invokedArgs[0] != "-c" || invokedArgs[1] != "my-xz-filter --threads=2 -6" {
		t.Fatalf("invokedArgs = %v", invokedArgs)
	}
	if !bytes.HasPrefix(extOut.Bytes(), []byte("FILTERED:")) {
		t.Fatalf("extOut prefix = %q", extOut.Bytes()[:min(16, extOut.Len())])
	}
	// RefuseProgramStreamer() returns dual transport.ErrProgramRefused + program.ErrProgramRefused!
	var refusedOut bytes.Buffer
	refusedExtOpts := natExtOpts
	refusedExtOpts.Output = &refusedOut
	if err := remote.ResolveArchiveGenerationFormat(cfg, newTestEnv(tmpDir, tmpDir, nil), &refusedExtOpts, auth, host.RefuseProgramStreamer(), nil); err != nil {
		t.Fatalf("ResolveArchiveGenerationFormat(refused streamer): %v", err)
	}
	_, refGenErr := archive.Generate(ctx, refusedExtOpts)
	if !errors.Is(refGenErr, transport.ErrProgramRefused) || !errors.Is(refGenErr, host.ErrProgramRefused) {
		t.Fatalf("RefuseProgramStreamer archive.Generate err = %v, want dual ErrProgramRefused", refGenErr)
	}

	// TranslateUploadArchiveOptions: allowUnreachable=false vs true + HostIDPolicy cap!
	uaDefault, err := remote.TranslateUploadArchiveOptions(ctx, remote.TranslateUploadArchiveInputs{
		View:         archView,
		Environment:  newTestEnv(tmpDir, tmpDir, nil),
		Format:       object.SHA1,
		Objects:      objs,
		References:   refs,
		ProcessUmask: 0o022,
	})
	if err != nil {
		t.Fatalf("TranslateUploadArchiveOptions(default): %v", err)
	}
	if uaDefault.SyntaxPolicy != archive.SyntaxRefOrRefPath || uaDefault.IDPolicy != transport.IDPolicyWithinView {
		t.Fatalf("uaDefault policy = (%v, %v)", uaDefault.SyntaxPolicy, uaDefault.IDPolicy)
	}

	allowUnreachView := mustSingleView(t, config.ScopeLocal, "[uploadarchive]\n\tallowUnreachable = true\n")
	uaUnreach, err := remote.TranslateUploadArchiveOptions(ctx, remote.TranslateUploadArchiveInputs{
		View:         allowUnreachView,
		Environment:  newTestEnv(tmpDir, tmpDir, nil),
		Format:       object.SHA1,
		Objects:      objs,
		References:   refs,
		ProcessUmask: 0o002,
		HostIDPolicy: transport.IDPolicyWithinView,
	})
	if err != nil {
		t.Fatalf("TranslateUploadArchiveOptions(allowUnreachable): %v", err)
	}
	if uaUnreach.SyntaxPolicy != archive.SyntaxRevisionExpression || uaUnreach.IDPolicy != transport.IDPolicyWithinView {
		t.Fatalf("HostIDPolicy cap failed: (%v, %v)", uaUnreach.SyntaxPolicy, uaUnreach.IDPolicy)
	}
}

type fakeFilterProc struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    bytes.Buffer
	inEOF  bool
	closed bool
}

func newUpperEchoFilterProcess() *fakeFilterProc {
	p := &fakeFilterProc{}
	p.cond = sync.NewCond(&p.mu)
	p.buf.WriteString("FILTERED:")
	return p
}

type fakeFilterStdin struct{ p *fakeFilterProc }

func (w fakeFilterStdin) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	if w.p.closed || w.p.inEOF {
		return 0, io.ErrClosedPipe
	}
	n, err := w.p.buf.Write(b)
	w.p.cond.Broadcast()
	return n, err
}

func (w fakeFilterStdin) Close() error {
	w.p.mu.Lock()
	w.p.inEOF = true
	w.p.cond.Broadcast()
	w.p.mu.Unlock()
	return nil
}

type fakeFilterStdout struct{ p *fakeFilterProc }

func (r fakeFilterStdout) Read(dst []byte) (int, error) {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	for r.p.buf.Len() == 0 && !r.p.inEOF && !r.p.closed {
		r.p.cond.Wait()
	}
	if r.p.buf.Len() > 0 {
		return r.p.buf.Read(dst)
	}
	return 0, io.EOF
}

func (r fakeFilterStdout) Close() error {
	r.p.mu.Lock()
	r.p.closed = true
	r.p.cond.Broadcast()
	r.p.mu.Unlock()
	return nil
}

func (p *fakeFilterProc) Stdin() io.WriteCloser { return fakeFilterStdin{p: p} }
func (p *fakeFilterProc) Stdout() io.ReadCloser { return fakeFilterStdout{p: p} }
func (p *fakeFilterProc) Stderr() []byte        { return nil }
func (p *fakeFilterProc) Wait() (int, error)    { return 0, nil }
func (p *fakeFilterProc) Close() error {
	p.mu.Lock()
	p.closed = true
	p.inEOF = true
	p.cond.Broadcast()
	p.mu.Unlock()
	return nil
}

type readOnlyRefSource struct {
	inner transport.ReferenceSource
}

func (r readOnlyRefSource) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return r.inner.Lookup(ctx, name)
}

func (r readOnlyRefSource) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return r.inner.Each(ctx, prefix, fn)
}

type failWriteSink struct{ err error }

func (w failWriteSink) Write([]byte) (int, error) { return 0, w.err }

type stalledStdinFilterProc struct {
	mu     sync.Mutex
	cond   *sync.Cond
	closed bool
}

func newStalledStdinFilterProc() *stalledStdinFilterProc {
	p := &stalledStdinFilterProc{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *stalledStdinFilterProc) Stdin() io.WriteCloser { return stalledFilterStdin{p: p} }
func (p *stalledStdinFilterProc) Stdout() io.ReadCloser {
	return io.NopCloser(strings.NewReader("some-output"))
}
func (p *stalledStdinFilterProc) Stderr() []byte     { return nil }
func (p *stalledStdinFilterProc) Wait() (int, error) { return 0, nil }
func (p *stalledStdinFilterProc) Close() error {
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
	return nil
}

type stalledFilterStdin struct{ p *stalledStdinFilterProc }

func (w stalledFilterStdin) Write([]byte) (int, error) {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	for !w.p.closed {
		w.p.cond.Wait()
	}
	return 0, io.ErrClosedPipe
}

func (w stalledFilterStdin) Close() error { return nil }

func TestExternalArchiveTarFilterNilStreamerOutputErrorAndLargeStdinEarlyExit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	quotedExe := "'" + strings.ReplaceAll(exe, "'", `'\''`) + "'"
	filterView := mustSingleView(t, config.ScopeLocal, "[tar \"custom\"]\n\tcommand = "+quoteINIValue(quotedExe)+"\n\tremote = true\n")
	largeTar := bytes.Repeat([]byte("TARBLOCK"), 48*1024) // 384 KiB (> OS pipe buffer)

	// 1. Nil Streamer must return dual ErrProgramRefused (transport + host) even when Authorizer allows!
	nilStreamerUA, err := remote.TranslateUploadArchiveOptions(ctx, remote.TranslateUploadArchiveInputs{
		View:       filterView,
		Format:     object.SHA1,
		Authorizer: host.AllowAllPrograms(),
		Streamer:   nil,
	})
	if err != nil {
		t.Fatalf("TranslateUploadArchiveOptions(nil streamer): %v", err)
	}
	if len(nilStreamerUA.CustomFilters) != 1 {
		t.Fatalf("expected 1 CustomFilter, got %d", len(nilStreamerUA.CustomFilters))
	}
	var dummyOut bytes.Buffer
	refErr := nilStreamerUA.CustomFilters[0].Filter.FilterTarStream(ctx, archive.TarStreamFilterRequest{
		Output: &dummyOut,
		WriteTar: func(_ context.Context, w io.Writer) error {
			_, wErr := w.Write([]byte("tar"))
			return wErr
		},
	})
	if !errors.Is(refErr, transport.ErrProgramRefused) || !errors.Is(refErr, host.ErrProgramRefused) {
		t.Fatalf("nil Streamer FilterTarStream err = %v, want dual ErrProgramRefused", refErr)
	}

	// 2. Output writer failure must close running process before awaiting blocked stdin pump (no deadlock!).
	sinkErr := errors.New("downstream client disconnected")
	stalledUA, err := remote.TranslateUploadArchiveOptions(ctx, remote.TranslateUploadArchiveInputs{
		View:       filterView,
		Format:     object.SHA1,
		Authorizer: host.AllowAllPrograms(),
		Streamer: host.ProgramStreamerFunc(func(context.Context, host.ProgramRequest) (host.RunningProgram, error) {
			return newStalledStdinFilterProc(), nil
		}),
	})
	if err != nil {
		t.Fatalf("TranslateUploadArchiveOptions(stalled): %v", err)
	}
	outFailErr := stalledUA.CustomFilters[0].Filter.FilterTarStream(ctx, archive.TarStreamFilterRequest{
		Output: failWriteSink{err: sinkErr},
		WriteTar: func(_ context.Context, w io.Writer) error {
			_, wErr := w.Write(largeTar)
			return wErr
		},
	})
	if !errors.Is(outFailErr, sinkErr) {
		t.Fatalf("FilterTarStream(Output fail) = %v, want %v", outFailErr, sinkErr)
	}

	// 3. Live process closing stdin early with >256 KiB tar stream: exit 0 tolerates EPIPE, exit 1 surfaces FilterFailedError!
	exit0UA, err := remote.TranslateUploadArchiveOptions(ctx, remote.TranslateUploadArchiveInputs{
		View: filterView,
		Environment: host.NewEnvironment(host.EnvironmentOptions{
			Env: map[string]string{"GITGO_TAR_FILTER_EARLY_EXIT": "0"},
		}),
		Format:     object.SHA1,
		Authorizer: host.AllowAllPrograms(),
		Streamer:   host.ExecProgramStreamer(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var exit0Out bytes.Buffer
	if fErr := exit0UA.CustomFilters[0].Filter.FilterTarStream(ctx, archive.TarStreamFilterRequest{
		Output: &exit0Out,
		WriteTar: func(_ context.Context, w io.Writer) error {
			_, wErr := w.Write(largeTar)
			return wErr
		},
	}); fErr != nil || exit0Out.String() != "SHORT-ARCHIVE-HEADER" {
		t.Fatalf("FilterTarStream(early exit 0, 384 KiB) = (%q, %v), want SHORT-ARCHIVE-HEADER / nil", exit0Out.String(), fErr)
	}

	exit1UA, err := remote.TranslateUploadArchiveOptions(ctx, remote.TranslateUploadArchiveInputs{
		View: filterView,
		Environment: host.NewEnvironment(host.EnvironmentOptions{
			Env: map[string]string{"GITGO_TAR_FILTER_EARLY_EXIT": "1"},
		}),
		Format:     object.SHA1,
		Authorizer: host.AllowAllPrograms(),
		Streamer:   host.ExecProgramStreamer(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var exit1Out bytes.Buffer
	var filterFailed *archive.FilterFailedError
	if fErr := exit1UA.CustomFilters[0].Filter.FilterTarStream(ctx, archive.TarStreamFilterRequest{
		Output: &exit1Out,
		WriteTar: func(_ context.Context, w io.Writer) error {
			_, wErr := w.Write(largeTar)
			return wErr
		},
	}); !errors.As(fErr, &filterFailed) || filterFailed.ExitCode != 1 {
		t.Fatalf("FilterTarStream(early exit 1, 384 KiB) = %v, want *archive.FilterFailedError{ExitCode: 1}", fErr)
	}
}
