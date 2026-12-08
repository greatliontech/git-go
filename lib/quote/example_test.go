package quote_test

import (
	"fmt"

	"github.com/greatliontech/git-go/lib/quote"
)

func ExampleCStyle() {
	quoted := quote.CStyle("dir/tab\there.txt", true)
	unquoted, _, err := quote.UnquoteCStyle(quoted)
	if err != nil {
		panic(err)
	}
	fmt.Println(quoted)
	fmt.Println(unquoted == "dir/tab\there.txt")
	fmt.Println(quote.SQQuoteArgvPretty([]string{"git", "commit", "-m", "it's ready!"}))
	fmt.Println(quote.BasicRegexQuote("^a.b*$"))
	// Output:
	// "dir/tab\there.txt"
	// true
	// git commit -m 'it'\''s ready'\!''
	// \^a\.b\*\$
}
