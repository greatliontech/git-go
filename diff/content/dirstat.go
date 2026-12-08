package content

import (
	"context"
	"fmt"
	"math/bits"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/diff"
)

// DirstatMode identifies how directory damage is measured in --dirstat.
type DirstatMode uint8

const (
	// DirstatChanges measures damage using similarity-spectrum byte changes
	// (`(old_size - copied) + added`, minimum 1 when IDs differ).
	DirstatChanges DirstatMode = iota
	// DirstatLines measures damage using diffstat added + deleted line counts
	// (or `ceil((old_size + new_size) / 64)` for binary entries).
	DirstatLines
	// DirstatFiles counts 1 unit of damage per changed file with unequal IDs.
	DirstatFiles
)

// String returns the canonical Git parameter name for m.
func (m DirstatMode) String() string {
	switch m {
	case DirstatChanges:
		return "changes"
	case DirstatLines:
		return "lines"
	case DirstatFiles:
		return "files"
	default:
		return fmt.Sprintf("DirstatMode(%d)", uint8(m))
	}
}

// DefaultDirstatPermille is Git's default --dirstat cut-off in permille (30
// permille = 3.0%).
const DefaultDirstatPermille = 30

// DirstatOptions configures directory-stat calculation. Zero Permille means a
// literal 0‰ cut-off; use DefaultDirstatOptions for Git's standard 30‰ (3%)
// default.
type DirstatOptions struct {
	Mode             DirstatMode
	Cumulative       bool
	Permille         int
	Source           diff.ContentSource
	Content          Options
	InboundConverter diff.InboundConverter
	WorktreeOldSide  bool
	WorktreeNewSide  bool
}

// DefaultDirstatOptions returns DirstatOptions populated with Git's default
// changes mode, non-cumulative rollup, 30‰ (3%) cut-off, and standard content
// options.
func DefaultDirstatOptions() DirstatOptions {
	return DirstatOptions{
		Mode:     DirstatChanges,
		Permille: DefaultDirstatPermille,
		Content:  DefaultOptions(),
	}
}

// DirstatEntry represents one directory damage entry in --dirstat calculation.
type DirstatEntry struct {
	Directory string
	Permille  int
	Damage    uint64
}

// ValidateDirstatOptions validates typed DirstatOptions.
func ValidateDirstatOptions(opts DirstatOptions) error {
	switch opts.Mode {
	case DirstatChanges, DirstatLines, DirstatFiles:
	default:
		return &InvalidStatOptionsError{
			Option: "DirstatOptions.Mode",
			Value:  opts.Mode.String(),
			Reason: "unknown dirstat mode",
		}
	}
	if opts.Permille < 0 || opts.Permille > 1000 {
		return &InvalidStatOptionsError{
			Option: "DirstatOptions.Permille",
			Value:  strconv.Itoa(opts.Permille),
			Reason: "dirstat permille cut-off must be in [0, 1000]",
		}
	}
	return nil
}

type dirstatFile struct {
	name    string
	changed uint64
}

// ComputeDirstat computes directory damage entries for pairs under opts.
func ComputeDirstat(ctx context.Context, pairs []diff.TreeDifference, opts DirstatOptions) ([]DirstatEntry, error) {
	if ctx == nil {
		panic("content: nil context.Context in ComputeDirstat is misuse")
	}
	if err := ValidateDirstatOptions(opts); err != nil {
		return nil, err
	}
	if _, err := validateStatInputs(ctx, pairs, opts.Content, opts.Source); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if opts.Mode == DirstatLines {
		statSummary, err := ComputeStat(ctx, pairs, StatOptions{
			Source:           opts.Source,
			Content:          opts.Content,
			InboundConverter: opts.InboundConverter,
			WorktreeOldSide:  opts.WorktreeOldSide,
			WorktreeNewSide:  opts.WorktreeNewSide,
		})
		if err != nil {
			return nil, err
		}
		return ComputeDirstatFromStat(statSummary, opts)
	}

	contentOpts := opts.Content
	contentOpts.ForceText = false
	contentOpts.AllowTextconv = false

	statLoadOpts := SideLoadOptions{
		Source:           opts.Source,
		Content:          contentOpts,
		InboundConverter: opts.InboundConverter,
	}
	oldStatLoadOpts := statLoadOpts
	oldStatLoadOpts.WorktreeSide = opts.WorktreeOldSide
	newStatLoadOpts := statLoadOpts
	newStatLoadOpts.WorktreeSide = opts.WorktreeNewSide

	oldChangesLoadOpts := oldStatLoadOpts
	oldChangesLoadOpts.ForceReadBinary = true
	newChangesLoadOpts := newStatLoadOpts
	newChangesLoadOpts.ForceReadBinary = true

	var files []dirstatFile
	var totalChanged uint64

	for _, p := range pairs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if p.Status == diff.StatusUnmerged || (!p.Old.Present && !p.New.Present) {
			continue
		}

		name := p.New.Path
		if !p.New.Present || name == "" {
			name = p.Old.Path
		}

		var damage uint64
		if p.Old.Present && p.New.Present && p.Old.ID.IsSet() && !p.Old.ID.IsAbsent() && p.Old.ID == p.New.ID {
			damage = 0
		} else if opts.Mode == DirstatFiles {
			damage = 1
		} else {
			if p.Old.Present && p.New.Present {
				oldProf, err := ResolveSideProfile(ctx, contentOpts.Profiles, p.Old.Path)
				if err != nil {
					return nil, err
				}
				newProf := oldProf
				if p.New.Path != p.Old.Path {
					newProf, err = ResolveSideProfile(ctx, contentOpts.Profiles, p.New.Path)
					if err != nil {
						return nil, err
					}
				}
				oldLoaded, err := loadStatSide(ctx, false, p.Old, PathProfile{Binary: diff.BinaryBinary}, oldChangesLoadOpts)
				if err != nil {
					return nil, err
				}
				newLoaded, err := loadStatSide(ctx, true, p.New, PathProfile{Binary: diff.BinaryBinary}, newChangesLoadOpts)
				if err != nil {
					return nil, err
				}
				oldBin, err := diff.ClassifyScoringBinaryWithClassifier(ctx, p.Old.Path, oldLoaded.RawBytes, diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
					return oldProf.Binary, nil
				}), contentOpts.BinaryClassifier)
				if err != nil {
					return nil, err
				}
				newBin, err := diff.ClassifyScoringBinaryWithClassifier(ctx, p.New.Path, newLoaded.RawBytes, diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
					return newProf.Binary, nil
				}), contentOpts.BinaryClassifier)
				if err != nil {
					return nil, err
				}
				oldSpec := diff.ComputeSpectrum(oldLoaded.RawBytes, oldBin)
				newSpec := diff.ComputeSpectrum(newLoaded.RawBytes, newBin)
				sharedBytes, addedBytes := diff.CompareSpectrums(oldSpec, newSpec)
				oldSize := uint64(len(oldLoaded.RawBytes))
				if sharedBytes > oldSize {
					sharedBytes = oldSize
				}
				damage = (oldSize - sharedBytes) + addedBytes
			} else if p.Old.Present {
				load := oldStatLoadOpts
				if opts.WorktreeOldSide && opts.InboundConverter != nil {
					load = oldChangesLoadOpts
				}
				oldLoaded, err := loadStatSide(ctx, false, p.Old, PathProfile{Binary: diff.BinaryBinary}, load)
				if err != nil {
					return nil, err
				}
				damage = oldLoaded.Size
			} else if p.New.Present {
				load := newStatLoadOpts
				if opts.WorktreeNewSide && opts.InboundConverter != nil {
					load = newChangesLoadOpts
				}
				newLoaded, err := loadStatSide(ctx, true, p.New, PathProfile{Binary: diff.BinaryBinary}, load)
				if err != nil {
					return nil, err
				}
				damage = newLoaded.Size
			}
			if damage == 0 {
				damage = 1
			}
		}

		files = append(files, dirstatFile{
			name:    name,
			changed: damage,
		})
		totalChanged += damage
	}

	return aggregateDirstat(files, totalChanged, opts.Permille, opts.Cumulative), nil
}

// ComputeDirstatFromStat computes line-mode directory damage entries from an
// already-computed StatSummary.
func ComputeDirstatFromStat(stat StatSummary, opts DirstatOptions) ([]DirstatEntry, error) {
	if err := ValidateDirstatOptions(opts); err != nil {
		return nil, err
	}
	if len(stat.Entries) == 0 {
		return nil, nil
	}

	files := make([]dirstatFile, 0, len(stat.Entries))
	var totalChanged uint64
	for _, file := range stat.Entries {
		damage := file.Added + file.Deleted
		if file.IsBinary && damage > 0 {
			damage = (damage-1)/64 + 1
		}
		name := file.NewPath
		if name == "" {
			name = file.OldPath
		}
		files = append(files, dirstatFile{
			name:    name,
			changed: damage,
		})
		totalChanged += damage
	}

	return aggregateDirstat(files, totalChanged, opts.Permille, opts.Cumulative), nil
}

type dirStatNode struct {
	directDamage  uint64
	hasDirectFile bool
	children      map[string]*dirStatNode // keys include trailing "/" for unsigned-byte order
}

func aggregateDirstat(files []dirstatFile, totalChanged uint64, permilleCutoff int, cumulative bool) []DirstatEntry {
	if totalChanged == 0 || len(files) == 0 {
		return nil
	}

	root := &dirStatNode{}
	for _, f := range files {
		cur := root
		rem := f.name
		for {
			slash := strings.IndexByte(rem, '/')
			if slash < 0 {
				break
			}
			seg := rem[:slash+1]
			if cur.children == nil {
				cur.children = make(map[string]*dirStatNode)
			}
			next := cur.children[seg]
			if next == nil {
				next = &dirStatNode{}
				cur.children[seg] = next
			}
			cur = next
			rem = rem[slash+1:]
		}
		cur.directDamage += f.changed
		cur.hasDirectFile = true
	}

	var out []DirstatEntry
	rollupDirstat(root, "", totalChanged, permilleCutoff, cumulative, &out)
	return out
}

func rollupDirstat(
	node *dirStatNode,
	prefix string,
	totalChanged uint64,
	permilleCutoff int,
	cumulative bool,
	out *[]DirstatEntry,
) uint64 {
	sum := node.directDamage
	if len(node.children) > 0 {
		segs := make([]string, 0, len(node.children))
		for seg := range node.children {
			segs = append(segs, seg)
		}
		// Keys carry their trailing "/", so lexicographic sorting matches
		// unsigned-byte full-path order even when one name prefixes another
		// (e.g. "a-b/" before "a/").
		slices.Sort(segs)
		for _, seg := range segs {
			sum += rollupDirstat(node.children[seg], prefix+seg, totalChanged, permilleCutoff, cumulative, out)
		}
	}

	// Suppress intermediate directories whose entries all belong to one child
	// subdirectory; emit all other non-root directories reaching permilleCutoff.
	singleChildOnly := !node.hasDirectFile && len(node.children) == 1
	if prefix != "" && !singleChildOnly && sum > 0 {
		permille := 1000
		if sum < totalChanged {
			hi, lo := bits.Mul64(sum, 1000)
			q, _ := bits.Div64(hi, lo, totalChanged)
			permille = int(q)
		}
		if permille >= permilleCutoff {
			*out = append(*out, DirstatEntry{
				Directory: prefix,
				Permille:  permille,
				Damage:    sum,
			})
			if !cumulative {
				return 0
			}
		}
	}
	return sum
}
