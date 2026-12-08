package reflog

import (
	"context"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func init() {
	reference.RegisterValidatorCapabilities(buildValidatedStoreCapabilities)
	reference.RegisterUpdaterCapabilities(buildValidatedUpdaterCapabilities)
}

func buildValidatedUpdaterCapabilities(base, _ reference.Updater, v reference.Validator) []any {
	pr, hasPR := reference.UnwrapAs[PropertyReporter](base)
	lr, hasLR := reference.UnwrapAs[Reader](base)
	lc, hasLC := reference.UnwrapAs[Checker](base)
	ll, hasLL := reference.UnwrapAs[Lister](base)
	bu, hasBU := reference.UnwrapAs[BatchUpdater](base)
	la, hasLA := reference.UnwrapAs[Appender](base)
	ld, hasLD := reference.UnwrapAs[Deleter](base)
	lt, hasLT := reference.UnwrapAs[Transferrer](base)
	li, hasLI := reference.UnwrapAs[Importer](base)

	var caps []any
	if hasPR {
		caps = append(caps, validatedPropertyReporter{pr: pr})
	}
	if hasLR && hasLC && hasLL && hasBU && hasLA && hasLD && hasLT && hasLI {
		if refStore, ok := reference.UnwrapAs[reference.Store](base); ok {
			caps = append(caps, &validatedHistoryStore{
				validatedHistoryReader: validatedHistoryReader{
					validatedLogReader:  validatedLogReader{v: v, lr: lr},
					validatedLogChecker: validatedLogChecker{v: v, lc: lc},
					validatedLogLister:  validatedLogLister{v: v, ll: ll},
				},
				validatedBatchUpdater:   validatedBatchUpdater{base: refStore, wrapped: reference.WrapValidator(refStore, v), v: v, bu: bu},
				validatedLogAppender:    validatedLogAppender{v: v, la: la},
				validatedLogDeleter:     validatedLogDeleter{base: refStore, v: v, ld: ld},
				validatedLogTransferrer: validatedLogTransferrer{base: refStore, v: v, lt: lt},
				validatedLogImporter:    validatedLogImporter{v: v, li: li},
			})
			return caps
		}
	}
	if hasLR && hasLC && hasLL {
		caps = append(caps, &validatedHistoryReader{
			validatedLogReader:  validatedLogReader{v: v, lr: lr},
			validatedLogChecker: validatedLogChecker{v: v, lc: lc},
			validatedLogLister:  validatedLogLister{v: v, ll: ll},
		})
	} else {
		if hasLR {
			caps = append(caps, &validatedLogReader{v: v, lr: lr})
		}
		if hasLC {
			caps = append(caps, &validatedLogChecker{v: v, lc: lc})
		}
		if hasLL {
			caps = append(caps, &validatedLogLister{v: v, ll: ll})
		}
	}
	if hasBU {
		caps = append(caps, &validatedUpdaterBatchUpdater{base: base, bu: bu, v: v})
	}
	if hasLA {
		caps = append(caps, &validatedLogAppender{v: v, la: la})
	}
	if hasLI {
		caps = append(caps, &validatedLogImporter{v: v, li: li})
	}
	if hasLD {
		caps = append(caps, &validatedUpdaterDeleter{base: base, v: v, ld: ld})
	}
	if hasLT {
		caps = append(caps, &validatedUpdaterTransferrer{base: base, v: v, lt: lt})
	}
	return caps
}

func buildValidatedStoreCapabilities(base, wrapped reference.Store, v reference.Validator) []any {
	pr, hasPR := reference.UnwrapAs[PropertyReporter](base)
	lr, hasLR := reference.UnwrapAs[Reader](base)
	lc, hasLC := reference.UnwrapAs[Checker](base)
	ll, hasLL := reference.UnwrapAs[Lister](base)
	bu, hasBU := reference.UnwrapAs[BatchUpdater](base)
	la, hasLA := reference.UnwrapAs[Appender](base)
	ld, hasLD := reference.UnwrapAs[Deleter](base)
	lt, hasLT := reference.UnwrapAs[Transferrer](base)
	li, hasLI := reference.UnwrapAs[Importer](base)

	var caps []any
	if hasPR {
		caps = append(caps, validatedPropertyReporter{pr: pr})
	}
	if hasLR && hasLC && hasLL && hasBU && hasLA && hasLD && hasLT && hasLI {
		caps = append(caps, &validatedHistoryStore{
			validatedHistoryReader: validatedHistoryReader{
				validatedLogReader:  validatedLogReader{v: v, lr: lr},
				validatedLogChecker: validatedLogChecker{v: v, lc: lc},
				validatedLogLister:  validatedLogLister{v: v, ll: ll},
			},
			validatedBatchUpdater:   validatedBatchUpdater{base: base, wrapped: wrapped, v: v, bu: bu},
			validatedLogAppender:    validatedLogAppender{v: v, la: la},
			validatedLogDeleter:     validatedLogDeleter{base: base, v: v, ld: ld},
			validatedLogTransferrer: validatedLogTransferrer{base: base, v: v, lt: lt},
			validatedLogImporter:    validatedLogImporter{v: v, li: li},
		})
		return caps
	}
	if hasLR && hasLC && hasLL {
		caps = append(caps, &validatedHistoryReader{
			validatedLogReader:  validatedLogReader{v: v, lr: lr},
			validatedLogChecker: validatedLogChecker{v: v, lc: lc},
			validatedLogLister:  validatedLogLister{v: v, ll: ll},
		})
	} else {
		if hasLR {
			caps = append(caps, &validatedLogReader{v: v, lr: lr})
		}
		if hasLC {
			caps = append(caps, &validatedLogChecker{v: v, lc: lc})
		}
		if hasLL {
			caps = append(caps, &validatedLogLister{v: v, ll: ll})
		}
	}
	if hasBU {
		caps = append(caps, &validatedBatchUpdater{base: base, wrapped: wrapped, v: v, bu: bu})
	}
	if hasLA {
		caps = append(caps, &validatedLogAppender{v: v, la: la})
	}
	if hasLI {
		caps = append(caps, &validatedLogImporter{v: v, li: li})
	}
	if hasLD {
		caps = append(caps, &validatedLogDeleter{base: base, v: v, ld: ld})
	}
	if hasLT {
		caps = append(caps, &validatedLogTransferrer{base: base, v: v, lt: lt})
	}
	return caps
}

type validatedPropertyReporter struct {
	pr PropertyReporter
}

func (a validatedPropertyReporter) ReflogProperties() Properties {
	return a.pr.ReflogProperties()
}

type validatedUpdaterScanner struct {
	base reference.Scanner
	v    reference.Validator
}

func (s validatedUpdaterScanner) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return reference.EachValidated(ctx, s.base, s.v, prefix, fn)
}

type validatedUpdaterBatchUpdater struct {
	base reference.Updater
	bu   BatchUpdater
	v    reference.Validator
}

func (a *validatedUpdaterBatchUpdater) UpdateWithLog(ctx context.Context, batch Batch) (BatchResult, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in UpdateWithLog is misuse")
	}
	var rawReader reference.Reader
	if rd, ok := reference.UnwrapAs[reference.Reader](a.base); ok {
		rawReader = rd
	}
	var sc reference.Scanner
	if rawSc, ok := reference.UnwrapAs[reference.Scanner](a.base); ok {
		sc = validatedUpdaterScanner{base: rawSc, v: a.v}
	}
	return delegateValidatedBatchWithLog(ctx, a.bu, a.base, rawReader, sc, a.v, batch)
}

type validatedBatchUpdater struct {
	base    reference.Store
	wrapped reference.Store
	v       reference.Validator
	bu      BatchUpdater
}

func (a *validatedBatchUpdater) UpdateWithLog(ctx context.Context, batch Batch) (BatchResult, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in UpdateWithLog is misuse")
	}
	return delegateValidatedBatchWithLog(ctx, a.bu, a.base, a.base, a.wrapped, a.v, batch)
}

func delegateValidatedBatchWithLog(
	ctx context.Context,
	batchUpdater BatchUpdater,
	updater reference.Updater,
	rawReader reference.Reader,
	scanner reference.Scanner,
	v reference.Validator,
	logBatch Batch,
) (BatchResult, error) {
	var formatFallback object.Format
	if fm, ok := reference.UnwrapAs[reference.Formatter](batchUpdater); ok {
		formatFallback = fm.Format()
	}
	var reflogProps Properties
	if p, ok := PropertiesOf(updater); ok {
		reflogProps = p
	} else if p, ok := PropertiesOf(batchUpdater); ok {
		reflogProps = p
	}

	var (
		trackedSymref    reference.Name
		hasTracked       bool
		trackedTarget    reference.Name
		hasTrackedTarget bool
		lastLogRes       BatchResult
	)

	res, err := reference.DelegateValidatedBatch(
		ctx,
		updater,
		rawReader,
		scanner,
		v,
		ToRefBatch(logBatch),
		reference.ValidatedBatchHooks{
			FormatFallback: formatFallback,
			PreCancel: func(hookCtx context.Context) error {
				var tErr error
				trackedSymref, hasTracked, tErr = AdmitTrackedSymref(hookCtx, logBatch, reflogProps, v)
				return tErr
			},
			BeginAttempt: func(_ context.Context, chase func(sym reference.Name) (reference.Name, bool, error)) error {
				lastLogRes = BatchResult{}
				trackedTarget = reference.Name{}
				hasTrackedTarget = false
				if !hasTracked {
					return nil
				}
				var hErr error
				trackedTarget, hasTrackedTarget, hErr = chase(trackedSymref)
				return hErr
			},
			ValidateTier2: func(format object.Format) error {
				return CheckBatchLogEntries(format, reflogProps.MaxEntryBytes, logBatch.Updates, trackedSymref, hasTracked)
			},
			ValidateTier4: func(targetNames []reference.Name) error {
				return CheckBatchDuplicates(logBatch.Updates, targetNames, trackedSymref, hasTracked, trackedTarget, hasTrackedTarget)
			},
			Execute: func(execCtx context.Context, delegated reference.Batch, origIdx []int) (reference.BatchResult, error) {
				delegatedLog := logBatch
				delegatedLog.Callback = delegated.Callback
				if !hasTracked && !reflogProps.TrackedSymref.IsZero() {
					delegatedLog.TrackedSymref = opt.Of(reference.Name{})
				}
				if origIdx == nil {
					if len(delegated.Updates) > 0 {
						rewrittenLog := make([]BatchUpdate, len(delegated.Updates))
						for i, ru := range delegated.Updates {
							rewrittenLog[i] = BatchUpdate{
								Name:    ru.Name,
								Old:     ru.Old,
								New:     ru.New,
								NoDeref: ru.NoDeref,
								Log:     logBatch.Updates[i].Log,
							}
						}
						delegatedLog.Updates = rewrittenLog
					}
				} else {
					subLogUpdates := make([]BatchUpdate, len(origIdx))
					for subI, origI := range origIdx {
						ru := delegated.Updates[subI]
						subLogUpdates[subI] = BatchUpdate{
							Name:    ru.Name,
							Old:     ru.Old,
							New:     ru.New,
							NoDeref: ru.NoDeref,
							Log:     logBatch.Updates[origI].Log,
						}
					}
					delegatedLog.Updates = subLogUpdates
				}
				subLogRes, execErr := batchUpdater.UpdateWithLog(execCtx, delegatedLog)
				lastLogRes = subLogRes
				return reference.BatchResult{
					Profile:         subLogRes.Profile,
					Outcomes:        subLogRes.Outcomes,
					NotificationErr: subLogRes.NotificationErr,
				}, execErr
			},
		},
	)

	lastLogRes.Profile = res.Profile
	lastLogRes.Outcomes = res.Outcomes
	lastLogRes.NotificationErr = res.NotificationErr
	for i := range lastLogRes.Effects {
		if reference.IsNonReferenceMetadata(v, lastLogRes.Effects[i].Target.String()) {
			lastLogRes.Effects[i].NonReferenceMetadata = true
		}
	}
	return lastLogRes, err
}

type validatedLogReader struct {
	v  reference.Validator
	lr Reader
}

func (a *validatedLogReader) Validator() reference.Validator {
	return a.v
}

func (a *validatedLogReader) History(ctx context.Context, name reference.Name) ([]Entry, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in History is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, a.v); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	return a.lr.History(ctx, name)
}

type validatedLogChecker struct {
	v  reference.Validator
	lc Checker
}

func (a *validatedLogChecker) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in HasHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, a.v); err != nil {
		return false, err
	}
	if err := checkContext(ctx); err != nil {
		return false, err
	}
	return a.lc.HasHistory(ctx, name)
}

type validatedLogLister struct {
	v  reference.Validator
	ll Lister
}

func (a *validatedLogLister) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in HistoryNames is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	names, err := a.ll.HistoryNames(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]reference.Name, 0, len(names))
	for _, n := range names {
		included, vErr := IncludeInHistoryNames(ctx, n, a.v)
		if vErr != nil {
			return nil, vErr
		}
		if !included {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

type validatedHistoryReader struct {
	validatedLogReader
	validatedLogChecker
	validatedLogLister
}

type validatedLogAppender struct {
	v  reference.Validator
	la Appender
}

func (a *validatedLogAppender) AppendHistory(ctx context.Context, req AppendRequest) error {
	if ctx == nil {
		panic("reflog: nil context.Context in AppendHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, a.v); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	return a.la.AppendHistory(ctx, req)
}

type validatedLogImporter struct {
	v  reference.Validator
	li Importer
}

func (a *validatedLogImporter) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []Entry) error {
	if ctx == nil {
		panic("reflog: nil context.Context in ImportHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, a.v); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	return a.li.ImportHistory(ctx, name, oldestFirst)
}

type validatedLogDeleter struct {
	base reference.Store
	v    reference.Validator
	ld   Deleter
}

func (a *validatedLogDeleter) DeleteHistory(ctx context.Context, req DeleteRequest) (Result, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in DeleteHistory is misuse")
	}
	return DeleteHistoryValidated(ctx, a.base.Format(), a.base, a.ld, a.v, req)
}

type validatedLogTransferrer struct {
	base reference.Store
	v    reference.Validator
	lt   Transferrer
}

func (a *validatedLogTransferrer) TransferHistory(ctx context.Context, req TransferRequest) (Result, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in TransferHistory is misuse")
	}
	reflogProps, _ := PropertiesOf(a.base)
	return TransferHistoryValidated(ctx, a.base.Format(), a.base, reflogProps, a.lt.TransferHistory, a.v, req)
}

type validatedHistoryStore struct {
	validatedHistoryReader
	validatedBatchUpdater
	validatedLogAppender
	validatedLogDeleter
	validatedLogTransferrer
	validatedLogImporter
}

var _ Store = (*validatedHistoryStore)(nil)

type validatedUpdaterDeleter struct {
	base reference.Updater
	v    reference.Validator
	ld   Deleter
}

func (a *validatedUpdaterDeleter) DeleteHistory(ctx context.Context, req DeleteRequest) (Result, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in DeleteHistory is misuse")
	}
	if rd, ok := reference.UnwrapAs[reference.Reader](a.base); ok {
		var format object.Format
		if fm, hasFmt := reference.UnwrapAs[reference.Formatter](a.base); hasFmt {
			format = fm.Format()
		}
		return DeleteHistoryValidated(ctx, format, rd, a.ld, a.v, req)
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, a.v); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Name, req.ExpectedRef, a.v); err != nil {
		return Result{}, err
	}
	if err := checkContext(ctx); err != nil {
		return Result{}, err
	}
	return a.ld.DeleteHistory(ctx, req)
}

type validatedUpdaterTransferrer struct {
	base reference.Updater
	v    reference.Validator
	lt   Transferrer
}

func (a *validatedUpdaterTransferrer) TransferHistory(ctx context.Context, req TransferRequest) (Result, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in TransferHistory is misuse")
	}
	reflogProps, _ := PropertiesOf(a.base)
	if rd, ok := reference.UnwrapAs[reference.Reader](a.base); ok {
		var format object.Format
		if fm, hasFmt := reference.UnwrapAs[reference.Formatter](a.base); hasFmt {
			format = fm.Format()
		}
		return TransferHistoryValidated(ctx, format, rd, reflogProps, a.lt.TransferHistory, a.v, req)
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Source, a.v); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Destination, a.v); err != nil {
		return Result{}, err
	}
	if _, _, err := AdmitRetargetSymref(ctx, req, reflogProps, a.v); err != nil {
		return Result{}, err
	}
	if err := checkContext(ctx); err != nil {
		return Result{}, err
	}
	return a.lt.TransferHistory(ctx, req)
}
