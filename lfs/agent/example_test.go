package agent_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lfs/agent"
)

type exampleAgentHandler struct{}

func (exampleAgentHandler) Init(_ context.Context, _ agent.InitRequest) *agent.WireError {
	return nil
}

func (exampleAgentHandler) Transfer(_ context.Context, req agent.ItemRequest, report agent.ProgressReporter) (agent.ServerItemResult, error) {
	if err := report(req.Size, req.Size); err != nil {
		return agent.ServerItemResult{}, err
	}
	return agent.ServerItemResult{DownloadPath: "/staged/" + req.OID[:8]}, nil
}

func ExampleServe() {
	const oid = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	initLine, err := agent.FormatInitLine(agent.InitRequest{
		Operation:           agent.OperationDownload,
		Remote:              "origin",
		Concurrent:          true,
		ConcurrentTransfers: 2,
	}, false)
	if err != nil {
		panic(err)
	}
	itemLine, err := agent.FormatItemRequestLine(agent.ItemRequest{
		Event: agent.OperationDownload,
		OID:   oid,
		Size:  64,
	})
	if err != nil {
		panic(err)
	}

	var in bytes.Buffer
	in.Write(initLine)
	in.Write(itemLine)
	in.Write(agent.FormatTerminateLine())

	var out bytes.Buffer
	if err := agent.Serve(context.Background(), &in, &out, exampleAgentHandler{}, agent.DefaultServeOptions()); err != nil {
		panic(err)
	}
	fmt.Println(strings.TrimSpace(out.String()))
	// Output:
	// {}
	// {"event":"progress","oid":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","bytesSoFar":64,"bytesSinceLast":64}
	// {"event":"complete","oid":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","path":"/staged/01234567"}
}
