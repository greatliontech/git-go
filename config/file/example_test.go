package file_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/object"
)

func ExampleLoadBlobSource() {
	src, err := file.LoadBlobSource(
		context.Background(),
		config.ScopeLocal,
		"HEAD:.gitmodules",
		func(_ context.Context, revExpr string) (object.Kind, []byte, error) {
			return object.KindBlob, []byte("[submodule \"lib\"]\n\tpath = deps/lib\n\turl = ../lib.git\n"), nil
		},
	)
	if err != nil {
		panic(err)
	}

	fmt.Println(src.Origin.Kind, src.Origin.Name, len(src.Entries), src.Entries[0].Key, src.Entries[0].Value)
	// Output:
	// blob HEAD:.gitmodules 2 submodule.lib.path deps/lib
}
