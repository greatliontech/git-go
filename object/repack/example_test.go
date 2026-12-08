package repack_test

import (
	"fmt"
	"time"

	"github.com/greatliontech/git-go/object/repack"
)

func ExampleSelectGeometricSplit() {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	candidates := []repack.PackCandidate{
		{Stem: "pack-big", ObjectCount: 100, ModTime: t0},
		{Stem: "pack-mid", ObjectCount: 12, ModTime: t0.Add(time.Minute)},
		{Stem: "pack-small", ObjectCount: 10, ModTime: t0.Add(2 * time.Minute)},
		{Stem: "pack-pinned", ObjectCount: 5, ModTime: t0.Add(3 * time.Minute), Keep: true},
	}

	stems, err := repack.SelectGeometricSplit(candidates, 2)
	if err != nil {
		panic(err)
	}
	fmt.Printf("mode=%s selected=%v\n", repack.RewriteGeometric, stems)
	// Output:
	// mode=geometric selected=[pack-small pack-mid]
}
