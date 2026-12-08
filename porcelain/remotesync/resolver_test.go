package remotesync_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestDirectoryFetchHeadSinkReplaceAndAppend(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-porcelain-fetch-head")

	ctx := context.Background()
	gitDir := t.TempDir()
	sinkOpts := remotesync.DefaultDirectoryFetchHeadSinkOptions()
	sinkOpts.WorktreeGitDir = gitDir
	sink := remotesync.NewDirectoryFetchHeadSink(sinkOpts)

	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")

	if err := sink.WriteFetchHead(ctx, []transport.FetchHeadRecord{
		{ID: id1, ForMerge: true, SourceName: "branch 'main'", RemoteURL: "https://example.com/a.git"},
	}, false, time.Second); err != nil {
		t.Fatalf("WriteFetchHead(replace): %v", err)
	}

	if err := sink.WriteFetchHead(ctx, []transport.FetchHeadRecord{
		{ID: id2, ForMerge: false, SourceName: "branch 'dev'", RemoteURL: "https://example.com/b.git"},
	}, true, time.Second); err != nil {
		t.Fatalf("WriteFetchHead(append): %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(gitDir, "FETCH_HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], id1.String()) || !strings.HasPrefix(lines[1], id2.String()) {
		t.Fatalf("unexpected FETCH_HEAD lines: %v", lines)
	}
}
