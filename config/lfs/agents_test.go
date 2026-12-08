package lfs_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	cfglfs "github.com/greatliontech/git-go/config/lfs"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestTranslateCustomAgentsAndResolveStandaloneAgent(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-adapters",
		"REQ-lfs-transfer-agent-config",
		"REQ-lfs-transfer-agent-offer",
		"REQ-lfs-transfer-agent-permission",
		"REQ-lfs-transfer-standalone-setting",
	)

	ctx := context.Background()

	// 1. Untrusted `.lfsconfig` `lfs.customtransfer.*` entries MUST never define custom agents (`REQ-lfs-transfer-agent-permission`).
	inTreeMem := filetree.NewMem(filetree.MemOptions{})
	if err := inTreeMem.AddFile(ctx, ".lfsconfig", []byte("[lfs \"customtransfer.evil\"]\n\tpath = /bin/sh\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	inTreeLoaded, err := cfglfs.Load(ctx, cfglfs.SourceOptions{ExplicitFileTree: inTreeMem})
	if err != nil {
		t.Fatal(err)
	}

	agMC := cfglfs.Merge(parseTestView(t, strings.Join([]string{
		`[lfs "customtransfer.S3Agent"]`,
		`	path = /usr/local/bin/lfs-s3`,
		`	args = --bucket \"my bucket\" --profile='prod'`,
		`	concurrent = false`,
		`	direction = upload`,
		`[lfs "customtransfer.dotted.bad"]`,
		`	path = /bin/ignored`,
		`[lfs "customtransfer.InvalidDir"]`,
		`	path = /usr/local/bin/other`,
		`	direction = sideways`,
		`[lfs "customtransfer.basic"]`,
		`	path = /usr/local/bin/shadow-basic`,
	}, "\n")), inTreeLoaded)

	agents, err := cfglfs.TranslateCustomAgents(agMC)
	if err != nil {
		t.Fatalf("TranslateCustomAgents: %v", err)
	}
	if len(agents) != 3 || agents[0].Name != "S3Agent" || agents[0].Concurrent || len(agents[0].Args) != 3 || agents[0].Args[1] != "my bucket" || agents[0].Args[2] != "--profile=prod" {
		t.Fatalf("parsed agents = %+v", agents)
	}
	if agents[1].Direction != lfs.AgentDirectionNone {
		t.Fatalf("invalid direction must map to lfs.AgentDirectionNone, got %v", agents[1].Direction)
	}

	upOffers := lfs.OfferedAdapters(lfs.TransferUpload, false, true, agents)
	if len(upOffers) != 3 || upOffers[0] != "tus" || upOffers[1] != "basic" || upOffers[2] != "S3Agent" {
		t.Fatalf("OfferedAdapters(upload) = %v, want [tus basic S3Agent]", upOffers)
	}
	dlOffers := lfs.OfferedAdapters(lfs.TransferDownload, false, true, agents)
	if len(dlOffers) != 1 || dlOffers[0] != "basic" {
		t.Fatalf("OfferedAdapters(download) = %v, want [basic]", dlOffers)
	}

	// Malformed shell quoting in `.args` fails with `*cfglfs.InvalidConfigError` (and redacts embedded secrets).
	badArgsMC := cfglfs.Merge(parseTestView(t, "[lfs \"customtransfer.Bad\"]\n\tpath = /usr/bin/ag\n\targs = 'unterminated https://user:secret99@example.com\n"), cfglfs.Loaded{})
	_, qErr := cfglfs.TranslateCustomAgents(badArgsMC)
	if !errors.Is(qErr, cfglfs.ErrInvalidConfig) {
		t.Fatalf("TranslateCustomAgents(unterminated quote) = %v, want ErrInvalidConfig", qErr)
	}
	if strings.Contains(qErr.Error(), "secret99") {
		t.Fatalf("InvalidConfigError leaked secret: %v", qErr)
	}

	// 2. `ResolveStandaloneAgent`: URL-scoped -> unscoped -> `IsFileEndpoint` -> empty (`REQ-lfs-transfer-standalone-setting`).
	saMC := cfglfs.Merge(parseTestView(t, strings.Join([]string{
		`[lfs "https://scoped.example.com"]`,
		`	standalonetransferagent = ScopedAgent`,
		`[lfs]`,
		`	standalonetransferagent = FallbackAgent`,
	}, "\n")), cfglfs.Loaded{})

	if got, err := cfglfs.ResolveStandaloneAgent(saMC, lfs.Endpoint{Endpoint: "https://scoped.example.com/org/repo.git/info/lfs"}); err != nil || got != "ScopedAgent" {
		t.Fatalf("ResolveStandaloneAgent(URL-scoped) = (%q, %v), want \"ScopedAgent\"", got, err)
	}
	if got, err := cfglfs.ResolveStandaloneAgent(saMC, lfs.Endpoint{Endpoint: "https://other.example.com/org/repo.git/info/lfs"}); err != nil || got != "FallbackAgent" {
		t.Fatalf("ResolveStandaloneAgent(unscoped fallback) = (%q, %v), want \"FallbackAgent\"", got, err)
	}
	if got, err := cfglfs.ResolveStandaloneAgent(cfglfs.MergedConfig{}, lfs.Endpoint{Endpoint: "file:///tmp/repo.git", IsFileEndpoint: true}); err != nil || got != lfs.StandaloneFileAdapterName {
		t.Fatalf("ResolveStandaloneAgent(file endpoint) = (%q, %v), want %q", got, err, lfs.StandaloneFileAdapterName)
	}
	if got, err := cfglfs.ResolveStandaloneAgent(cfglfs.MergedConfig{}, lfs.Endpoint{Endpoint: "https://other.example.com/org/repo.git/info/lfs"}); err != nil || got != "" {
		t.Fatalf("ResolveStandaloneAgent(HTTP without standalone) = (%q, %v), want empty", got, err)
	}
}
