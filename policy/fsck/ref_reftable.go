package fsck

import (
	"context"
	"errors"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
)

// VerifyReftable verifies a single reftable basename and open
// [reftable.TableReader] under resolved and opts.
func VerifyReftable(
	ctx context.Context,
	tablePath string,
	tr *reftable.TableReader,
	resolved check.ResolvedPolicy,
	opts RefVerifyOptions,
) (RefVerifyReport, error) {
	if ctx == nil {
		panic("fsck: nil context.Context in VerifyReftable is misuse")
	}
	if tr == nil {
		return RefVerifyReport{Unexamined: []string{tablePath}},
			&reference.StorageFailureError{Path: tablePath, Op: "verify table", Err: errors.New("nil TableReader")}
	}
	return VerifyReftableStack(ctx, tr.Format(), []reftable.StackTable{{Name: tablePath, Reader: tr}}, resolved, "", nil, opts)
}

// VerifyReftableStack verifies a reftable stack's listed table names,
// section integrity, stack ordering, and merged non-deleted reference records
// under resolved and opts.
func VerifyReftableStack(
	ctx context.Context,
	format object.Format,
	tables []reftable.StackTable,
	resolved check.ResolvedPolicy,
	stackLabel string,
	qualify func(string) string,
	opts RefVerifyOptions,
) (RefVerifyReport, error) {
	if ctx == nil {
		panic("fsck: nil context.Context in VerifyReftableStack is misuse")
	}
	if !format.Valid() {
		return RefVerifyReport{}, &object.InvalidIDError{Format: format}
	}
	tableLabel := func(name string) string {
		if stackLabel != "" {
			return stackLabel + "/" + name
		}
		return name
	}
	mergedLabel := "<merged-refs>"
	if stackLabel != "" {
		mergedLabel = stackLabel + "/<merged-refs>"
	}

	var report RefVerifyReport
	if err := checkContext(ctx); err != nil {
		for _, t := range tables {
			report.Unexamined = append(report.Unexamined, tableLabel(t.Name))
		}
		report.Unexamined = append(report.Unexamined, mergedLabel)
		return report, err
	}

	for i, t := range tables {
		tPath := tableLabel(t.Name)
		if err := checkContext(ctx); err != nil {
			for _, rem := range tables[i:] {
				report.Unexamined = append(report.Unexamined, tableLabel(rem.Name))
			}
			report.Unexamined = append(report.Unexamined, mergedLabel)
			return report, err
		}
		if !reftable.IsValidTableName(t.Name) {
			EmitRefFinding(
				&report.Findings,
				resolved,
				CheckBadReftableTableName,
				"",
				tPath,
				0,
				"listed reftable basename fails table-name recognition rule",
				[]byte(t.Name),
			)
		}
		if t.Reader == nil {
			for _, rem := range tables[i:] {
				report.Unexamined = append(report.Unexamined, tableLabel(rem.Name))
			}
			report.Unexamined = append(report.Unexamined, mergedLabel)
			return report, &reference.StorageFailureError{Path: tPath, Op: "verify stack", Err: errors.New("nil TableReader")}
		}
		if err := t.Reader.ValidateAllSections(ctx); err != nil {
			for _, rem := range tables[i:] {
				report.Unexamined = append(report.Unexamined, tableLabel(rem.Name))
			}
			report.Unexamined = append(report.Unexamined, mergedLabel)
			return report, err
		}
		report.Examined = append(report.Examined, tPath)
	}

	sr, err := reftable.NewStackReader(format, tables)
	if err != nil {
		report.Unexamined = append(report.Unexamined, mergedLabel)
		return report, err
	}

	err = sr.EachMergedRefRecord(ctx, "", false, func(rec reftable.RefRecord) error {
		qName := rec.Name
		if qualify != nil {
			qName = qualify(rec.Name)
		}
		if cErr := checkContext(ctx); cErr != nil {
			return cErr
		}
		report.Examined = append(report.Examined, qName)
		path := stackLabel
		if path == "" {
			path = qName
		}
		switch rec.Type {
		case reftable.RefTypeDirect:
			report.Findings = append(report.Findings, CheckRefTarget(resolved, qName, false, rec.ID, "", path, opts)...)
		case reftable.RefTypePeeled:
			report.Findings = append(report.Findings, CheckRefTarget(resolved, qName, false, rec.ID, "", path, opts)...)
			if !rec.ID.IsNull() && rec.PeeledID.IsNull() {
				report.Findings = append(report.Findings, CheckRefTarget(resolved, qName, false, rec.PeeledID, "", path, opts)...)
			}
		case reftable.RefTypeSymbolic:
			report.Findings = append(report.Findings, CheckRefTarget(resolved, qName, true, object.ID{}, rec.Target, path, opts)...)
		}
		return nil
	})
	if err != nil {
		report.Unexamined = append(report.Unexamined, mergedLabel)
	}
	return report, err
}

func verifyPhysicalReftable(
	ctx context.Context,
	ri reftable.PhysicalStackInspector,
	resolved check.ResolvedPolicy,
	opts RefVerifyOptions,
	stackLabel string,
	qualify func(string) string,
) (RefVerifyReport, error) {
	if ctx == nil {
		panic("fsck: nil context.Context in verifyPhysicalReftable is misuse")
	}
	tableLabel := func(name string) string {
		if stackLabel != "" {
			return stackLabel + "/" + name
		}
		return name
	}
	mergedLabel := "<merged-refs>"
	if stackLabel != "" {
		mergedLabel = stackLabel + "/<merged-refs>"
	}
	if err := checkContext(ctx); err != nil {
		return RefVerifyReport{Unexamined: []string{mergedLabel}}, err
	}

	snap, err := ri.OpenPhysicalStack(ctx)
	defer func() { _ = snap.Close() }()

	if err != nil {
		var report RefVerifyReport
		for _, u := range snap.UnexaminedPaths {
			if isAbsFilesystemPath(u) {
				report.Unexamined = append(report.Unexamined, u)
			} else {
				report.Unexamined = append(report.Unexamined, tableLabel(u))
			}
		}
		for _, rem := range snap.RemainingNames {
			report.Unexamined = append(report.Unexamined, tableLabel(rem))
		}
		if len(report.Unexamined) == 0 {
			if sfErr, ok := errors.AsType[*reference.StorageFailureError](err); ok && sfErr.Op == "inspect-tables-list" && sfErr.Path != "" {
				report.Unexamined = append(report.Unexamined, sfErr.Path)
			}
		}
		report.Unexamined = append(report.Unexamined, mergedLabel)
		return report, err
	}

	if snap.FailedCorruptErr != nil {
		var report RefVerifyReport
		bg := context.Background()
		for _, t := range snap.Tables {
			tPath := tableLabel(t.Name)
			if !reftable.IsValidTableName(t.Name) {
				EmitRefFinding(
					&report.Findings,
					resolved,
					CheckBadReftableTableName,
					"",
					tPath,
					0,
					"listed reftable basename fails table-name recognition rule",
					[]byte(t.Name),
				)
			}
			if t.Reader != nil && t.Reader.ValidateAllSections(bg) == nil {
				report.Examined = append(report.Examined, tPath)
			} else {
				report.Unexamined = append(report.Unexamined, tPath)
			}
		}
		if snap.FailedCorruptTableName != "" {
			corruptPath := tableLabel(snap.FailedCorruptTableName)
			if !reftable.IsValidTableName(snap.FailedCorruptTableName) {
				EmitRefFinding(
					&report.Findings,
					resolved,
					CheckBadReftableTableName,
					"",
					corruptPath,
					0,
					"listed reftable basename fails table-name recognition rule",
					[]byte(snap.FailedCorruptTableName),
				)
			}
			report.Unexamined = append(report.Unexamined, corruptPath)
		}
		for _, rem := range snap.RemainingNames {
			report.Unexamined = append(report.Unexamined, tableLabel(rem))
		}
		report.Unexamined = append(report.Unexamined, mergedLabel)
		return report, snap.FailedCorruptErr
	}

	if len(snap.Tables) == 0 {
		return VerifyReftableStack(ctx, snap.Format, nil, resolved, stackLabel, qualify, opts)
	}
	return VerifyReftableStack(ctx, snap.Format, snap.Tables, resolved, stackLabel, qualify, opts)
}
