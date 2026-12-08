package repo_test

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/rules/filter"
)

func ExampleTranslateEOLConfig() {
	src, err := config.Parse([]byte("[core]\n\tautocrlf = input\n\teol = lf\n\tsafecrlf = true\n"), config.Origin{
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
	eolCfg, err := repo.TranslateEOLConfig(&view)
	if err != nil {
		panic(err)
	}
	opts := eolCfg.EOLOptionsFor(repo.SafetyContextWrite, filter.EOLLF, false)
	fmt.Printf("autocrlf=%s output=%s safety=%s\n", opts.AutoCRLF, opts.Output, opts.Safety)
	// Output:
	// autocrlf=input output=lf safety=reject
}
