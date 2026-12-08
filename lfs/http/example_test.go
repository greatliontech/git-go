package http_test

import (
	"fmt"

	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
)

func ExampleEncodeBatchRequest() {
	endpoint, err := lfshttp.DeriveDefaultLFSEndpoint("https://git.example/team/repo")
	if err != nil {
		panic(err)
	}
	pair, err := lfs.HashBytes([]byte("asset bytes\n"))
	if err != nil {
		panic(err)
	}

	raw, err := lfshttp.EncodeBatchRequest(lfshttp.BatchRequest{
		Operation: lfs.TransferDownload,
		Objects:   []lfs.PayloadPair{pair},
		Transfers: []string{"basic"},
		RefName:   "refs/heads/main",
	})
	if err != nil {
		panic(err)
	}
	parsed, err := lfshttp.DecodeBatchRequest(raw)
	if err != nil {
		panic(err)
	}
	fmt.Printf("endpoint=%s op=%s objects=%d size=%d ref=%s algo=%s\n",
		endpoint,
		parsed.Operation,
		len(parsed.RawObjects),
		parsed.RawObjects[0].Size,
		parsed.RefName,
		parsed.HashAlgo,
	)
	// Output:
	// endpoint=https://git.example/team/repo.git/info/lfs op=download objects=1 size=12 ref=refs/heads/main algo=sha256
}
