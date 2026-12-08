package filterproto_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/worktree/filterproto"
)

func ExampleClient_Convert() {
	ctx := context.Background()
	clientEnd, serverEnd := pktline.NewMemoryPipe()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = filterproto.Serve(ctx, serverEnd, serverEnd, filterproto.HandlerFunc(
			func(_ context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
				data, err := io.ReadAll(content)
				if err != nil {
					return filterproto.Response{}, err
				}
				out := fmt.Sprintf("[%s:%s]%s", req.Direction, req.Pathname, strings.ToUpper(string(data)))
				return filterproto.Response{
					Status:  filterproto.StatusSuccess,
					Content: bytes.NewReader([]byte(out)),
				}, nil
			},
		), filterproto.DefaultServerOptions())
		_ = serverEnd.Close()
	}()

	client, err := filterproto.NewClientConn(
		filterproto.NewStreamConn(clientEnd, clientEnd, clientEnd.Close),
		filterproto.DefaultClientOptions(),
	)
	if err != nil {
		panic(err)
	}

	rc, err := client.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "docs/readme.txt",
	}, strings.NewReader("hello filter"))
	if err != nil {
		panic(err)
	}
	converted, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		panic(err)
	}
	_ = client.Close()
	wg.Wait()

	fmt.Println(string(converted))
	// Output:
	// [clean:docs/readme.txt]HELLO FILTER
}
