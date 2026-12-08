package reffiles_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/stores/reference/files"
)

func TestPackRefsMeasurePackRefsAndConcurrentEach(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repoRoot := t.TempDir()
	opts := reffiles.DefaultOptions()
	opts.ExcludePackedNames = isWorktreePrivateName
	s, err := reffiles.Open(ctx, repoRoot, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}

	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	c3 := oid(t, object.SHA1, '3')
	peeled := oid(t, object.SHA1, '4')

	head := reference.MustNewName("HEAD")
	main := reference.MustNewName("refs/heads/main")
	dev := reference.MustNewName("refs/heads/dev")
	tagV1 := reference.MustNewName("refs/tags/v1")
	bisect := reference.MustNewName("refs/bisect/bad")

	if err := reference.Apply(ctx, s,
		reference.Update{Name: head, New: reference.SetSymbolic(main), NoDeref: true},
		reference.Update{Name: main, New: reference.SetDirect(c1)},
		reference.Update{Name: dev, New: reference.SetDirect(c2)},
		reference.Update{Name: tagV1, New: reference.SetDirect(c3)},
		reference.Update{Name: bisect, New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatal(err)
	}

	// MeasurePackRefs counts only valid loose direct shared references whose target exists in Objects,
	// excluding HEAD and private refs/bisect/*, and applying Include/Exclude filters (REQ-reference-files-pack-measure, REQ-reference-files-pack-auto).
	tagsPat := pattern.Func(func(s string) bool { return strings.HasPrefix(s, "refs/tags/") })
	mAll, err := s.MeasurePackRefs(ctx, reffiles.MeasurePackOptions{
		Objects: setObjectChecker{c1: true, c2: false, c3: true},
	})
	if err != nil || mAll.PackedBytes != 0 || mAll.Threshold != 16 || mAll.EligibleLoose != 2 || mAll.AutoDue {
		t.Fatalf("MeasurePackRefs = (%+v, %v), want PackedBytes=0 Threshold=16 EligibleLoose=2 (main+tagV1) AutoDue=false", mAll, err)
	}
	mFiltered, err := s.MeasurePackRefs(ctx, reffiles.MeasurePackOptions{
		Include: []pattern.Matcher{tagsPat},
		Objects: setObjectChecker{c1: true, c2: true, c3: true},
	})
	if err != nil || mFiltered.EligibleLoose != 1 {
		t.Fatalf("MeasurePackRefs(tags/*) = (%+v, %v), want EligibleLoose=1", mFiltered, err)
	}
	mCustom, err := s.MeasurePackRefs(ctx, reffiles.MeasurePackOptions{
		Objects: setObjectChecker{c1: true, c2: false, c3: true},
		AutoPolicy: files.AutoPackPolicyFunc(func(int64) int {
			return 2
		}),
	})
	if err != nil || mCustom.Threshold != 2 || !mCustom.AutoDue {
		t.Fatalf("MeasurePackRefs(custom policy=2) = (%+v, %v), want Threshold=2 AutoDue=true", mCustom, err)
	}
	mClamped, err := s.MeasurePackRefs(ctx, reffiles.MeasurePackOptions{
		Objects:    setObjectChecker{},
		AutoPolicy: files.AutoPackPolicyFunc(func(int64) int { return 0 }),
	})
	if err != nil || mClamped.Threshold != 1 || mClamped.AutoDue {
		t.Fatalf("MeasurePackRefs(clamped policy=0 on 0 loose) = (%+v, %v), want Threshold=1 AutoDue=false", mClamped, err)
	}
	if got := files.DefaultAutoPackPolicy().AutoPackThreshold(64 * 1024); got != 40 {
		t.Fatalf("DefaultAutoPackPolicy().AutoPackThreshold(64KiB) = %d, want 40", got)
	}

	// PackRefs with Prune=true and Peel callback while concurrent Scanner.Each runs continuously:
	// REQ-reference-files-list-maintenance guarantees no continuously present reference is ever omitted!
	stopScan := make(chan struct{})
	var scanWG sync.WaitGroup
	scanWG.Add(1)
	go func() {
		defer scanWG.Done()
		for {
			select {
			case <-stopScan:
				return
			default:
			}
			seen := make(map[string]bool)
			if sErr := s.Each(ctx, "", func(r reference.Ref) error {
				seen[r.Name] = true
				return nil
			}); sErr != nil {
				t.Errorf("concurrent Each failed: %v", sErr)
				return
			}
			for _, mustHave := range []string{"HEAD", "refs/heads/main", "refs/heads/dev", "refs/tags/v1", "refs/bisect/bad"} {
				if !seen[mustHave] {
					t.Errorf("concurrent Each omitted %q during PackRefs!", mustHave)
					return
				}
			}
		}
	}()

	pRes, err := s.PackRefs(ctx, reffiles.PackOptions{
		Exclude: []pattern.Matcher{pattern.Func(func(s string) bool { return s == "refs/heads/dev" })},
		Prune:   true,
		Peel: reffiles.PeelerFunc(func(_ context.Context, id object.ID) (object.ID, bool, error) {
			if id == c3 {
				return peeled, true, nil
			}
			return object.ID{}, false, nil
		}),
	})
	close(stopScan)
	scanWG.Wait()
	if err != nil {
		t.Fatalf("PackRefs: %v", err)
	}
	if !pRes.PackedReplaced || pRes.PackedRecords != 2 || len(pRes.RemovedLoose) != 2 {
		t.Fatalf("unexpected PackRefs result: %+v", pRes)
	}
	// Verify refs/heads/dev and private refs/bisect/bad remained loose, while main and v1 were pruned!
	if _, err := os.Stat(filepath.Join(repoRoot, "refs", "heads", "main")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected refs/heads/main loose file pruned, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "refs", "heads", "dev")); err != nil {
		t.Fatalf("excluded refs/heads/dev should remain loose: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "refs", "bisect", "bad")); err != nil {
		t.Fatalf("private refs/bisect/bad should remain loose: %v", err)
	}
}
