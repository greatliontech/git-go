package ewah_test

import (
	"fmt"

	"github.com/greatliontech/git-go/lib/ewah"
)

func ExampleBitmap() {
	bm, err := ewah.FromPositions(0, 3, 64, 128)
	if err != nil {
		panic(err)
	}
	wire := bm.Encode()
	decoded, _, err := ewah.Decode(wire)
	if err != nil {
		panic(err)
	}
	fmt.Println(decoded.Positions())
	// Output: [0 3 64 128]
}
