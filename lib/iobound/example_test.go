package iobound_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/iobound"
)

func ExampleNewContextReader() {
	ctx := context.Background()
	r := iobound.NewContextReader(ctx, strings.NewReader("bounded read"), 50*time.Millisecond, iobound.DefaultReaderOptions())
	defer r.Close()

	out, err := io.ReadAll(r)
	fmt.Printf("%s (err=%v)\n", out, err)
	// Output:
	// bounded read (err=<nil>)
}

func ExampleNewContextWriter() {
	ctx := context.Background()
	var buf bytes.Buffer
	w := iobound.NewContextWriter(ctx, &buf, 50*time.Millisecond, iobound.DefaultWriterOptions())
	defer w.Close()

	_, err := io.WriteString(w, "bounded write")
	fmt.Printf("%s (err=%v)\n", buf.String(), err)
	// Output:
	// bounded write (err=<nil>)
}
