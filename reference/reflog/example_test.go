package reflog_test

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

func ExampleFormatLog() {
	firstID, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	secondID, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	mainRef := reference.MustNewName("refs/heads/main")
	who := object.Identity{
		Name:  "Ada",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}

	raw, err := reflog.FormatLog(object.SHA1, mainRef, []reflog.Entry{
		{OldID: reference.NullID(object.SHA1), NewID: firstID, Committer: who, Message: "commit (initial): init"},
		{OldID: firstID, NewID: secondID, Committer: who, Message: "commit: second"},
	})
	if err != nil {
		panic(err)
	}

	newestFirst, err := reflog.ParseLog(object.SHA1, mainRef.String(), raw)
	if err != nil {
		panic(err)
	}
	fmt.Printf("entries=%d newest=%q oldest=%q\n",
		len(newestFirst), newestFirst[0].Message, newestFirst[1].Message)
	// Output:
	// entries=2 newest="commit: second" oldest="commit (initial): init"
}
