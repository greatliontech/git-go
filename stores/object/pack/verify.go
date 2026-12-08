package objpack

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

// VerifyPhysical verifies the physical integrity of all packfiles and sidecars
// in s using default verification options.
func (s *Store) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	return s.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{})
}

// VerifyPhysicalWithOptions verifies the physical integrity of all packfiles and
// sidecars in s using opts.
func (s *Store) VerifyPhysicalWithOptions(ctx context.Context, opts object.VerifyOptions) (object.VerifyReport, error) {
	var report object.VerifyReport
	if err := checkContext(ctx); err != nil {
		return report, err
	}
	if err := s.checkClosed(); err != nil {
		return report, err
	}
	if s.tree != nil {
		entries, err := s.tree.ReadDir(ctx, "")
		if err != nil {
			if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
				return report, nil
			}
			return report, translatePackTreeErr("", err)
		}
		stems := make(map[string]bool)
		for _, ent := range entries {
			if ent.Kind != filetree.KindDirectory {
				if stem, _, _, ok := ParsePackFilename(s.format, ent.Name); ok {
					stems[stem] = true
				}
			}
		}
		sortedStems := make([]string, 0, len(stems))
		for stem := range stems {
			sortedStems = append(sortedStems, stem)
		}
		slices.Sort(sortedStems)
		for _, stem := range sortedStems {
			if err := checkContext(ctx); err != nil {
				return report, err
			}
			packPath, idxPath := stem+".pack", stem+".idx"
			report.CheckedPacks = append(report.CheckedPacks, packPath)
			if err := VerifyTreePackfilePhysicalWithOptions(ctx, s.tree, s.format, stem, packPath, idxPath, &report, opts); err != nil {
				return report, err
			}
		}
		return report, nil
	}
	dir := s.PackDir()
	if dir == "" {
		return report, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return report, nil
		}
		return report, &object.StorageFailureError{Location: dir, Cause: err}
	}
	stems := make(map[string]bool)
	for _, ent := range entries {
		if !ent.IsDir() {
			if stem, _, _, ok := ParsePackFilename(s.format, ent.Name()); ok {
				stems[stem] = true
			}
		}
	}
	sortedStems := make([]string, 0, len(stems))
	for stem := range stems {
		sortedStems = append(sortedStems, stem)
	}
	slices.Sort(sortedStems)
	for _, stem := range sortedStems {
		if err := checkContext(ctx); err != nil {
			return report, err
		}
		packPath, idxPath := filepath.Join(dir, stem+".pack"), filepath.Join(dir, stem+".idx")
		report.CheckedPacks = append(report.CheckedPacks, packPath)
		if err := VerifyPackfilePhysicalWithOptions(ctx, s.format, stem, packPath, idxPath, &report, opts); err != nil {
			return report, err
		}
	}
	return report, nil
}

// VerifyPackfilePhysical verifies one on-disk `.pack`/`.idx` stem and its
// optional sidecars using default verification options.
func VerifyPackfilePhysical(ctx context.Context, format object.Format, stem, packPath, idxPath string, report *object.VerifyReport) error {
	return VerifyPackfilePhysicalWithOptions(ctx, format, stem, packPath, idxPath, report, object.VerifyOptions{})
}

func nonNilBytes(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// VerifyPackfilePhysicalWithOptions verifies one on-disk `.pack`/`.idx` stem and
// its optional sidecars using opts, appending findings to report.
func VerifyPackfilePhysicalWithOptions(ctx context.Context, format object.Format, stem, packPath, idxPath string, report *object.VerifyReport, opts object.VerifyOptions) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	in := pack.ReaderAtVerifyInput{Stem: stem, PackPath: packPath, IdxPath: idxPath}
	if _, idxBytes, err := fsio.ReadNonDir(idxPath); err == nil {
		in.IdxBytes = nonNilBytes(idxBytes)
	} else if !errors.Is(err, os.ErrNotExist) {
		return &object.StorageFailureError{Location: idxPath, Cause: err}
	}
	if in.IdxBytes != nil {
		f, err := fsio.OpenSharedRead(packPath)
		if err == nil {
			defer func() { _ = f.Close() }()
			fi, sErr := f.Stat()
			if sErr != nil {
				return &object.StorageFailureError{Location: packPath, Cause: sErr}
			}
			in.Pack, in.PackSize = f, fi.Size()
		} else if !errors.Is(err, os.ErrNotExist) {
			return &object.StorageFailureError{Location: packPath, Cause: err}
		}
	}
	if in.IdxBytes != nil && in.Pack != nil {
		stemPath := strings.TrimSuffix(packPath, ".pack")
		if _, revBytes, err := fsio.ReadNonDir(stemPath + ".rev"); err == nil {
			in.RevBytes = nonNilBytes(revBytes)
		} else if !errors.Is(err, os.ErrNotExist) {
			return &object.StorageFailureError{Location: stemPath + ".rev", Cause: err}
		}
		if _, mtBytes, err := fsio.ReadNonDir(stemPath + ".mtimes"); err == nil {
			in.MtimesBytes = nonNilBytes(mtBytes)
		} else if !errors.Is(err, os.ErrNotExist) {
			return &object.StorageFailureError{Location: stemPath + ".mtimes", Cause: err}
		}
	}
	return pack.VerifyPackReaderAtWithOptions(ctx, format, in, report, opts)
}

// VerifyTreePackfilePhysicalWithOptions verifies one `.pack`/`.idx` stem and its
// optional sidecars inside tree using opts, appending findings to report.
func VerifyTreePackfilePhysicalWithOptions(ctx context.Context, tree filetree.Reader, format object.Format, stem, packPath, idxPath string, report *object.VerifyReport, opts object.VerifyOptions) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if tree == nil {
		return &object.StorageFailureError{Cause: errors.New("nil filetree.Reader in VerifyTreePackfilePhysicalWithOptions")}
	}
	in := pack.ReaderAtVerifyInput{Stem: stem, PackPath: packPath, IdxPath: idxPath}
	if idxBytes, err := tree.ReadFile(ctx, idxPath); err == nil {
		in.IdxBytes = nonNilBytes(idxBytes)
	} else if !errors.Is(err, filetree.ErrNoEntry) && !errors.Is(err, os.ErrNotExist) {
		return translatePackTreeErr(idxPath, err)
	}
	if in.IdxBytes != nil {
		packStat, sErr := tree.Lstat(ctx, packPath)
		if sErr == nil {
			rc, oErr := tree.Open(ctx, packPath)
			if oErr != nil {
				if !errors.Is(oErr, filetree.ErrNoEntry) && !errors.Is(oErr, os.ErrNotExist) {
					return translatePackTreeErr(packPath, oErr)
				}
			} else if ra, ok := rc.(io.ReaderAt); ok {
				defer func() { _ = rc.Close() }()
				in.Pack, in.PackSize = ra, int64(packStat.Size)
			} else {
				packBytes, rErr := io.ReadAll(rc)
				_ = rc.Close()
				if rErr != nil {
					return translatePackTreeErr(packPath, rErr)
				}
				in.Pack, in.PackSize = bytes.NewReader(packBytes), int64(len(packBytes))
			}
		} else if !errors.Is(sErr, filetree.ErrNoEntry) && !errors.Is(sErr, os.ErrNotExist) {
			return translatePackTreeErr(packPath, sErr)
		}
	}
	if in.IdxBytes != nil && in.Pack != nil {
		stemPath := strings.TrimSuffix(packPath, ".pack")
		if revBytes, err := tree.ReadFile(ctx, stemPath+".rev"); err == nil {
			in.RevBytes = nonNilBytes(revBytes)
		} else if !errors.Is(err, filetree.ErrNoEntry) && !errors.Is(err, os.ErrNotExist) {
			return translatePackTreeErr(stemPath+".rev", err)
		}
		if mtBytes, err := tree.ReadFile(ctx, stemPath+".mtimes"); err == nil {
			in.MtimesBytes = nonNilBytes(mtBytes)
		} else if !errors.Is(err, filetree.ErrNoEntry) && !errors.Is(err, os.ErrNotExist) {
			return translatePackTreeErr(stemPath+".mtimes", err)
		}
	}
	return pack.VerifyPackReaderAtWithOptions(ctx, format, in, report, opts)
}
