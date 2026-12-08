package ssh_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lfs"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
)

func ExampleServeAuthenticate() {
	ctx := context.Background()
	addr := transport.MustParseAddress("ssh://git@git.example:2222/team/repo")
	endpoint, err := lfsssh.DeriveHTTPSFallbackEndpoint(addr)
	if err != nil {
		panic(err)
	}

	cmdLine, err := transport.FormatSSHCustomCommand("git-lfs-authenticate", "team/repo.git", "download")
	if err != nil {
		panic(err)
	}
	repoPath, op, err := lfsssh.ParseAuthenticateCommand(cmdLine)
	if err != nil {
		panic(err)
	}

	var out bytes.Buffer
	opts := lfsssh.DefaultAuthenticateServerOptions()
	opts.Repo = lfs.NewRepositoryID(repoPath)
	opts.Principal = lfs.NewPrincipalID("alice")
	opts.Operation = op
	opts.Clock = object.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	opts.Authorizer = lfs.ServerAuthorizerFunc(func(_ context.Context, _ lfs.ServerAuthRequest) (bool, error) {
		return true, nil
	})
	opts.Minter = lfsssh.AuthenticateMinterFunc(func(_ context.Context, _ lfsssh.AuthenticateMintRequest) (lfsssh.AuthenticateReply, error) {
		return lfsssh.AuthenticateReply{
			Href:      endpoint,
			Header:    map[string]string{"Authorization": "Bearer example-token"},
			ExpiresIn: opt.Of(int64(300)),
		}, nil
	})
	if err := lfsssh.ServeAuthenticate(ctx, &out, opts); err != nil {
		panic(err)
	}
	fmt.Printf("repo=%s op=%s\n%s\n", repoPath, op, strings.TrimSpace(out.String()))
	// Output:
	// repo=team/repo.git op=download
	// {"href":"https://git.example/team/repo.git/info/lfs","header":{"Authorization":"Bearer example-token"},"expires_in":300}
}
