package repo

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

// CommitGraphConfig holds the resolved commit-graph reader, writer, and
// maintenance settings translated from configuration keys.
//
// Zero-value fields hold literal Go zero values; call
// [DefaultCommitGraphConfig] or [TranslateCommitGraphConfig] for standard
// configuration defaults.
type CommitGraphConfig struct {
	Enabled           bool
	GCWrite           bool
	FetchWrite        bool
	GenerationVersion int
	ChangedPaths      commitgraph.ChangedPathsMode
	ReadBloomVersion  commitgraph.BloomHashVersion
	DisableReadBloom  bool
	WriteBloomVersion commitgraph.BloomHashVersion
	MaxNewFilters     int
}

// DefaultCommitGraphConfig returns [CommitGraphConfig] initialized with
// standard defaults: commit-graph reading and GC writing enabled, fetch writing
// disabled, generation version 2, inherited changed-path and Bloom hash version
// settings, and unlimited new filters (-1).
func DefaultCommitGraphConfig() CommitGraphConfig {
	return CommitGraphConfig{
		Enabled:           true,
		GCWrite:           true,
		FetchWrite:        false,
		GenerationVersion: 2,
		ChangedPaths:      commitgraph.ChangedPathsInherit,
		ReadBloomVersion:  commitgraph.BloomVersionInherit,
		DisableReadBloom:  false,
		WriteBloomVersion: commitgraph.BloomVersionInherit,
		MaxNewFilters:     -1,
	}
}

// DisableCorrectedDate reports whether generation-data v2 corrected committer
// dates should be disabled when reading a commit-graph (`GenerationVersion < 2`).
func (c CommitGraphConfig) DisableCorrectedDate() bool {
	return c.GenerationVersion < 2
}

// DisableGenerationData reports whether generation-data v2 chunks (`GDA2`/`GDO2`)
// should be omitted when writing a commit-graph (`GenerationVersion != 2`).
func (c CommitGraphConfig) DisableGenerationData() bool {
	return c.GenerationVersion != 2
}

// ApplyToReaderOptions returns opts with c's Bloom and corrected-date reader
// settings applied.
func (c CommitGraphConfig) ApplyToReaderOptions(opts commitgraph.ReaderOptions) commitgraph.ReaderOptions {
	opts.BloomVersion = c.ReadBloomVersion
	opts.DisableBloom = c.DisableReadBloom
	opts.DisableCorrectedDate = c.DisableCorrectedDate()
	return opts
}

// ApplyToWriteOptions returns opts with c's changed-path, Bloom hash version,
// new-filter cap, and generation-data writer settings applied.
func (c CommitGraphConfig) ApplyToWriteOptions(opts commitgraph.WriteOptions) commitgraph.WriteOptions {
	opts.ChangedPaths = c.ChangedPaths
	opts.BloomHashVersion = c.WriteBloomVersion
	opts.MaxNewFilters = c.MaxNewFilters
	opts.DisableGenerationData = c.DisableGenerationData()
	return opts
}

// CommitGraphOverrides supplies optional explicit caller overrides to
// [TranslateCommitGraphConfigWithOverrides].
type CommitGraphOverrides struct {
	Enabled           opt.Toggle
	GCWrite           opt.Toggle
	FetchWrite        opt.Toggle
	GenerationVersion opt.Val[int]
	ChangedPaths      opt.Val[commitgraph.ChangedPathsMode]
	ReadBloomVersion  opt.Val[commitgraph.BloomHashVersion]
	DisableReadBloom  opt.Toggle
	WriteBloomVersion opt.Val[commitgraph.BloomHashVersion]
	MaxNewFilters     opt.Val[int]
}

// DefaultCommitGraphOverrides returns baseline zero-value [CommitGraphOverrides].
func DefaultCommitGraphOverrides() CommitGraphOverrides {
	return CommitGraphOverrides{}
}

// TranslateCommitGraphConfig translates `core.commitGraph`,
// `gc.writeCommitGraph`, `fetch.writeCommitGraph`,
// `commitGraph.generationVersion`, `commitGraph.changedPaths`,
// `commitGraph.readChangedPaths`, `commitGraph.changedPathsVersion`, and
// `commitGraph.maxNewFilters` from view into [CommitGraphConfig].
func TranslateCommitGraphConfig(view *config.View) (CommitGraphConfig, error) {
	return TranslateCommitGraphConfigWithOverrides(view, CommitGraphOverrides{})
}

// TranslateCommitGraphConfigWithOverrides translates commit-graph configuration
// keys from view and applies any explicit fields selected in overrides,
// validating explicit override values as well as configuration values.
func TranslateCommitGraphConfigWithOverrides(
	view *config.View,
	overrides CommitGraphOverrides,
) (CommitGraphConfig, error) {
	out := DefaultCommitGraphConfig()

	if v, ok := overrides.Enabled.Get(); ok {
		out.Enabled = v
	} else if view != nil {
		b, ok, err := lookupBoolKey(view, "core", "commitGraph")
		if err != nil {
			return CommitGraphConfig{}, err
		}
		if ok {
			out.Enabled = b
		}
	}

	if v, ok := overrides.GCWrite.Get(); ok {
		out.GCWrite = v
	} else if view != nil {
		b, ok, err := lookupBoolKey(view, "gc", "writeCommitGraph")
		if err != nil {
			return CommitGraphConfig{}, err
		}
		if ok {
			out.GCWrite = b
		}
	}

	if v, ok := overrides.FetchWrite.Get(); ok {
		out.FetchWrite = v
	} else if view != nil {
		b, ok, err := lookupBoolKey(view, "fetch", "writeCommitGraph")
		if err != nil {
			return CommitGraphConfig{}, err
		}
		if ok {
			out.FetchWrite = b
		}
	}

	if genVer, ok := overrides.GenerationVersion.Get(); ok {
		if genVer != 1 && genVer != 2 {
			return CommitGraphConfig{}, &commitgraph.InvalidOptionsError{
				Option: "GenerationVersion",
				Value:  fmt.Sprintf("%d", genVer),
				Reason: fmt.Sprintf("commitGraph.generationVersion must be 1 or 2 (got %d)", genVer),
			}
		}
		out.GenerationVersion = genVer
	} else if view != nil {
		key := config.MustNewKey("commitGraph", "", "generationVersion")
		entry, ok, _, err := config.LookupEffective(*view, key, config.SelectAllValues())
		if err != nil {
			return CommitGraphConfig{}, err
		}
		if ok {
			v, convErr := entry.Int32()
			if convErr != nil {
				return CommitGraphConfig{}, wrapCommitGraphOptionConversionError(
					entry,
					"commitGraph.generationVersion",
					convErr.Error(),
					convErr,
				)
			}
			if v != 1 && v != 2 {
				reason := fmt.Sprintf("commitGraph.generationVersion must be 1 or 2 (got %d)", v)
				return CommitGraphConfig{}, wrapCommitGraphOptionConversionError(
					entry,
					"commitGraph.generationVersion",
					reason,
					nil,
				)
			}
			out.GenerationVersion = int(v)
		}
	}

	if cpMode, ok := overrides.ChangedPaths.Get(); ok {
		if !cpMode.Valid() {
			return CommitGraphConfig{}, &commitgraph.InvalidOptionsError{
				Option: "ChangedPaths",
				Value:  fmt.Sprintf("%d", cpMode),
				Reason: "unknown changed-paths mode",
			}
		}
		out.ChangedPaths = cpMode
	} else if view != nil {
		b, ok, err := lookupBoolKey(view, "commitGraph", "changedPaths")
		if err != nil {
			return CommitGraphConfig{}, err
		}
		if ok && b {
			out.ChangedPaths = commitgraph.ChangedPathsEnabled
		} else {
			out.ChangedPaths = commitgraph.ChangedPathsInherit
		}
	}

	needBloomConfig := !(overrides.ReadBloomVersion.IsSet() && overrides.DisableReadBloom.IsSet() && overrides.WriteBloomVersion.IsSet())
	if needBloomConfig && view != nil {
		readChangedPaths := true
		if b, ok, err := lookupBoolKey(view, "commitGraph", "readChangedPaths"); err != nil {
			return CommitGraphConfig{}, err
		} else if ok {
			readChangedPaths = b
		}

		changedPathsVersion := int32(-1)
		if !readChangedPaths {
			changedPathsVersion = 0
		}

		cpvKey := config.MustNewKey("commitGraph", "", "changedPathsVersion")
		entry, ok, _, err := config.LookupEffective(*view, cpvKey, config.SelectAllValues())
		if err != nil {
			return CommitGraphConfig{}, err
		}
		if ok {
			v, convErr := entry.Int32()
			if convErr != nil {
				return CommitGraphConfig{}, wrapCommitGraphOptionConversionError(
					entry,
					"commitGraph.changedPathsVersion",
					convErr.Error(),
					convErr,
				)
			}
			if v < -1 || v > 2 {
				reason := fmt.Sprintf("commitGraph.changedPathsVersion must be in [-1, 2] (got %d)", v)
				return CommitGraphConfig{}, wrapCommitGraphOptionConversionError(
					entry,
					"commitGraph.changedPathsVersion",
					reason,
					nil,
				)
			}
			changedPathsVersion = v
		}

		applyChangedPathsVersion(&out, changedPathsVersion)
	}

	if rbv, ok := overrides.ReadBloomVersion.Get(); ok {
		if !rbv.Valid() {
			return CommitGraphConfig{}, &commitgraph.InvalidOptionsError{
				Option: "ReadBloomVersion",
				Value:  fmt.Sprintf("%d", rbv),
				Reason: "Bloom hash version must be inherit (0), 1, or 2",
			}
		}
		out.ReadBloomVersion = rbv
	}
	if disBloom, ok := overrides.DisableReadBloom.Get(); ok {
		out.DisableReadBloom = disBloom
	}
	if wbv, ok := overrides.WriteBloomVersion.Get(); ok {
		if !wbv.Valid() {
			return CommitGraphConfig{}, &commitgraph.InvalidOptionsError{
				Option: "WriteBloomVersion",
				Value:  fmt.Sprintf("%d", wbv),
				Reason: "Bloom hash version must be inherit (0), 1, or 2",
			}
		}
		out.WriteBloomVersion = wbv
	}

	if maxNew, ok := overrides.MaxNewFilters.Get(); ok {
		out.MaxNewFilters = maxNew
	} else if view != nil {
		key := config.MustNewKey("commitGraph", "", "maxNewFilters")
		entry, ok, _, err := config.LookupEffective(*view, key, config.SelectAllValues())
		if err != nil {
			return CommitGraphConfig{}, err
		}
		if ok {
			v, convErr := entry.Int32()
			if convErr != nil {
				return CommitGraphConfig{}, convErr
			}
			out.MaxNewFilters = int(v)
		}
	}

	return out, nil
}

func applyChangedPathsVersion(out *CommitGraphConfig, version int32) {
	switch version {
	case -1:
		out.DisableReadBloom = false
		out.ReadBloomVersion = commitgraph.BloomVersionInherit
		out.WriteBloomVersion = commitgraph.BloomVersionInherit
	case 0:
		out.DisableReadBloom = true
		out.ReadBloomVersion = commitgraph.BloomVersionInherit
		out.WriteBloomVersion = commitgraph.BloomVersion1
	case 1:
		out.DisableReadBloom = false
		out.ReadBloomVersion = commitgraph.BloomVersion1
		out.WriteBloomVersion = commitgraph.BloomVersion1
	case 2:
		out.DisableReadBloom = false
		out.ReadBloomVersion = commitgraph.BloomVersion2
		out.WriteBloomVersion = commitgraph.BloomVersion2
	}
}

func wrapCommitGraphOptionConversionError(
	entry config.Entry,
	optionName string,
	reason string,
	cause error,
) error {
	val := entry.Value
	if entry.Valueless {
		val = "<valueless>"
	}
	return &config.ConversionError{
		Key:       entry.Key,
		Type:      optionName,
		Value:     entry.Value,
		Valueless: entry.Valueless,
		Origin:    entry.Origin,
		Detail:    reason,
		Err: &commitgraph.InvalidOptionsError{
			Option: optionName,
			Value:  val,
			Reason: reason,
			Cause:  cause,
		},
	}
}

func lookupBoolKey(view *config.View, section, name string) (bool, bool, error) {
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey(section, "", name), config.SelectAllValues())
	if err != nil || !ok {
		return false, false, err
	}
	b, bErr := entry.Bool()
	if bErr != nil {
		return false, false, bErr
	}
	return b, true, nil
}
