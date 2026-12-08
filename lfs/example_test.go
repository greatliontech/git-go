package lfs_test

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lfs"
)

func ExampleEncodePointer() {
	pair, err := lfs.HashBytes([]byte("large media payload\n"))
	if err != nil {
		panic(err)
	}

	encoded, err := lfs.EncodePointer(pair.OID, pair.Size, nil)
	if err != nil {
		panic(err)
	}

	ptr, ok := lfs.RecognizePointer(encoded)
	if !ok {
		panic("expected valid LFS pointer")
	}
	fmt.Printf("canonical=%v size=%d\n%s\n", ptr.Canonical(), ptr.Size(), strings.TrimSpace(string(encoded)))
	// Output:
	// canonical=true size=20
	// version https://git-lfs.github.com/spec/v1
	// oid sha256:dd128782e77dd4fa502b97322d61eda5b757b21eec21932fafe398beded30538
	// size 20
}
