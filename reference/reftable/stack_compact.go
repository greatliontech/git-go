package reftable

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference"
)

// RetirementStatus classifies per-file retirement outcomes during
// [StackStore.Compact] and [StackStore.CleanUnlisted].
type RetirementStatus string

const (
	// RetirementRemoved indicates that the retired table file was unlinked.
	RetirementRemoved RetirementStatus = "removed"
	// RetirementRetained indicates that the retired table file remained in place because an active reader held it open.
	RetirementRetained RetirementStatus = "retained"
	// RetirementFailed indicates that unlinking the retired table file failed.
	RetirementFailed RetirementStatus = "failed"
	// RetirementUnattempted indicates that unlinking the retired table file was not attempted.
	RetirementUnattempted RetirementStatus = "unattempted"
)

// FileRetirement records the retirement outcome for one superseded or unlisted
// table file.
type FileRetirement struct {
	Name   string
	Path   string
	Status RetirementStatus
	Reason string
	Err    error
}

// CompactOptions configures [StackStore.Compact].
type CompactOptions struct {
	// Auto selects a contiguous range using the configured [CompactionPolicy]
	// (defaulting to [DefaultCompactionPolicy]; mutually exclusive with non-zero
	// Start or End). When Auto is false and Start == 0 && End == 0, the entire
	// active stack [0, len(tables)) is compacted.
	Auto                       bool
	Factor                     int
	Policy                     CompactionPolicy
	Start                      int
	End                        int
	Writer                     opt.Val[WriterOptions]
	LockTimeout                opt.Val[time.Duration]
	ReleaseListLockDuringWrite bool
}

// DefaultCompactOptions returns default [CompactOptions] inheriting the stack's
// configured [WriterOptions], compaction factor, and lock timeout.
func DefaultCompactOptions() CompactOptions {
	return CompactOptions{}
}

// ValidateCompactOptions validates opts against defaultWriter, defaultFactor,
// and defaultLockTimeout before cancellation or lock acquisition.
func ValidateCompactOptions(
	opts CompactOptions,
	defaultWriter WriterOptions,
	defaultFactor int,
	defaultLockTimeout time.Duration,
) (WriterOptions, int, time.Duration, error) {
	writerOpts := defaultWriter
	if w, ok := opts.Writer.Get(); ok {
		if _, err := ResolveWriterOptions(w); err != nil {
			return WriterOptions{}, 0, 0, err
		}
		writerOpts = w
	}
	factor := defaultFactor
	if opts.Factor != 0 {
		var err error
		factor, err = ValidateCompactionOption(opts.Factor)
		if err != nil {
			return WriterOptions{}, 0, 0, err
		}
	}
	waitBound, err := ResolveLockTimeoutOverride(opts.LockTimeout, defaultLockTimeout)
	if err != nil {
		return WriterOptions{}, 0, 0, err
	}
	if opts.Auto {
		if opts.Start != 0 || opts.End != 0 {
			return WriterOptions{}, 0, 0, &InvalidOptionsError{
				Option: "Auto",
				Value:  fmt.Sprintf("Start=%d End=%d", opts.Start, opts.End),
				Reason: "Auto compaction is mutually exclusive with explicit Start or End",
			}
		}
	} else {
		hasPolicy := opts.Policy != nil
		if fn, ok := opts.Policy.(CompactionPolicyFunc); ok && fn == nil {
			hasPolicy = false
		}
		if hasPolicy {
			return WriterOptions{}, 0, 0, &InvalidOptionsError{
				Option: "Policy",
				Reason: "CompactionPolicy override requires Auto compaction",
			}
		}
		if opts.Start < 0 || opts.End < 0 || (opts.End > 0 && opts.Start > opts.End) {
			return WriterOptions{}, 0, 0, &InvalidOptionsError{
				Option: "Range",
				Value:  fmt.Sprintf("[%d %d]", opts.Start, opts.End),
				Reason: "invalid compaction table index range",
			}
		}
	}
	return writerOpts, factor, waitBound, nil
}

// CompactResult reports the published table replacement and per-file retirements
// of [StackStore.Compact].
type CompactResult struct {
	Published        bool
	EmptyReplacement bool
	ReplacementTable string
	InputTables      []string
	OutputTables     []string
	Retirements      []FileRetirement
}

// CleanupOptions configures [StackStore.CleanUnlisted].
type CleanupOptions struct {
	LockTimeout opt.Val[time.Duration]
}

// DefaultCleanupOptions returns standard [CleanupOptions].
func DefaultCleanupOptions() CleanupOptions {
	return CleanupOptions{}
}

// CleanupResult reports per-file outcomes of [StackStore.CleanUnlisted].
type CleanupResult struct {
	Removed     []string
	Retained    []string
	Failed      []string
	Unattempted []string
	Files       []FileRetirement
}

// SelectAutoCompaction performs a read-only auto-compaction inquiry through
// the stack's configured [CompactionPolicy] (defaulting to
// [DefaultCompactionPolicy]) over one coherent stack snapshot without acquiring
// writer locks, publishing tables, or cleaning unlisted files, validating
// factor ahead of cancellation and retaining partial observations on mid-read
// failure.
func (s *StackStore) SelectAutoCompaction(ctx context.Context, factor int) (CompactionSelection, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in SelectAutoCompaction is misuse")
	}
	resolvedFactor, err := ValidateCompactionFactor(factor)
	if err != nil {
		return CompactionSelection{}, err
	}
	if err := checkStackContext(ctx); err != nil {
		return CompactionSelection{Factor: resolvedFactor}, err
	}
	if err := s.checkClosed("select-auto-compaction"); err != nil {
		return CompactionSelection{Factor: resolvedFactor}, err
	}

	if lease, hit, err := s.tryAcquireCachedStack(ctx); err != nil {
		return CompactionSelection{Factor: resolvedFactor}, err
	} else if hit {
		tables := lease.tables()
		if len(tables) == 0 {
			lease.release()
			return SelectCompaction(ctx, s.shared.format, nil, resolvedFactor, s.shared.compactionPolicy)
		}
		infos := make([]CompactionTableInfo, len(tables))
		for i, ct := range tables {
			infos[i] = CompactionTableInfo{
				Name:     ct.name,
				Version:  ct.reader.Meta().Version,
				ByteSize: ct.size,
			}
		}
		lease.release()
		return SelectCompaction(ctx, s.shared.format, infos, resolvedFactor, s.shared.compactionPolicy)
	}

	c := s.shared.cache
	host := s.shared.host
	statter, hasStatter := host.(TablesListStatter)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return CompactionSelection{Factor: resolvedFactor}, s.checkClosed("select-auto-compaction")
	}
	loadGen := c.gen
	prevSnap := c.current
	if prevSnap != nil {
		prevSnap.acquire()
	}
	c.mu.Unlock()
	defer func() {
		if prevSnap != nil {
			_ = prevSnap.release()
		}
	}()

	var prevByName map[string]*cachedTable
	if prevSnap != nil && len(prevSnap.tables) > 0 {
		prevByName = make(map[string]*cachedTable, len(prevSnap.tables))
		for _, ct := range prevSnap.tables {
			prevByName[ct.name] = ct
		}
	}

	for range 16 {
		if cErr := checkStackContext(ctx); cErr != nil {
			return CompactionSelection{Factor: resolvedFactor}, cErr
		}
		var (
			listBytes  []byte
			stamp      TablesListStamp
			listExists bool
			lErr       error
		)
		if hasStatter {
			listBytes, stamp, listExists, lErr = statter.ReadTablesListStamped(ctx)
		} else {
			listBytes, listExists, lErr = host.ReadTablesList(ctx)
		}
		if lErr != nil {
			return CompactionSelection{Factor: resolvedFactor}, lErr
		}
		if prevSnap != nil && prevSnap.exists == listExists && bytes.Equal(prevSnap.listBytes, listBytes) {
			tables := make([]*cachedTable, len(prevSnap.tables))
			for i, ct := range prevSnap.tables {
				ct.acquire()
				tables[i] = ct
			}
			sn := &cachedStackSnapshot{
				exists:    listExists,
				stamp:     stamp,
				listBytes: prevSnap.listBytes,
				listNames: prevSnap.listNames,
				tables:    tables,
				sr:        prevSnap.sr,
			}
			sn.refs.Store(1)
			s.installCachedSnapshot(sn, loadGen)
			_ = sn.release()
			if len(prevSnap.tables) == 0 {
				return SelectCompaction(ctx, s.shared.format, nil, resolvedFactor, s.shared.compactionPolicy)
			}
			infos := make([]CompactionTableInfo, len(prevSnap.tables))
			for i, ct := range prevSnap.tables {
				infos[i] = CompactionTableInfo{
					Name:     ct.name,
					Version:  ct.reader.Meta().Version,
					ByteSize: ct.size,
				}
			}
			return SelectCompaction(ctx, s.shared.format, infos, resolvedFactor, s.shared.compactionPolicy)
		}

		var names []string
		if listExists {
			names, lErr = ParseTablesList(listBytes)
			if lErr != nil {
				return CompactionSelection{Factor: resolvedFactor}, lErr
			}
		}
		if len(names) == 0 {
			if sr, sErr := NewStackReader(s.shared.format, nil); sErr == nil {
				sn := &cachedStackSnapshot{
					exists:    listExists,
					stamp:     stamp,
					listBytes: slices.Clone(listBytes),
					sr:        sr,
				}
				sn.refs.Store(1)
				s.installCachedSnapshot(sn, loadGen)
				_ = sn.release()
			}
			return SelectCompaction(ctx, s.shared.format, nil, resolvedFactor, s.shared.compactionPolicy)
		}

		tables := make([]*cachedTable, 0, len(names))
		stackTables := make([]StackTable, 0, len(names))
		infos := make([]CompactionTableInfo, 0, len(names))
		observations := make([]CompactionObservation, 0, len(names))
		reloaded := false

		for _, base := range names {
			if cErr := checkStackContext(ctx); cErr != nil {
				releaseCachedTables(tables)
				return CompactionSelection{
					Factor:       resolvedFactor,
					Observations: observations,
				}, cErr
			}
			var ct *cachedTable
			if cached, ok := prevByName[base]; ok {
				cached.acquire()
				ct = cached
			} else {
				ht, oErr := host.OpenTableFile(ctx, base)
				if oErr != nil {
					if errors.Is(oErr, fs.ErrNotExist) {
						afterBytes, afterExists, rErr := host.ReadTablesList(ctx)
						if rErr == nil && (afterExists != listExists || !bytes.Equal(listBytes, afterBytes)) {
							releaseCachedTables(tables)
							reloaded = true
							break
						}
					}
					releaseCachedTables(tables)
					return CompactionSelection{
						Factor:       resolvedFactor,
						Observations: observations,
					}, oErr
				}
				sz := ht.Size()
				tr, tErr := OpenTableContext(ctx, ht, sz, s.shared.format)
				if tErr != nil {
					_ = ht.Close()
					releaseCachedTables(tables)
					return CompactionSelection{
						Factor:       resolvedFactor,
						Observations: observations,
					}, tErr
				}
				ct = &cachedTable{name: base, handle: ht, size: sz, reader: tr}
				ct.refs.Store(1)
			}

			meta := ct.reader.Meta()
			observations = append(observations, CompactionObservation{
				Name:     base,
				ByteSize: ct.size,
			})
			infos = append(infos, CompactionTableInfo{
				Name:     base,
				Version:  meta.Version,
				ByteSize: ct.size,
			})
			tables = append(tables, ct)
			stackTables = append(stackTables, StackTable{Name: base, Reader: ct.reader})
		}
		if reloaded {
			continue
		}

		sr, sErr := NewStackReader(s.shared.format, stackTables)
		if sErr != nil {
			releaseCachedTables(tables)
			return CompactionSelection{
				Factor:       resolvedFactor,
				Observations: observations,
			}, sErr
		}
		sn := &cachedStackSnapshot{
			exists:    listExists,
			stamp:     stamp,
			listBytes: slices.Clone(listBytes),
			listNames: names,
			tables:    tables,
			sr:        sr,
		}
		sn.refs.Store(1)
		s.installCachedSnapshot(sn, loadGen)
		_ = sn.release()
		return SelectCompaction(ctx, s.shared.format, infos, resolvedFactor, s.shared.compactionPolicy)
	}

	return CompactionSelection{Factor: resolvedFactor}, &reference.StorageFailureError{
		Path: hostTablesListPath(host),
		Op:   "auto-select-tables-list",
		Err:  errors.New("concurrent tables.list churn exceeded retry bound"),
	}
}

// Compact merges a contiguous range of active stack tables while holding per-input
// <basename>.lock files, publishes the replacement table and updated tables.list
// durably, and retires superseded input files afterward.
func (s *StackStore) Compact(ctx context.Context, opts CompactOptions) (CompactResult, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in Compact is misuse")
	}
	writerOpts, factor, waitBound, err := ValidateCompactOptions(
		opts,
		s.shared.writerOpts,
		s.shared.compactionFactor,
		s.shared.lockTimeout,
	)
	if err != nil {
		return CompactResult{}, err
	}
	if err := checkStackContext(ctx); err != nil {
		return CompactResult{}, err
	}
	if err := s.checkClosed("compact"); err != nil {
		return CompactResult{}, err
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return CompactResult{}, err
	}

	releaseCoord, err := s.acquireCoord(ctx, opts.LockTimeout)
	if err != nil {
		return CompactResult{}, err
	}
	defer releaseCoord()

	host := s.shared.host
	listLock, err := host.AcquireStackLock(ctx, waitBound)
	if err != nil {
		return CompactResult{}, err
	}
	defer func() {
		if listLock != nil {
			_ = listLock.Rollback()
		}
	}()

	lease, err := s.openLockedStack(ctx)
	if err != nil {
		return CompactResult{}, err
	}
	defer lease.release()

	curNames := slices.Clone(lease.listNames())
	if len(curNames) == 0 {
		return CompactResult{}, nil
	}
	leasedTables := lease.tables()

	var start, end int
	if opts.Auto {
		infos := make([]CompactionTableInfo, len(leasedTables))
		for i, ot := range leasedTables {
			infos[i] = CompactionTableInfo{
				Name:     ot.name,
				Version:  ot.reader.Meta().Version,
				ByteSize: ot.size,
			}
		}
		policy := opts.Policy
		if policy == nil {
			policy = s.shared.compactionPolicy
		} else if fn, ok := policy.(CompactionPolicyFunc); ok && fn == nil {
			policy = s.shared.compactionPolicy
		}
		sel, sErr := SelectCompaction(ctx, s.shared.format, infos, factor, policy)
		if sErr != nil {
			return CompactResult{}, sErr
		}
		if !sel.Selected {
			return CompactResult{OutputTables: slices.Clone(curNames)}, nil
		}
		start, end = sel.Start, sel.End
	} else {
		start, end = opts.Start, opts.End
		if start == 0 && end == 0 {
			end = len(curNames)
		}
		if end > len(curNames) {
			return CompactResult{}, &InvalidOptionsError{
				Option: "Range",
				Value:  fmt.Sprintf("[%d %d]", opts.Start, opts.End),
				Reason: "compaction end index exceeds active table count",
			}
		}
		if start == end {
			return CompactResult{OutputTables: slices.Clone(curNames)}, nil
		}
	}

	inputNames := slices.Clone(curNames[start:end])
	inputReaders := make([]*TableReader, end-start)
	for i := start; i < end; i++ {
		inputReaders[i-start] = leasedTables[i].reader
	}
	dropTombstones := start == 0

	inputLocks := make([]TableLock, 0, len(inputNames))
	releaseInputLocks := func() {
		for i := range inputLocks {
			if inputLocks[i] != nil {
				_ = inputLocks[i].Release()
				inputLocks[i] = nil
			}
		}
	}
	defer releaseInputLocks()

	dirHost, hasDirHost := host.(DirectoryStackHost)
	if hasDirHost {
		for _, base := range inputNames {
			tLock, tErr := dirHost.AcquireTableLock(ctx, base, waitBound)
			if tErr != nil {
				return CompactResult{}, tErr
			}
			inputLocks = append(inputLocks, tLock)
		}
	}

	if opts.ReleaseListLockDuringWrite && hasDirHost {
		_ = listLock.Rollback()
		listLock = nil
	}

	mergedBytes, minIdx, maxIdx, hasRecords, err := MergeTablesForCompaction(
		ctx,
		s.shared.format,
		inputReaders,
		dropTombstones,
		writerOpts,
	)
	if err != nil {
		return CompactResult{}, err
	}

	var staged StagedTable
	if hasRecords {
		staged, err = host.StageTable(ctx, mergedBytes)
		if err != nil {
			return CompactResult{}, err
		}
		defer func() {
			if staged != nil {
				_ = staged.Cleanup()
			}
		}()
	}

	lease.release()

	newStart := start
	if listLock == nil {
		if hook, ok := host.(CompactionRecheckHook); ok {
			hook.BeforeCompactionRecheck()
		}
		listLock, err = host.AcquireStackLock(ctx, waitBound)
		if err != nil {
			return CompactResult{}, err
		}
		recheckBytes, recheckExists, rErr := host.ReadTablesList(ctx)
		if rErr != nil {
			return CompactResult{}, rErr
		}
		var recheckNames []string
		if recheckExists {
			recheckNames, rErr = ParseTablesList(recheckBytes)
			if rErr != nil {
				return CompactResult{}, rErr
			}
		}
		foundStart, ok := findContiguousSubslice(recheckNames, inputNames)
		if !ok || (dropTombstones && foundStart != 0) {
			return CompactResult{}, &reference.LockHeldError{
				Resource: "reftable-compaction-recheck",
				Path:     hostTablesListLockPath(host),
			}
		}
		curNames = recheckNames
		newStart = foundStart
	}
	newEnd := newStart + len(inputNames)

	var replName string
	var discardRepl func()
	var newList []string
	if hasRecords {
		replName, discardRepl, err = staged.Publish(ctx, minIdx, maxIdx)
		if err != nil {
			return CompactResult{}, err
		}
		staged = nil
		newList = make([]string, 0, len(curNames)-len(inputNames)+1)
		newList = append(newList, curNames[:newStart]...)
		newList = append(newList, replName)
		newList = append(newList, curNames[newEnd:]...)
	} else {
		newList = make([]string, 0, len(curNames)-len(inputNames))
		newList = append(newList, curNames[:newStart]...)
		newList = append(newList, curNames[newEnd:]...)
	}

	if err := checkStackContext(ctx); err != nil {
		if discardRepl != nil {
			discardRepl()
		}
		return CompactResult{}, err
	}
	listBytes, err := FormatTablesList(newList)
	if err != nil {
		if discardRepl != nil {
			discardRepl()
		}
		return CompactResult{}, err
	}
	outcomeUnknown, commitErr := listLock.CommitTablesList(ctx, listBytes)
	listLock = nil
	if commitErr != nil {
		if outcomeUnknown {
			_ = s.shared.cache.evictAll()
			unattempted := make([]FileRetirement, len(inputNames))
			for i, base := range inputNames {
				unattempted[i] = FileRetirement{
					Name:   base,
					Path:   hostTablePath(host, base),
					Status: RetirementUnattempted,
					Reason: "tables.list directory sync uncertain",
				}
			}
			return CompactResult{
				Published:        true,
				EmptyReplacement: !hasRecords,
				ReplacementTable: replName,
				InputTables:      inputNames,
				OutputTables:     newList,
				Retirements:      unattempted,
			}, commitErr
		}
		if discardRepl != nil {
			discardRepl()
		}
		return CompactResult{}, commitErr
	}
	// Evict and release our own cached handles for retired tables before
	// unlinking so open-reader handles held only by the cache never obstruct
	// host.UnlinkTable or linger on disk. Active in-flight read leases remain
	// valid until released.
	_ = s.shared.cache.evictAll()

	res := CompactResult{
		Published:        true,
		EmptyReplacement: !hasRecords,
		ReplacementTable: replName,
		InputTables:      inputNames,
		OutputTables:     newList,
		Retirements:      make([]FileRetirement, 0, len(inputNames)),
	}

	removedAny := false
	for i, base := range inputNames {
		fullPath := hostTablePath(host, base)
		busy, uErr := host.UnlinkTable(base)
		if i < len(inputLocks) && inputLocks[i] != nil {
			_ = inputLocks[i].Release()
			inputLocks[i] = nil
		}

		if uErr == nil || errors.Is(uErr, fs.ErrNotExist) {
			removedAny = true
			res.Retirements = append(res.Retirements, FileRetirement{
				Name:   base,
				Path:   fullPath,
				Status: RetirementRemoved,
			})
			continue
		}
		if busy || errors.Is(uErr, ErrOpenReaderBusy) {
			res.Retirements = append(res.Retirements, FileRetirement{
				Name:   base,
				Path:   fullPath,
				Status: RetirementRetained,
				Reason: "open reader prevented unlink",
				Err:    uErr,
			})
			continue
		}
		res.Retirements = append(res.Retirements, FileRetirement{
			Name:   base,
			Path:   fullPath,
			Status: RetirementFailed,
			Err:    uErr,
		})
		for _, rem := range inputNames[i+1:] {
			res.Retirements = append(res.Retirements, FileRetirement{
				Name:   rem,
				Path:   hostTablePath(host, rem),
				Status: RetirementUnattempted,
			})
		}
		releaseInputLocks()
		if removedAny && hasDirHost {
			if syncErr := dirHost.SyncStackDir(); syncErr != nil {
				return res, &reference.OutcomeUnknownError{
					Subject: host.StackPath(),
					Cause:   errors.Join(uErr, syncErr),
				}
			}
		}
		return res, &reference.StorageFailureError{Path: fullPath, Op: "unlink-retired-table", Err: uErr}
	}

	if removedAny && hasDirHost {
		if syncErr := dirHost.SyncStackDir(); syncErr != nil {
			return res, &reference.OutcomeUnknownError{Subject: host.StackPath(), Cause: syncErr}
		}
	}
	return res, nil
}

func findContiguousSubslice(haystack, needle []string) (int, bool) {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return 0, false
	}
	limit := len(haystack) - len(needle)
	for i := 0; i <= limit; i++ {
		if slices.Equal(haystack[i:i+len(needle)], needle) {
			return i, true
		}
	}
	return 0, false
}

// CleanUnlisted removes unlisted reftable files under tables.list.lock whose
// maximum update index is <= the current stack's maximum update index and that
// are not protected by a <basename>.lock compaction lock, syncing each removal
// before advancing to the next file.
func (s *StackStore) CleanUnlisted(ctx context.Context, opts CleanupOptions) (CleanupResult, error) {
	if ctx == nil {
		panic("reftable: nil context.Context in CleanUnlisted is misuse")
	}
	host := s.shared.host
	dirHost, ok := host.(DirectoryStackHost)
	if !ok {
		return CleanupResult{}, &reference.CapabilityUnavailableError{Capability: "reftable.DirectoryStackHost"}
	}
	waitBound, err := ResolveLockTimeoutOverride(opts.LockTimeout, s.shared.lockTimeout)
	if err != nil {
		return CleanupResult{}, err
	}
	if err := checkStackContext(ctx); err != nil {
		return CleanupResult{}, err
	}
	if err := s.checkClosed("clean-unlisted"); err != nil {
		return CleanupResult{}, err
	}
	if err := reference.CheckCoordinationHold(ctx, s.shared.coordOwner, false); err != nil {
		return CleanupResult{}, err
	}

	releaseCoord, err := s.acquireCoord(ctx, opts.LockTimeout)
	if err != nil {
		return CleanupResult{}, err
	}
	defer releaseCoord()

	listLock, err := host.AcquireStackLock(ctx, waitBound)
	if err != nil {
		return CleanupResult{}, err
	}
	defer func() { _ = listLock.Rollback() }()

	lease, err := s.openLockedStack(ctx)
	if err != nil {
		return CleanupResult{}, err
	}
	listNames := lease.listNames()
	listedSet := make(map[string]struct{}, len(listNames))
	for _, n := range listNames {
		listedSet[n] = struct{}{}
	}
	stackMaxIdx := lease.sr.MaxUpdateIndex()
	lease.release()

	dirEntries, err := dirHost.ListEntries(ctx)
	if err != nil {
		return CleanupResult{}, err
	}
	var candidates []string
	for _, de := range dirEntries {
		base := de.Name
		if base == "tables.list" || base == "tables.list.lock" || strings.HasSuffix(base, ".lock") || strings.HasPrefix(base, "tmp_") {
			continue
		}
		if _, listed := listedSet[base]; listed {
			continue
		}
		if strings.HasSuffix(base, ".ref") || strings.HasSuffix(base, ".log") {
			candidates = append(candidates, base)
		}
	}
	slices.Sort(candidates)

	var res CleanupResult
	markRemainingUnattempted := func(from int) {
		for _, rem := range candidates[from:] {
			full := dirHost.TablePath(rem)
			res.Unattempted = append(res.Unattempted, full)
			res.Files = append(res.Files, FileRetirement{
				Name:   rem,
				Path:   full,
				Status: RetirementUnattempted,
			})
		}
	}

	for i, base := range candidates {
		fullPath := dirHost.TablePath(base)
		if cErr := checkStackContext(ctx); cErr != nil {
			markRemainingUnattempted(i)
			return res, cErr
		}
		ent, exists, stErr := dirHost.StatEntry(ctx, base)
		if stErr != nil {
			markRemainingUnattempted(i)
			return res, stErr
		}
		if !exists || ent.Kind != HostEntryRegular {
			continue
		}

		locked, lErr := dirHost.HasTableLock(ctx, base)
		if lErr != nil {
			markRemainingUnattempted(i)
			return res, lErr
		}
		if locked {
			res.Retained = append(res.Retained, fullPath)
			res.Files = append(res.Files, FileRetirement{
				Name:   base,
				Path:   fullPath,
				Status: RetirementRetained,
				Reason: "protected by compaction lock",
			})
			continue
		}

		ht, oErr := host.OpenTableFile(ctx, base)
		if oErr != nil {
			if errors.Is(oErr, fs.ErrNotExist) {
				continue
			}
			markRemainingUnattempted(i)
			return res, oErr
		}
		tr, tErr := OpenTableContext(ctx, ht, ht.Size(), s.shared.format)
		_ = ht.Close()
		if tErr != nil {
			markRemainingUnattempted(i)
			return res, tErr
		}

		if tr.Meta().MaxUpdateIndex > stackMaxIdx {
			res.Retained = append(res.Retained, fullPath)
			res.Files = append(res.Files, FileRetirement{
				Name:   base,
				Path:   fullPath,
				Status: RetirementRetained,
				Reason: "max update index exceeds active stack maximum",
			})
			continue
		}

		busy, uErr := host.UnlinkTable(base)
		if uErr != nil && !errors.Is(uErr, fs.ErrNotExist) {
			if busy || errors.Is(uErr, ErrOpenReaderBusy) {
				res.Retained = append(res.Retained, fullPath)
				res.Files = append(res.Files, FileRetirement{
					Name:   base,
					Path:   fullPath,
					Status: RetirementRetained,
					Reason: "open reader prevented unlink",
					Err:    uErr,
				})
				continue
			}
			res.Failed = append(res.Failed, fullPath)
			res.Files = append(res.Files, FileRetirement{
				Name:   base,
				Path:   fullPath,
				Status: RetirementFailed,
				Err:    uErr,
			})
			markRemainingUnattempted(i + 1)
			return res, &reference.StorageFailureError{Path: fullPath, Op: "cleanup-unlink", Err: uErr}
		}

		res.Removed = append(res.Removed, fullPath)
		res.Files = append(res.Files, FileRetirement{
			Name:   base,
			Path:   fullPath,
			Status: RetirementRemoved,
		})

		if syncErr := dirHost.SyncStackDir(); syncErr != nil {
			markRemainingUnattempted(i + 1)
			return res, &reference.OutcomeUnknownError{Subject: fullPath, Cause: syncErr}
		}
	}

	return res, nil
}
