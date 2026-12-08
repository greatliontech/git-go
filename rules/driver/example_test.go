package driver_test

import (
	"fmt"

	"github.com/greatliontech/git-go/rules/driver"
)

func ExampleBuiltin() {
	spec, ok := driver.Builtin("golang")
	fmt.Printf("ok=%v name=%s icase=%v\n", ok, spec.Name, spec.Funcname.CaseInsensitive)
	// Output:
	// ok=true name=golang icase=false
}
