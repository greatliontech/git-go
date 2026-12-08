package submodule_test

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/submodule"
)

func ExampleParseDeclarations() {
	raw := []byte(`[submodule "core-lib"]
	path = deps/core-lib
	url = ../core-lib.git
	branch = main
`)
	set, err := submodule.ParseDeclarations(raw, submodule.DefaultParseOptions())
	if err != nil {
		panic(err)
	}
	decl, _ := set.ByPath("deps/core-lib")
	fmt.Println(decl.Name, decl.URL, decl.Branch, decl.Safe())
	// Output:
	// core-lib ../core-lib.git main true
}

func ExampleResolveRelativeURL() {
	upPath, err := submodule.UpPath("deps/core-lib")
	if err != nil {
		panic(err)
	}
	resolved, err := submodule.ResolveRelativeURL("../upstream/super.git", "../core-lib.git", upPath)
	if err != nil {
		panic(err)
	}
	fmt.Println(resolved)
	// Output:
	// ../../../upstream/core-lib.git
}

func ExampleSelectDefaultGitDir() {
	leaf, mapping, err := submodule.SelectDefaultGitDir("hippo/hooks", object.SHA1, submodule.CandidateState{
		ExistingMappings:    map[string]string{"hippo": ".git/modules/hippo"},
		ExistingModuleRepos: []string{"hippo"},
	}, nil)
	if err != nil {
		panic(err)
	}
	fmt.Println(leaf, mapping)
	// Output:
	// hippo%2fhooks .git/modules/hippo%2fhooks
}

func ExampleFormatAbsorbedLinks() {
	gitfile, coreWorktree, err := submodule.FormatAbsorbedLinks(
		"/work/super",
		"deps/sub",
		"/work/super/.git/modules/deps%2fsub",
	)
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s%s\n", string(gitfile), coreWorktree)
	// Output:
	// gitdir: ../../.git/modules/deps%2fsub
	// ../../../deps/sub
}
