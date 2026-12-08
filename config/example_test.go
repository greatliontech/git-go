package config_test

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
)

func ExampleNewView() {
	globalSrc, err := config.NewValueSource(
		config.ScopeGlobal,
		"~/.gitconfig",
		config.Entry{Key: config.MustNewKey("user", "", "name"), Value: "Alice"},
		config.Entry{Key: config.MustNewKey("core", "", "fileMode"), Value: "true"},
	)
	if err != nil {
		panic(err)
	}
	localSrc, err := config.NewValueSource(
		config.ScopeLocal,
		".git/config",
		config.Entry{Key: config.MustNewKey("user", "", "name"), Value: "Alice Local"},
	)
	if err != nil {
		panic(err)
	}

	view, err := config.NewView(localSrc, globalSrc)
	if err != nil {
		panic(err)
	}

	nameEntry, ok, _, err := view.Get(config.MustNewKey("user", "", "name"), config.SelectAllValues())
	if err != nil {
		panic(err)
	}
	fmt.Println(ok, nameEntry.Origin.Scope, nameEntry.Value)
	// Output: true local Alice Local
}
