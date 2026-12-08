package varint_test

import (
	"bytes"
	"fmt"

	"github.com/greatliontech/git-go/lib/varint"
)

func ExampleEncode() {
	var stream []byte
	stream = varint.Append(stream, 127)
	stream = varint.Append(stream, 128)
	stream = append(stream, 'Z')

	r := bytes.NewReader(stream)
	v1, n1, err := varint.Read(r)
	if err != nil {
		panic(err)
	}
	v2, n2, err := varint.Read(r)
	if err != nil {
		panic(err)
	}
	next, _ := r.ReadByte()
	fmt.Printf("v1=%d (%dB) v2=%d (%dB) trailing=%c\n", v1, n1, v2, n2, next)
	// Output:
	// v1=127 (1B) v2=128 (2B) trailing=Z
}
