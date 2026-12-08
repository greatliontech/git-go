package gitdate_test

import (
	"fmt"
	"time"

	"github.com/greatliontech/git-go/syntax/gitdate"
)

func ExampleParseDate() {
	now := time.Date(2024, time.May, 15, 0, 0, 0, 0, time.UTC)

	rec, err := gitdate.ParseDate("2024-05-01T12:30:00+02:00", now)
	if err != nil {
		panic(err)
	}
	cutoff, err := gitdate.ParseExpiryDate("2.weeks.ago", now)
	if err != nil {
		panic(err)
	}
	fmt.Println(rec.FormatGit())
	fmt.Println(cutoff.Kind, cutoff.Unix)
	// Output:
	// 1714559400 +0200
	// instant 1714521600
}
