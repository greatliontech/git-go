package remote_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	gossh "golang.org/x/crypto/ssh"
)

type scopeRaw struct {
	scope config.Scope
	name  string
	raw   string
}

func mustBuildView(t testing.TB, parts ...scopeRaw) *config.View {
	t.Helper()
	srcs := make([]config.Source, 0, len(parts))
	for i, p := range parts {
		name := p.name
		if name == "" {
			name = "test.cfg"
		}
		src, err := config.Parse([]byte(p.raw), config.Origin{
			Scope: p.scope,
			Kind:  config.OriginKindFile,
			Name:  name,
		})
		if err != nil {
			t.Fatalf("config.Parse[%d]: %v", i, err)
		}
		srcs = append(srcs, src)
	}
	v, err := config.NewView(srcs...)
	if err != nil {
		t.Fatalf("config.NewView: %v", err)
	}
	return &v
}

func mustSingleView(t testing.TB, scope config.Scope, raw string) *config.View {
	t.Helper()
	return mustBuildView(t, scopeRaw{scope: scope, raw: raw})
}

type eventCollector struct {
	mu     sync.Mutex
	events []transport.Event
}

func (c *eventCollector) OnEvent(ev transport.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	evCopy := ev
	evCopy.Message = slices.Clone(ev.Message)
	c.events = append(c.events, evCopy)
}

func (c *eventCollector) Snapshot() []transport.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.events)
}

func mustSeedMemRepo(t testing.TB, format object.Format) (*objmem.Store, *refmem.Store, object.ID, object.ID) {
	t.Helper()
	ctx := context.Background()
	objs, storeErr := objmem.New(format, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.New(format, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}

	blob, err := object.NewBlob(ctx, format, object.NewBytesContent([]byte("hello world\n")))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	if err := objs.Persist(ctx, blob); err != nil {
		t.Fatalf("Persist blob: %v", err)
	}
	ent, err := object.NewEntry("readme.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	tree, err := object.NewTree(ctx, format, []object.Entry{ent})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	if err := objs.Persist(ctx, tree); err != nil {
		t.Fatalf("Persist tree: %v", err)
	}
	ident := object.Identity{
		Name:  "Test Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	cm, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewBytesContent([]byte("initial commit\n")),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	if err := objs.Persist(ctx, cm); err != nil {
		t.Fatalf("Persist commit: %v", err)
	}
	if _, err := refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/heads/main"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(cm.ID()),
			},
			{
				Name: reference.MustNewName("HEAD"),
				Old:  reference.ExpectAny(),
				New:  reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
			},
		},
	}); err != nil {
		t.Fatalf("refs.Update: %v", err)
	}
	return objs, refs, cm.ID(), tree.ID()
}

func mustInitLocalGitDirRepo(t testing.TB, dir string, bare bool, format object.Format) (*repository.Repository, object.ID) {
	t.Helper()
	ctx := context.Background()
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Bare = bare
	initOpts.Format = format
	repo, err := gitdir.Init(ctx, dir, initOpts)
	if err != nil {
		t.Fatalf("gitdir.Init(%q): %v", dir, err)
	}

	blob, err := object.NewBlob(ctx, format, object.NewBytesContent([]byte("local repo payload\n")))
	if err != nil {
		t.Fatalf("NewBlob: %v", err)
	}
	ent, err := object.NewEntry("file.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	tree, err := object.NewTree(ctx, format, []object.Entry{ent})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	ident := object.Identity{
		Name:  "Local Builder",
		Email: "builder@example.com",
		When:  object.RecordedTime{Seconds: 1700000100, OffsetMinutes: 0},
	}
	cm, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewBytesContent([]byte("seed local repo\n")),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	if err := repo.Objects().Persist(ctx, blob, tree, cm); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	if _, err := repo.RawReferences().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/heads/main"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(cm.ID()),
			},
			{
				Name: reference.MustNewName("HEAD"),
				Old:  reference.ExpectAny(),
				New:  reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
			},
		},
	}); err != nil {
		t.Fatalf("References.Update: %v", err)
	}
	return repo, cm.ID()
}

type certFixture struct {
	certPEM        []byte
	certDER        []byte
	keyPEM         []byte
	keyDER         []byte
	encOpenSSHPEM  []byte
	sshUnencrypted []byte
	certPath       string
	keyPath        string
	certDERPath    string
	keyDERPath     string
	encKeyPath     string
	sshKeyPath     string
	sshEncKeyPath  string
	spkiDER        []byte
}

func mustWriteCertAndSSHFixtures(t testing.TB, dir string, passphrase string) certFixture {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               pkix.Name{CommonName: "client.example.com"},
		NotBefore:             time.Unix(1600000000, 0),
		NotAfter:              time.Unix(2000000000, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	parsedCert, err := x509.ParseCertificate(certDER)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	unencSSHBlk, err := gossh.MarshalPrivateKey(priv, "unencrypted-test")
	if err != nil {
		t.Fatalf("MarshalPrivateKey: %v", err)
	}
	unencSSHPEM := pem.EncodeToMemory(unencSSHBlk)

	encSSHBlk, err := gossh.MarshalPrivateKeyWithPassphrase(priv, "encrypted-test", []byte(passphrase))
	if err != nil {
		t.Fatalf("MarshalPrivateKeyWithPassphrase: %v", err)
	}
	encSSHPEM := pem.EncodeToMemory(encSSHBlk)

	writeFile := func(name string, content []byte) string {
		p := filepath.Join(dir, name)
		if wErr := os.WriteFile(p, content, 0o600); wErr != nil {
			t.Fatalf("WriteFile(%s): %v", name, wErr)
		}
		return p
	}

	return certFixture{
		certPEM:        certPEM,
		certDER:        certDER,
		keyPEM:         keyPEM,
		keyDER:         keyDER,
		encOpenSSHPEM:  encSSHPEM,
		sshUnencrypted: unencSSHPEM,
		certPath:       writeFile("client.pem", certPEM),
		keyPath:        writeFile("client.key", keyPEM),
		certDERPath:    writeFile("client.der", certDER),
		keyDERPath:     writeFile("client-key.der", keyDER),
		encKeyPath:     writeFile("client-enc.key", encSSHPEM),
		sshKeyPath:     writeFile("id_ecdsa", unencSSHPEM),
		sshEncKeyPath:  writeFile("id_ecdsa_enc", encSSHPEM),
		spkiDER:        parsedCert.RawSubjectPublicKeyInfo,
	}
}

func newTestEnv(wd, home string, vars map[string]string) host.Environment {
	var homeOpt opt.Val[string]
	if home != "" {
		homeOpt = opt.Of(home)
	}
	return host.NewEnvironment(host.EnvironmentOptions{
		WorkingDir: wd,
		HomeDir:    homeOpt,
		Env:        vars,
		Clock:      func() time.Time { return time.Unix(1700000500, 0).UTC() },
	})
}

type nopWriteBuf struct {
	bytes.Buffer
}

func (b *nopWriteBuf) Close() error { return nil }

type memCredHelperProc struct {
	stdin    nopWriteBuf
	stdout   []byte
	stderr   []byte
	exitCode int
}

func newMemCredHelperProc(stdout, stderr []byte, exitCode int) host.RunningProgram {
	return &memCredHelperProc{
		stdout:   slices.Clone(stdout),
		stderr:   slices.Clone(stderr),
		exitCode: exitCode,
	}
}

func (p *memCredHelperProc) Stdin() io.WriteCloser { return &p.stdin }
func (p *memCredHelperProc) Stdout() io.ReadCloser { return io.NopCloser(bytes.NewReader(p.stdout)) }
func (p *memCredHelperProc) Stderr() []byte        { return slices.Clone(p.stderr) }
func (p *memCredHelperProc) Wait() (int, error)    { return p.exitCode, nil }
func (p *memCredHelperProc) Close() error          { return nil }
