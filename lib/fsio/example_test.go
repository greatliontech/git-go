package fsio_test

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go/lib/fsio"
)

func ExampleReadRegular() {
	root, err := os.MkdirTemp("", "fsio-example-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(root)

	sub := filepath.Join(root, "objects", "info")
	if err := fsio.EnsureDir(sub, fsio.SharedPerm{Kind: fsio.SharedPermUmask}); err != nil {
		panic(err)
	}
	filePath := filepath.Join(sub, "packs")
	if err := os.WriteFile(filePath, []byte("P pack-demo.pack\n"), 0o644); err != nil {
		panic(err)
	}
	_, data, err := fsio.ReadRegular(filePath)
	if err != nil {
		panic(err)
	}
	fmt.Print(string(data))
	fmt.Println(fsio.IsStrictDescendant(filePath, root))
	fmt.Printf("%#o\n", fsio.CalcSharedPerm(fsio.SharedPerm{Kind: fsio.SharedPermGroup}, 0o644, false))
	// Output:
	// P pack-demo.pack
	// true
	// 0664
}
