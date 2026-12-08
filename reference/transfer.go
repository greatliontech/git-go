package reference

import (
	"context"
	"errors"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
)

// TransferOptions configures pure reference [Rename] and [Copy] operations.
type TransferOptions struct {
	OldSource      Expectation
	OldDestination Expectation
	RetargetSymref Name                   // optional symbolic reference retargeted to dst on Rename when it points to src
	LockTimeout    opt.Val[time.Duration] // optional per-call writer lock wait bound; opt.Of(0) forces immediate non-blocking attempt
	Callback       TransactionHook
}

// DefaultTransferOptions returns standard [TransferOptions].
func DefaultTransferOptions() TransferOptions {
	return TransferOptions{}
}

// Rename atomically or stepwise moves src to dst using [Updater.Update],
// optionally retargeting opts.RetargetSymref when it points to src.
func Rename(ctx context.Context, s Store, src, dst Name, opts TransferOptions) (BatchResult, error) {
	return transferRef(ctx, s, src, dst, false, opts)
}

// Copy copies src to dst using [Updater.Update] while verifying that src
// remains unchanged.
func Copy(ctx context.Context, s Store, src, dst Name, opts TransferOptions) (BatchResult, error) {
	return transferRef(ctx, s, src, dst, true, opts)
}

func transferRef(ctx context.Context, s Store, src, dst Name, isCopy bool, opts TransferOptions) (BatchResult, error) {
	if ctx == nil {
		panic("reference: nil context.Context in Rename/Copy is misuse")
	}
	if s == nil {
		panic("reference: nil Store in Rename/Copy is misuse")
	}
	v := ValidatorOf(s)
	if err := ValidateName(ctx, ValidateOpUpdateOperand, src, v); err != nil {
		return BatchResult{}, err
	}
	if err := ValidateName(ctx, ValidateOpUpdateOperand, dst, v); err != nil {
		return BatchResult{}, err
	}
	if err := ValidateExpectationSyntax(ctx, src, opts.OldSource, v); err != nil {
		return BatchResult{}, err
	}
	if err := ValidateExpectationSyntax(ctx, dst, opts.OldDestination, v); err != nil {
		return BatchResult{}, err
	}
	var retargetSym Name
	hasRetarget := !isCopy && !opts.RetargetSymref.IsZero()
	if hasRetarget {
		retargetSym = opts.RetargetSymref
		if err := ValidateName(ctx, ValidateOpUpdateOperand, retargetSym, v); err != nil {
			return BatchResult{}, err
		}
	}
	if err := checkContext(ctx); err != nil {
		return BatchResult{}, err
	}
	if err := ValidateExpectationDirectID(s.Format(), src, opts.OldSource); err != nil {
		return BatchResult{}, err
	}
	if err := ValidateExpectationDirectID(s.Format(), dst, opts.OldDestination); err != nil {
		return BatchResult{}, err
	}

	srcVal, err := s.Lookup(ctx, src)
	if err != nil {
		if errors.Is(err, ErrNotExist) && opts.OldSource.Kind() == ExpectAbsent {
			return BatchResult{}, &NotExistError{Name: src}
		}
		return BatchResult{}, err
	}
	snapSrc := SnapshotEntry{Value: srcVal}
	if err := CheckExpectation(src, opts.OldSource, snapSrc, true, s.Format(), nil, 0); err != nil {
		return BatchResult{}, err
	}

	var srcExpect Expectation
	if srcVal.IsDirect() {
		srcExpect = ExpectID(srcVal.TargetID())
	} else {
		srcExpect = ExpectTarget(srcVal.Target())
	}
	srcNew := Delete()
	if isCopy {
		srcNew = Unchanged()
	}
	updates := []Update{
		{
			Name:    src,
			Old:     srcExpect,
			New:     srcNew,
			NoDeref: true,
		},
		{
			Name:    dst,
			Old:     opts.OldDestination,
			New:     SetValue(srcVal),
			NoDeref: true,
		},
	}
	if hasRetarget && retargetSym != src && retargetSym != dst {
		if symVal, symErr := s.Lookup(ctx, retargetSym); symErr == nil && symVal.IsSymbolic() && symVal.Target() == src {
			updates = append(updates, Update{
				Name:    retargetSym,
				Old:     ExpectTarget(src),
				New:     SetSymbolic(dst),
				NoDeref: true,
			})
		}
	}
	return s.Update(ctx, Batch{
		Updates:     updates,
		LockTimeout: opts.LockTimeout,
		Callback:    opts.Callback,
	})
}

// ValidateMigrateEndpoints checks that src and dst are non-nil, do not refer
// to the same underlying store, and agree on a valid object hash format.
func ValidateMigrateEndpoints(src, dst Store) error {
	if src == nil || dst == nil {
		return &MigrationRefusedError{Reason: "source and destination stores must be non-nil"}
	}
	if SameUnderlyingStore(src, dst) {
		return &MigrationRefusedError{Reason: "source and destination stores are identical"}
	}
	if !src.Format().Valid() || src.Format() != dst.Format() {
		return &MigrationRefusedError{Reason: "source and destination hash formats differ"}
	}
	return nil
}

// Migrate copies all references (preserving symbolic targets and peeled IDs) in
// one initial batch from src to dst.
func Migrate(ctx context.Context, src, dst Store) error {
	if ctx == nil {
		panic("reference: nil context.Context in Migrate is misuse")
	}
	if err := ValidateMigrateEndpoints(src, dst); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}

	var updates []Update
	visit := func(ref Ref) error {
		if ref.Broken {
			return &CorruptError{Location: ref.Name, Detail: ref.BrokenDetail}
		}
		name := ref.ValidName
		if name.IsZero() {
			var nErr error
			name, nErr = NewName(ref.Name)
			if nErr != nil {
				return &CorruptError{Location: ref.Name, Detail: nErr.Error()}
			}
		}
		updates = append(updates, Update{
			Name:    name,
			Old:     ExpectNoRef(),
			New:     SetValue(ref.Value),
			NoDeref: true,
		})
		return nil
	}
	var err error
	if ps, ok := UnwrapAs[PeeledScanner](src); ok {
		err = ps.EachPeeled(ctx, "", visit)
	} else {
		err = src.Each(ctx, "", visit)
	}
	if err != nil {
		return err
	}
	if len(updates) > 0 {
		if _, err := dst.Update(ctx, Batch{
			Updates:            updates,
			SuppressCommitNote: true,
			SkipObjectCheck:    true,
		}); err != nil {
			return err
		}
	}
	return nil
}
