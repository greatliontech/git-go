package remote_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/remote"
)

func ExampleTranslateRemotes() {
	raw := []byte(`[url "https://git.example.com/"]
	insteadOf = gh:
[remote "origin"]
	url = gh:team/repo.git
	fetch = +refs/heads/*:refs/remotes/origin/*
`)
	src, err := config.Parse(raw, config.Origin{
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

	remotes, err := remote.TranslateRemotes(context.Background(), &view, remote.DefaultResolveOptions())
	if err != nil {
		panic(err)
	}
	fetchURL, _ := remotes[0].EffectiveFetchURL()
	fmt.Println(remotes[0].Name, fetchURL.Effective, len(remotes[0].FetchSpecs))
	// Output:
	// origin https://git.example.com/team/repo.git 1
}
