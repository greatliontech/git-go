package urlpolicy_test

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/transport/urlpolicy"
)

func ExampleCheck() {
	policy := urlpolicy.PolicyFunc(func(_ context.Context, req urlpolicy.URLCheckRequest) error {
		if strings.HasPrefix(req.Target, "https://trusted.example/") {
			return nil
		}
		return errors.New("untrusted destination host")
	})

	req := urlpolicy.URLCheckRequest{
		Target: "https://user:secret@untrusted.example/repo.git?token=abc#frag",
		Origin: urlpolicy.Origin{
			Kind:   urlpolicy.OriginAlternates,
			Source: "objects/info/http-alternates",
		},
	}

	err := urlpolicy.Check(context.Background(), policy, req)
	fmt.Println(errors.Is(err, urlpolicy.ErrURLRefused))
	fmt.Println(err)
	// Output:
	// true
	// url refused "https://untrusted.example/repo.git?token=REDACTED" (origin: alternates from objects/info/http-alternates): untrusted destination host
}
