package lockfile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/greatliontech/git-go/lib/fsio"
)

// Clock returns the current wall-clock timestamp for lock staleness evaluation.
type Clock func() time.Time

// PIDLockOptions configures cross-process PID-fenced lock files such as gc.pid.
//
// All host identity, liveness, and staleness clock inputs are explicit:
//   - AcquirePIDLock requires PID > 0.
//   - BreakStaleLocalPID requires a non-empty Hostname and a non-nil IsProcessAlive probe.
//   - StaleAfter > 0 requires a non-nil Now clock.
type PIDLockOptions struct {
	WaitBound          time.Duration
	Perm               fsio.SharedPerm
	CreateParents      bool
	BreakStaleLocalPID bool
	StaleAfter         time.Duration
	PID                int
	CompanionPID       int
	Hostname           string
	IsProcessAlive     func(pid int) bool
	Now                Clock
}

// DefaultPIDAlive reports whether pid appears to refer to a live local process
// (using kill(pid, 0) != ESRCH on Unix and OpenProcess/GetExitCodeProcess on
// Windows). Non-positive PIDs always report false.
func DefaultPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return platformPIDAlive(pid)
}

// PIDLock represents an active cross-process PID lock file (such as gc.pid)
// formatted as "<pid> <hostname>\n".
type PIDLock struct {
	mu       sync.Mutex
	path     string
	pid      int
	host     string
	content  []byte
	file     *os.File
	identity fsio.FileIdentity
	released bool
}

// FormatPIDRecord formats pid and host in Git's canonical "<pid> <host>\n" syntax.
func FormatPIDRecord(pid int, host string) []byte {
	host = strings.TrimSpace(host)
	if host == "" {
		host = "localhost"
	}
	return []byte(fmt.Sprintf("%d %s\n", pid, host))
}

// ParsePIDRecord parses a single-line "<pid> <host>" PID lock payload,
// accepting space or tab field separation while rejecting multi-line,
// multi-token, or control-character hostnames.
func ParsePIDRecord(data []byte) (pid int, host string, ok bool) {
	line := strings.TrimSuffix(string(data), "\n")
	line = strings.TrimSuffix(line, "\r")
	if strings.ContainsAny(line, "\r\n\x00") {
		return 0, "", false
	}
	fields := strings.Fields(line)
	if len(fields) != 2 {
		return 0, "", false
	}
	val, err := strconv.Atoi(fields[0])
	host = fields[1]
	if err != nil || val <= 0 || host == "" || containsSpaceOrControl(host) {
		return 0, "", false
	}
	return val, host, true
}

func containsSpaceOrControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0
}

// ValidatePIDLockOptions validates opts before acquiring or waiting on a PID lock.
// When requirePID is true, opts.PID must be strictly positive; when false,
// opts.PID may be zero (read-only wait) or positive, and negative values are rejected.
func ValidatePIDLockOptions(requirePID bool, opts PIDLockOptions) error {
	if opts.WaitBound < 0 {
		return errors.New("negative lock wait bound")
	}
	if opts.StaleAfter < 0 {
		return errors.New("negative stale-after duration")
	}
	if requirePID && opts.PID <= 0 {
		return errors.New("PIDLockOptions.PID must be positive")
	}
	if !requirePID && opts.PID < 0 {
		return errors.New("PIDLockOptions.PID must be nonnegative")
	}
	trimmedHost := strings.TrimSpace(opts.Hostname)
	if strings.ContainsAny(opts.Hostname, "\r\n\x00") || containsSpaceOrControl(trimmedHost) {
		return errors.New("PIDLockOptions.Hostname contains whitespace or control character")
	}
	if opts.BreakStaleLocalPID && (trimmedHost == "" || opts.IsProcessAlive == nil) {
		return errors.New("BreakStaleLocalPID requires explicit Hostname and IsProcessAlive")
	}
	if opts.StaleAfter > 0 && opts.Now == nil {
		return errors.New("StaleAfter requires explicit Now clock")
	}
	return nil
}

func validatePIDLockOptions(pidPath, op string, requirePID bool, opts PIDLockOptions) error {
	if err := ValidatePIDLockOptions(requirePID, opts); err != nil {
		return &StorageFailureError{Path: pidPath, Op: op, Err: err}
	}
	return nil
}

func isLocalDeadPID(parsed bool, hPID int, hHost string, opts PIDLockOptions) bool {
	selfHost := strings.TrimSpace(opts.Hostname)
	return opts.BreakStaleLocalPID && parsed && hHost == selfHost && !opts.IsProcessAlive(hPID)
}

func isPIDRecordStale(info os.FileInfo, parsed bool, hPID int, hHost string, opts PIDLockOptions) bool {
	if isLocalDeadPID(parsed, hPID, hHost, opts) {
		return true
	}
	if opts.StaleAfter > 0 && opts.Now().Sub(info.ModTime()) > opts.StaleAfter {
		return true
	}
	return false
}

// AcquirePIDLock acquires a PID lock file at pidPath within opts.WaitBound.
func AcquirePIDLock(ctx context.Context, pidPath string, opts PIDLockOptions) (*PIDLock, error) {
	if err := validateHostPath(pidPath); err != nil {
		return nil, err
	}
	if err := validatePIDLockOptions(pidPath, "acquire-pid-lock", true, opts); err != nil {
		return nil, err
	}
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	if opts.CreateParents {
		if err := ensureParentDir(filepath.Dir(pidPath), opts.Perm); err != nil {
			return nil, err
		}
	}
	selfHost := strings.TrimSpace(opts.Hostname)
	if selfHost == "" {
		selfHost = "localhost"
	}
	payload := FormatPIDRecord(opts.PID, selfHost)
	start, backoff := time.Now(), time.Millisecond
	for {
		if err := checkCancel(ctx); err != nil {
			return nil, err
		}
		pl, holderPID, holderHost, contended, err := tryAcquirePIDLockOnce(ctx, pidPath, opts.PID, selfHost, payload, opts)
		if err != nil || !contended {
			return pl, err
		}
		ok, wErr := waitLockBackoff(ctx, start, opts.WaitBound, &backoff)
		if wErr != nil {
			return nil, wErr
		}
		if !ok {
			return nil, &LockHeldError{Path: pidPath, HolderPID: holderPID, HolderHost: holderHost}
		}
	}
}

func tryAcquirePIDLockOnce(
	ctx context.Context,
	pidPath string,
	selfPID int,
	selfHost string,
	payload []byte,
	opts PIDLockOptions,
) (*PIDLock, int, string, bool, error) {
	guard, gErr := AcquirePath(ctx, LockPath(pidPath), AcquireOptions{
		Perm:         opts.Perm,
		BaseMode:     0o666,
		CompanionPID: opts.CompanionPID,
	})
	if gErr != nil {
		if errors.Is(gErr, ErrLockHeld) {
			hPID, hHost, _, rErr := readExistingHolderChecked(pidPath)
			if rErr != nil {
				return nil, 0, "", false, &StorageFailureError{Path: pidPath, Op: "inspect-pid-lock", Err: mapFsioErr(rErr)}
			}
			return nil, hPID, hHost, true, nil
		}
		return nil, 0, "", false, gErr
	}
	defer func() { _ = guard.Close() }()

	info, raw, readErr := fsio.ReadRegularNoFollow(pidPath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return nil, 0, "", false, combineStorageAndCleanup(pidPath, "inspect-pid-lock", readErr, guard.Rollback())
	}
	if readErr == nil {
		hPID, hHost, parsed := ParsePIDRecord(raw)
		if !isPIDRecordStale(info, parsed, hPID, hHost, opts) {
			if cErr := guard.Rollback(); cErr != nil {
				return nil, 0, "", false, cErr
			}
			return nil, hPID, hHost, true, nil
		}
	}
	if _, wErr := guard.Write(payload); wErr != nil {
		if cErr := guard.Rollback(); cErr != nil {
			return nil, 0, "", false, combineStorageAndCleanup(guard.Path(), "write-pid-lock", wErr, cErr)
		}
		return nil, 0, "", false, wErr
	}
	if guard.curMode != guard.finalMode {
		if chErr := guard.file.Chmod(guard.finalMode); chErr != nil {
			chSF := &StorageFailureError{Path: guard.Path(), Op: "chmod-pid-lock", Err: chErr}
			if cErr := guard.Rollback(); cErr != nil {
				return nil, 0, "", false, combineStorageAndCleanup(guard.Path(), "chmod-pid-lock", chSF, cErr)
			}
			return nil, 0, "", false, chSF
		}
		guard.curMode = guard.finalMode
	}
	if sErr := guard.Sync(); sErr != nil {
		if cErr := guard.Rollback(); cErr != nil {
			return nil, 0, "", false, combineStorageAndCleanup(guard.Path(), "sync-pid-lock", sErr, cErr)
		}
		return nil, 0, "", false, sErr
	}
	if err := checkCancel(ctx); err != nil {
		return nil, 0, "", false, attachCleanupToCancelOrPrior(err, guard.Path(), "pid-lock-cancel", guard.Rollback())
	}

	if fErr := fsio.VerifyOwnedIdentity(guard.lockPath, guard.identity); fErr != nil {
		return nil, 0, "", false, combineStorageAndCleanup(guard.lockPath, "verify-pid-lock-fence", fErr, guard.Rollback())
	}
	guard.mu.Lock()
	compPath, compErr := guard.removeCompanionLocked()
	if compErr != nil {
		rbErr := guard.rollbackLocked()
		guard.mu.Unlock()
		return nil, 0, "", false, combineStorageAndCleanup(compPath, "cleanup-companion", compErr, rbErr)
	}
	guardIdentity, guardFile, guardPath := guard.identity, guard.file, guard.lockPath
	guard.file, guard.owned = nil, false
	guard.mu.Unlock()

	if renErr := fsio.RenameReplace(guardPath, pidPath); renErr != nil {
		return nil, 0, "", false, combineStorageAndCleanup(pidPath, "publish-pid-lock", renErr, cleanupOwnedFile(guardPath, guardFile, guardIdentity))
	}
	guard.mu.Lock()
	guard.committed = true
	guard.mu.Unlock()

	if syncErr := fsio.SyncDir(filepath.Dir(pidPath)); syncErr != nil {
		if guardFile != nil {
			_ = guardFile.Close()
		}
		return nil, 0, "", false, &OutcomeUnknownError{Path: pidPath, RenameCompleted: true, Err: syncErr}
	}
	return &PIDLock{
		path: pidPath, pid: selfPID, host: selfHost,
		content: bytes.Clone(payload), file: guardFile, identity: guardIdentity,
	}, 0, "", false, nil
}

// WaitPIDLockAbsent waits within opts.WaitBound until pidPath is absent or stale.
// Any stale local-PID removal coordinates under <pidPath>.lock and re-verifies
// staleness and file identity before unlinking so a concurrent live holder
// publishing pidPath is never unlinked.
func WaitPIDLockAbsent(ctx context.Context, pidPath string, opts PIDLockOptions) error {
	if err := validateHostPath(pidPath); err != nil {
		return err
	}
	if err := validatePIDLockOptions(pidPath, "wait-pid-lock", false, opts); err != nil {
		return err
	}
	if err := checkCancel(ctx); err != nil {
		return err
	}
	start, backoff := time.Now(), time.Millisecond
	for {
		if err := checkCancel(ctx); err != nil {
			return err
		}
		info, raw, rErr := fsio.ReadRegularNoFollow(pidPath)
		if errors.Is(rErr, os.ErrNotExist) {
			return nil
		}
		if rErr != nil {
			return &StorageFailureError{Path: pidPath, Op: "read-pid-lock", Err: mapFsioErr(rErr)}
		}
		hPID, hHost, parsed := ParsePIDRecord(raw)
		if isPIDRecordStale(info, parsed, hPID, hHost, opts) {
			absentOrStale, latestPID, latestHost, sErr := confirmOrClearStalePIDLock(ctx, pidPath, opts)
			if sErr != nil {
				return sErr
			}
			if absentOrStale {
				return nil
			}
			hPID, hHost = latestPID, latestHost
		}
		ok, wErr := waitLockBackoff(ctx, start, opts.WaitBound, &backoff)
		if wErr != nil {
			return wErr
		}
		if !ok {
			return &LockHeldError{Path: pidPath, HolderPID: hPID, HolderHost: hHost}
		}
	}
}

func confirmOrClearStalePIDLock(ctx context.Context, pidPath string, opts PIDLockOptions) (bool, int, string, error) {
	guard, gErr := AcquirePath(ctx, LockPath(pidPath), AcquireOptions{
		Perm:         opts.Perm,
		BaseMode:     0o666,
		CompanionPID: opts.CompanionPID,
	})
	if gErr != nil {
		if errors.Is(gErr, ErrLockHeld) {
			hPID, hHost, exists, rErr := readExistingHolderChecked(pidPath)
			if rErr != nil {
				return false, 0, "", &StorageFailureError{Path: pidPath, Op: "inspect-pid-lock", Err: mapFsioErr(rErr)}
			}
			if !exists {
				return true, 0, "", nil
			}
			return false, hPID, hHost, nil
		}
		return false, 0, "", gErr
	}
	defer func() { _ = guard.Close() }()

	info, pidID, raw, rErr := readRegularNoFollowWithIdentity(pidPath)
	if errors.Is(rErr, os.ErrNotExist) {
		return true, 0, "", guard.Rollback()
	}
	if rErr != nil {
		return false, 0, "", combineStorageAndCleanup(pidPath, "read-pid-lock", rErr, guard.Rollback())
	}
	hPID, hHost, parsed := ParsePIDRecord(raw)
	if !isPIDRecordStale(info, parsed, hPID, hHost, opts) {
		if cErr := guard.Rollback(); cErr != nil {
			return false, 0, "", cErr
		}
		return false, hPID, hHost, nil
	}
	if isLocalDeadPID(parsed, hPID, hHost, opts) {
		uErr := cleanupOwnedFile(pidPath, nil, pidID)
		rbErr := guard.Rollback()
		if uErr != nil {
			return false, 0, "", combineStorageAndCleanup(pidPath, "unlink-stale-pid-lock", uErr, rbErr)
		}
		if rbErr != nil {
			return false, 0, "", rbErr
		}
		if sErr := fsio.SyncDir(filepath.Dir(pidPath)); sErr != nil {
			return false, 0, "", &OutcomeUnknownError{Path: pidPath, RenameCompleted: true, Err: sErr}
		}
		return true, 0, "", nil
	}
	if rbErr := guard.Rollback(); rbErr != nil {
		return false, 0, "", rbErr
	}
	return true, 0, "", nil
}

func readRegularNoFollowWithIdentity(path string) (os.FileInfo, fsio.FileIdentity, []byte, error) {
	f, err := fsio.OpenRegularNoFollow(path)
	if err != nil {
		return nil, fsio.FileIdentity{}, nil, err
	}
	defer func() { _ = f.Close() }()
	info, id, err := fsio.StatFileWithIdentity(f)
	if err != nil {
		return nil, fsio.FileIdentity{}, nil, err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, fsio.FileIdentity{}, nil, err
	}
	return info, id, raw, nil
}

func readExistingHolderChecked(pidPath string) (int, string, bool, error) {
	_, raw, err := fsio.ReadRegularNoFollow(pidPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, "", false, nil
		}
		return 0, "", false, err
	}
	pid, host, _ := ParsePIDRecord(raw)
	return pid, host, true, nil
}

// Path returns the path of the PID lock file.
func (p *PIDLock) Path() string { return p.path }

// PID returns the owner PID recorded in p.
func (p *PIDLock) PID() int { return p.pid }

// Hostname returns the owner hostname recorded in p.
func (p *PIDLock) Hostname() string { return p.host }

// Valid reports whether p has not been released and pidPath on disk still has
// the exact inode and payload created by p.
func (p *PIDLock) Valid() bool {
	p.mu.Lock()
	released, id, expected, path := p.released, p.identity, p.content, p.path
	p.mu.Unlock()
	if released {
		return false
	}
	if cur, err := fsio.IdentityOfPathLstat(path); err != nil || !id.SameAs(cur) {
		return false
	}
	_, data, err := fsio.ReadRegularNoFollow(path)
	return err == nil && bytes.Equal(data, expected)
}

// Release removes the PID lock file if and only if it still refers to the inode
// created by p.
func (p *PIDLock) Release() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return nil
	}
	p.released = true
	f := p.file
	p.file = nil
	return cleanupOwnedFile(p.path, f, p.identity)
}

// Close aliases Release.
func (p *PIDLock) Close() error { return p.Release() }
