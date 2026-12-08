// Command custom-transport-carrier demonstrates registering a custom
// in-memory full-duplex stream transport.Carrier so unmodified Clone, Push,
// and Fetch operations run over a custom framing fabric.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/transport"
)

func run(ctx context.Context, out io.Writer) error {
	const remoteURL = "mempipe://repo"

	fabric := newMempipeFabric()
	mainRef := reference.MustNewName("refs/heads/main")
	releaseRef := reference.MustNewName("refs/heads/release")

	serverRepo, c1, err := seedHostedRepo(ctx, fabric, "repo", mainRef)
	if err != nil {
		return err
	}
	dial := fabric.DialOptions()

	// 1. Run unmodified git.Clone over mempipe://repo into a temp directory.
	cloneDir, err := os.MkdirTemp("", "git-go-mempipe-clone-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cloneDir)

	cloneOpts := git.DefaultCloneOptions()
	cloneOpts.Dial = dial
	cloneRes, err := git.Clone(ctx, remoteURL, cloneDir, cloneOpts)
	if err != nil {
		return err
	}
	_ = cloneRes.Repository.Close()

	checkedOutBytes, err := os.ReadFile(filepath.Join(cloneDir, "README.md"))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "1. git.Clone(%s): head=%s readme=%q\n",
		remoteURL, c1.ID(), strings.TrimSpace(string(checkedOutBytes)))

	// 2. Hydrate c1 into an in-memory client store via transport.Fetch, author c2
	//    on top of it, and push back over mempipe://repo via atomic transport.Push.
	pusherObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		return err
	}
	seedFetchOpts := transport.DefaultFetchOptions()
	seedFetchOpts.Format = object.SHA1
	seedFetchOpts.Objects = pusherObjs
	seedFetchOpts.Persister = pusherObjs
	seedFetchOpts.WantRefs = []reference.Name{mainRef}
	seedFetchOpts.UnpackLimit = 1000
	if _, err := transport.Fetch(ctx, remoteURL, dial, seedFetchOpts); err != nil {
		return err
	}

	rawC1, err := pusherObjs.Object(ctx, c1.ID())
	if err != nil {
		return err
	}
	boundC1 := object.BindReader(rawC1, pusherObjs).(object.Commit)
	c2, err := writeSingleFileCommit(ctx, pusherObjs, boundC1, "CHANGELOG.md", "v0.2: pushed over mempipe\n", "add changelog", 1730000060)
	if err != nil {
		return err
	}

	pushOpts := transport.DefaultPushOptions()
	pushOpts.Format = object.SHA1
	pushOpts.Objects = pusherObjs
	pushOpts.Atomic = true
	pushOpts.Commands = []transport.ClientPushCommand{{
		Ref:        mainRef,
		ExpectKind: transport.PushExpectID,
		ExpectedID: c1.ID(),
		NewID:      c2.ID(),
	}}
	pushRes, err := transport.Push(ctx, remoteURL, dial, pushOpts)
	if err != nil {
		return err
	}
	srvMainAfterPush, err := serverRepo.Refs.Lookup(ctx, mainRef)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "2. transport.Push(%s): unpack=%s main=%s\n",
		remoteURL, pushRes.UnpackStatus, srvMainAfterPush.TargetID())

	// 3. Publish a server-side release branch and fetch it incrementally via
	//    transport.Fetch, advertising our existing main tip via LocalTips.
	c3, err := publishServerRelease(ctx, serverRepo, c2.ID(), releaseRef)
	if err != nil {
		return err
	}

	fetchOpts := transport.DefaultFetchOptions()
	fetchOpts.Format = object.SHA1
	fetchOpts.Objects = pusherObjs
	fetchOpts.Persister = pusherObjs
	fetchOpts.WantRefs = []reference.Name{releaseRef}
	fetchOpts.LocalTips = []transport.NamedTip{{Name: mainRef, ID: c2.ID()}}
	fetchOpts.UnpackLimit = 1000
	if _, err := transport.Fetch(ctx, remoteURL, dial, fetchOpts); err != nil {
		return err
	}

	hasC3, err := pusherObjs.Has(ctx, c3.ID())
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "3. transport.Fetch(%s): release=%s present=%v (upload_sessions=%d receive_sessions=%d)\n",
		remoteURL, c3.ID(), hasC3, fabric.uploadCalls.Load(), fabric.pushCalls.Load())
	return nil
}

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
