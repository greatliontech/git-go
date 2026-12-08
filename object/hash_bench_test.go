package object

import (
	"bytes"
	"context"
	"io"
	"testing"
)

type fragmentReader struct {
	r     *bytes.Reader
	limit int
}

func (f *fragmentReader) Read(p []byte) (int, error) {
	if len(p) > f.limit {
		p = p[:f.limit]
	}
	return f.r.Read(p)
}

//gofresh:pure
func BenchmarkObjectHash(b *testing.B) {
	ctx := context.Background()
	workloads := []struct {
		name     string
		size     int
		fragment int
	}{
		{name: "Empty", size: 0, fragment: 32 * 1024},
		{name: "64B", size: 64, fragment: 64},
		{name: "4KiB/Frag64B", size: 4 * 1024, fragment: 64},
		{name: "4KiB/Frag32KiB", size: 4 * 1024, fragment: 32 * 1024},
		{name: "1MiB/Frag64B", size: 1024 * 1024, fragment: 64},
		{name: "1MiB/Frag32KiB", size: 1024 * 1024, fragment: 32 * 1024},
	}

	for _, format := range []Format{SHA1, SHA256} {
		for _, wl := range workloads {
			data := make([]byte, wl.size)
			for i := range data {
				data[i] = byte(i*31 + 17)
			}
			want := referenceObjectID(format, KindBlob, data)
			reader := bytes.NewReader(data)
			frag := &fragmentReader{r: reader, limit: wl.fragment}

			b.Run(format.String()+"/"+wl.name, func(b *testing.B) {
				b.ReportAllocs()
				if wl.size > 0 {
					b.SetBytes(int64(wl.size))
				}
				for b.Loop() {
					reader.Reset(data)
					got, err := HashObject(ctx, format, KindBlob, int64(wl.size), io.Reader(frag))
					if err != nil || got != want {
						b.Fatalf("HashObject = (%v, %v), want %v", got, err, want)
					}
				}
			})
		}
	}
}
