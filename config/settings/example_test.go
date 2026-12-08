package settings_test

import (
	"fmt"

	"github.com/greatliontech/git-go/config/settings"
)

func ExampleParseAutoRebasePolicy() {
	rebasePol, ok := settings.ParseAutoRebasePolicy("remote", false)
	pushMode, pushOK := settings.ParsePushDefaultMode("upstream")

	fmt.Println(ok, rebasePol, rebasePol.ShouldSetupRebase(false), rebasePol.ShouldSetupRebase(true))
	fmt.Println(pushOK, pushMode)
	// Output:
	// true remote false true
	// true upstream
}
