package worktree_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/worktree"
)

func BenchmarkCheckoutSwitch500Files(b *testing.B) {
	ctx := context.Background()
	wt, _, _, mainRef, nextRef := buildBenchWorktreeFixture(b, 500)

	swMain := worktree.DefaultSwitchOptions()
	swMain.TargetBranch = mainRef
	swMain.Checkout.UseStatCache = false

	swNext := worktree.DefaultSwitchOptions()
	swNext.TargetBranch = nextRef
	swNext.Checkout.UseStatCache = false

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		opts := swNext
		if i%2 == 1 {
			opts = swMain
		}
		res, err := wt.Switch(ctx, opts)
		if err != nil {
			b.Fatalf("Switch: %v", err)
		}
		if len(res.Checkout.WrittenPaths) != 50 {
			b.Fatalf("Switch WrittenPaths=%d, want 50", len(res.Checkout.WrittenPaths))
		}
	}
}
