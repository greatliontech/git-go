package check_test

import (
	"fmt"

	"github.com/greatliontech/git-go/lib/check"
)

func ExampleResolve() {
	cat := check.MustCatalog(map[check.ID]check.Severity{
		"badTimezone":  check.SeverityWarning,
		"missingSpace": check.SeverityError,
		"zeroPadded":   check.SeverityWarning,
	})
	resolved, err := check.Resolve(cat, check.Policy{
		Strict: true,
		Overrides: map[check.ID]check.Severity{
			"zeroPadded": check.SeverityIgnore,
		},
	}, nil)
	if err != nil {
		panic(err)
	}
	for _, id := range cat.IDs() {
		def, eff := resolved.EffectiveSeverity(id)
		fmt.Printf("%s: default=%s effective=%s\n", id, def, eff)
	}
	// Output:
	// badTimezone: default=warning effective=error
	// missingSpace: default=error effective=error
	// zeroPadded: default=warning effective=ignore
}
