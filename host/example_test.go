package host_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
)

func ExampleNewEnvironment() {
	env := host.NewEnvironment(host.EnvironmentOptions{
		Env:      map[string]string{"GIT_AUTHOR_NAME": "Ada Lovelace"},
		HomeDir:  opt.Of("/home/ada"),
		Hostname: "build-01",
		PID:      1234,
	})
	home, hasHome := env.HomeDir()
	fmt.Println(env.Getenv("GIT_AUTHOR_NAME"), hasHome, home, env.Hostname(), env.PID())
	// Output:
	// Ada Lovelace true /home/ada build-01 1234
}

func ExampleAllowProgramRoles() {
	ctx := context.Background()
	auth := host.AllowProgramRoles(host.RoleFilter)

	filterOK, _ := auth.AuthorizeProgram(ctx, host.ProgramRequest{Program: "git-lfs", Role: host.RoleFilter})
	hookOK, _ := auth.AuthorizeProgram(ctx, host.ProgramRequest{Program: "pre-commit", Role: host.RoleHook})
	fmt.Println(filterOK, hookOK)
	// Output:
	// true false
}
