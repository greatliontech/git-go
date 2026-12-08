package zlibstream_test

import (
	"bytes"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/lib/zlibstream"
)

func ExampleInflateExact() {
	payload := []byte("blob 5\x00hello")
	compressed, err := zlibstream.Deflate(payload, zlibstream.DefaultCompression)
	if err != nil {
		panic(err)
	}
	framed := append(compressed, []byte("NEXT-ENTRY")...)
	r := bytes.NewReader(framed)

	got, _, err := zlibstream.InflateExact(r, uint64(len(payload)), false)
	if err != nil {
		panic(err)
	}
	rest, _ := io.ReadAll(r)
	fmt.Printf("equal=%v remaining=%s\n", bytes.Equal(got, payload), rest)
	// Output:
	// equal=true remaining=NEXT-ENTRY
}
