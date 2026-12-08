package attr_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/rules/attr"
)

func BenchmarkRuleSetQueryAll500Paths(b *testing.B) {
	ctx := context.Background()
	set, err := attr.NewRuleSet(ctx, attr.Options{
		Tree: attr.BytesTreeSource(map[string]attr.ByteTreeEntry{
			".gitattributes": {
				Data: []byte(
					"[attr]generated binary -linguist-vendored\n" +
						"* text=auto\n" +
						"*.go text eol=lf diff=golang\n" +
						"*.pb.go generated\n" +
						"*.png binary\n",
				),
			},
			"pkg_03/.gitattributes": {
				Data: []byte("*.txt text eol=crlf\n"),
			},
		}),
		LocalSources: []attr.Source{
			attr.NewBytesSource(attr.SourceLocal, "info/attributes", []byte("pkg_01/**/special.go export-subst\n")),
		},
	})
	if err != nil {
		b.Fatal(err)
	}

	paths := make([]string, 500)
	for i := range paths {
		switch {
		case i%12 == 0:
			paths[i] = fmt.Sprintf("pkg_%02d/api/types_%03d.pb.go", i/50, i)
		case i%19 == 0:
			paths[i] = fmt.Sprintf("pkg_%02d/docs/note_%03d.txt", i/50, i)
		default:
			paths[i] = fmt.Sprintf("pkg_%02d/sub_%02d/file_%04d.go", i/50, (i/10)%5, i)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		for _, p := range paths {
			res, err := set.QueryAll(ctx, p, attr.SubjectFile)
			if err != nil || len(res.Answers) == 0 {
				b.Fatalf("QueryAll(%s): %v", p, err)
			}
		}
	}
}
