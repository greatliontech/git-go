package stores_test

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/stores"
)

func ExampleTranslateConfigEditOptions() {
	src, err := config.Parse([]byte("[core]\n\tconfigLockTimeout = 2500\n\tlockfilePid = true\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  ".git/config",
	})
	if err != nil {
		panic(err)
	}
	view, err := config.NewView(src)
	if err != nil {
		panic(err)
	}

	opts, err := stores.TranslateConfigEditOptions(&view, 4242)
	if err != nil {
		panic(err)
	}
	fmt.Println(opts.WaitBound, opts.LockfilePID, opts.PID)
	// Output:
	// 2.5s true 4242
}
