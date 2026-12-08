package bundle_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestParseBundleListConfigRelativeURIAndUnknownKeys(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-bundle-list",
	)

	cfgText := `# Bundle list sample
[bundle]
	version = 1
	mode = any
	heuristic = creationToken
	unknownGlobal = ignored

[bundle "base-2026"]
	uri = ./2026/base.bundle
	creationToken = 100
	location = east-1 ; unknown hint retained, not treated as URI!

[bundle "inc \"quoted\""]
	uri = ../shared/inc.bundle
	creationToken = 250

[other "sec"]
	url = https://evil.example/never-used.bundle
`

	list, err := bundle.ParseListConfig("https://cdn.example.com/repos/git-go/bundle-list", []byte(cfgText))
	if err != nil {
		t.Fatalf("ParseListConfig: %v", err)
	}
	if !list.Usable() || !list.SupportedV1 || list.Mode != bundle.ListModeAny || list.Heuristic != bundle.HeuristicCreationToken {
		t.Fatalf("unexpected parsed list metadata: %+v", list)
	}
	if len(list.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %+v", list.Entries)
	}
	if list.Entries[0].ID != "base-2026" || list.Entries[0].URI != "https://cdn.example.com/repos/git-go/2026/base.bundle" || list.Entries[0].CreationToken != 100 {
		t.Fatalf("entry[0] mismatch: %+v", list.Entries[0])
	}
	if list.Entries[1].ID != `inc "quoted"` || list.Entries[1].URI != "https://cdn.example.com/repos/shared/inc.bundle" || list.Entries[1].CreationToken != 250 {
		t.Fatalf("entry[1] mismatch: %+v", list.Entries[1])
	}
	if len(list.UnknownKeys) != 3 {
		t.Fatalf("expected 3 unknown keys retained without becoming entries, got %+v", list.UnknownKeys)
	}

	// Unknown bundle.version=2 marks Usable() == false without returning a syntax error!
	v2List, err := bundle.ParseListConfig("https://cdn.example.com/list", []byte("[bundle]\n\tversion = 2\n\tmode = all\n[bundle \"one\"]\n\turi = a.bundle\n"))
	if err != nil || v2List.Usable() || v2List.SupportedV1 {
		t.Fatalf("expected version=2 list to be non-usable without syntax error, got (%+v, %v)", v2List, err)
	}

	// Missing URI on a bundle.<id> entry marks Usable() == false!
	noURIList, err := bundle.ParseListConfig("https://cdn.example.com/list", []byte("[bundle]\n\tversion = 1\n\tmode = all\n[bundle \"broken\"]\n\tcreationToken = 1\n"))
	if err != nil || noURIList.Usable() {
		t.Fatalf("expected entry missing uri to mark list unusable, got (%+v, %v)", noURIList, err)
	}

	// NUL byte or unclosed quote fails with ErrInvalidBundle!
	if _, err := bundle.ParseListConfig("https://cdn.example.com/list", []byte("[bundle]\x00\nversion = 1\n")); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Fatalf("expected ErrInvalidBundle on NUL byte, got %v", err)
	}
	if _, err := bundle.ParseListConfig("https://cdn.example.com/list", []byte("[bundle \"unclosed]\nversion = 1\n")); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Fatalf("expected ErrInvalidBundle on unclosed quote, got %v", err)
	}
}
