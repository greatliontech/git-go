package transport_test

import (
	"bytes"
	"context"
	"fmt"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
)

func ExampleParseAddressWithSyntax() {
	addr, err := transport.ParseAddressWithSyntax("[git@example.com:2222]:team/repo.git", transport.PathSyntaxPOSIX)
	if err != nil {
		panic(err)
	}
	fmt.Printf("kind=%s user=%s host=%s port=%d path=%s\n", addr.Kind(), addr.User(), addr.Host(), addr.Port(), addr.Path())
	// Output:
	// kind=ssh user=git host=example.com port=2222 path=team/repo.git
}

func ExampleWriteV2Advertisement() {
	ctx := context.Background()
	limits := transport.DefaultWireLimits()
	var buf bytes.Buffer

	w, err := transport.NewProtocolWriter(&buf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "advertisement", limits)
	if err != nil {
		panic(err)
	}
	err = transport.WriteV2Advertisement(ctx, w, transport.V2Advertisement{
		Service: transport.ServiceUploadPack,
		Format:  object.SHA1,
		Capabilities: transport.NewCapabilityList(
			transport.Capability{Name: "ls-refs", Value: "unborn", HasValue: true},
			transport.Capability{Name: "fetch", Value: "shallow filter", HasValue: true},
		),
	}, limits)
	if err != nil {
		panic(err)
	}

	r, err := transport.NewProtocolReader(&buf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "advertisement", limits)
	if err != nil {
		panic(err)
	}
	adv, err := transport.ReadV2Advertisement(ctx, r, transport.ServiceUploadPack, object.SHA1, limits)
	if err != nil {
		panic(err)
	}
	fmt.Printf("format=%s ls-refs=%v fetch=%v\n", adv.Format, adv.Capabilities.Has("ls-refs"), adv.Capabilities.Has("fetch"))
	// Output:
	// format=sha1 ls-refs=true fetch=true
}
