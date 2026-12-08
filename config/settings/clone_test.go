package settings_test

import (
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestCloneConfigRequestAndSnapshotStructs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-clone-initial-config",
		"REQ-porcelain-clone-options",
		"REQ-porcelain-clone-config",
	)

	k, err := config.ParseKey("remote.origin.url")
	if err != nil {
		t.Fatal(err)
	}
	initReq := settings.InitialCloneConfigRequest{
		TemplateConfig: []byte("[core]\n\tbare = false\n"),
		InitialEntries: []config.Entry{{Key: k, Value: "https://example.com/repo.git"}},
		WaitBound:      time.Second,
	}
	if len(initReq.InitialEntries) != 1 || initReq.WaitBound != time.Second {
		t.Fatalf("InitialCloneConfigRequest mismatch: %+v", initReq)
	}

	readReq := settings.ReadCloneConfigRequest{
		RawSourceURL: "https://example.com/repo.git",
		Format:       object.SHA1,
	}
	if readReq.Format != object.SHA1 {
		t.Fatalf("ReadCloneConfigRequest mismatch: %+v", readReq)
	}

	mainRef, err := reference.NewName("refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	snap := settings.CloneConfigSnapshot{
		DefaultRemoteName: "origin",
		DefaultBranch:     mainRef,
		RejectShallow:     true,
		HasRejectShallow:  true,
	}
	if snap.DefaultBranch != mainRef || !snap.RejectShallow {
		t.Fatalf("CloneConfigSnapshot mismatch: %+v", snap)
	}

	finalReq := settings.FinalCloneConfigRequest{
		RemoteName:   "origin",
		RemoteURL:    "https://example.com/repo.git",
		TagMode:      opt.Of(settings.TagsNone),
		Branch:       mainRef,
		BranchRemote: "origin",
		BranchMerge:  mainRef,
	}
	if finalReq.TagMode.ValueOrZero() != settings.TagsNone || finalReq.Branch != mainRef {
		t.Fatalf("FinalCloneConfigRequest mismatch: %+v", finalReq)
	}
}
