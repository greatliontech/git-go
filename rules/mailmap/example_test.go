package mailmap_test

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/mailmap"
	"github.com/greatliontech/git-go/worktree"
)

func ExampleAssembleCompatibility() {
	ctx := context.Background()
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		panic(err)
	}
	err = ws.WriteFile(ctx, ".mailmap", strings.NewReader(strings.Join([]string{
		"Jane Doe <jane@example.com> <jane@laptop.local>",
		"Repo Lead <lead@example.com> Old Lead <old@example.com>",
	}, "\n")+"\n"), worktree.WriteOptions{})
	if err != nil {
		panic(err)
	}

	m, err := mailmap.AssembleCompatibility(ctx, mailmap.CompatibilityOptions{
		Worktree: ws,
		File: mailmap.FileOpenerFunc(func(context.Context) (io.ReadCloser, bool, error) {
			return io.NopCloser(strings.NewReader("Generic Name <generic@example.com> <old@example.com>\n")), true, nil
		}),
	})
	if err != nil {
		panic(err)
	}

	for _, q := range []mailmap.Identity{
		{Name: "Jane D.", Email: "JANE@LAPTOP.LOCAL"},
		{Name: "old lead", Email: "OLD@EXAMPLE.COM"},
		{Name: "Anyone Else", Email: "old@example.com"},
	} {
		canon := m.MapIdentity(q.Name, q.Email)
		fmt.Printf("%s <%s>\n", canon.Name, canon.Email)
	}

	mappedObj := m.MapObjectIdentity(object.Identity{
		Name:  "Jane D.",
		Email: "jane@laptop.local",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 120},
	})
	fmt.Printf("%s <%s> %s\n", mappedObj.Name, mappedObj.Email, mappedObj.When.FormatGit())

	// Output:
	// Jane Doe <jane@example.com>
	// Repo Lead <lead@example.com>
	// Generic Name <generic@example.com>
	// Jane Doe <jane@example.com> 1700000000 +0200
}
