package repo

import (
	"slices"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/settings"
)

// BranchAndSortConfig holds translated `branch.autoSetupMerge`,
// `branch.autoSetupRebase`, `branch.<name>.deleteMerged`, `branch.sort`,
// `tag.sort`, and `versionsort.suffix` / `versionsort.prereleaseSuffix`
// settings.
type BranchAndSortConfig struct {
	AutoSetupMerge              settings.AutoMergePolicy
	AutoSetupRebase             settings.AutoRebasePolicy
	BranchSort                  []settings.SortKey
	TagSort                     []settings.SortKey
	VersionSortSuffixes         []string
	IgnoredDeprecatedPrerelease bool
	DeleteMergedOptOut          map[string]bool
}

// DefaultBranchAndSortConfig returns standard defaults ([settings.AutoMergeTrue],
// [settings.AutoRebaseNever]).
func DefaultBranchAndSortConfig() BranchAndSortConfig {
	return BranchAndSortConfig{
		AutoSetupMerge:  settings.AutoMergeTrue,
		AutoSetupRebase: settings.AutoRebaseNever,
	}
}

// TranslateBranchAndSortConfig translates `branch.autoSetupMerge`,
// `branch.autoSetupRebase`, `branch.<name>.deleteMerged`, `branch.sort`,
// `tag.sort`, and `versionsort.suffix` (falling back to
// `versionsort.prereleaseSuffix` when `versionsort.suffix` is unset) from view.
func TranslateBranchAndSortConfig(view *config.View) (BranchAndSortConfig, error) {
	out := DefaultBranchAndSortConfig()
	if view == nil {
		return out, nil
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("branch", "", "autoSetupMerge"), config.SelectAllValues()); err != nil {
		return BranchAndSortConfig{}, err
	} else if ok {
		m, valid := settings.ParseAutoMergePolicy(entry.Value, entry.Valueless)
		if !valid || m == settings.AutoMergeDefault {
			return BranchAndSortConfig{}, &config.ConversionError{
				Key:    entry.Key,
				Type:   "branch.autoSetupMerge",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: "invalid branch.autoSetupMerge (want boolean, always, inherit, or simple)",
			}
		}
		out.AutoSetupMerge = m
	}

	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("branch", "", "autoSetupRebase"), config.SelectAllValues()); err != nil {
		return BranchAndSortConfig{}, err
	} else if ok {
		m, valid := settings.ParseAutoRebasePolicy(entry.Value, entry.Valueless)
		if !valid || m == settings.AutoRebaseDefault {
			return BranchAndSortConfig{}, &config.ConversionError{
				Key:    entry.Key,
				Type:   "branch.autoSetupRebase",
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: "invalid branch.autoSetupRebase (want never, local, remote, or always)",
			}
		}
		out.AutoSetupRebase = m
	}

	branchSort, err := translateSortKeyEntries(view, config.MustNewKey("branch", "", "sort"), "branch.sort")
	if err != nil {
		return BranchAndSortConfig{}, err
	}
	out.BranchSort = branchSort

	tagSort, err := translateSortKeyEntries(view, config.MustNewKey("tag", "", "sort"), "tag.sort")
	if err != nil {
		return BranchAndSortConfig{}, err
	}
	out.TagSort = tagSort

	newSuffixes, _, err := config.LookupAllEffective(*view, config.MustNewKey("versionsort", "", "suffix"), config.SelectAllValues())
	if err != nil {
		return BranchAndSortConfig{}, err
	}
	oldSuffixes, _, err := config.LookupAllEffective(*view, config.MustNewKey("versionsort", "", "prereleaseSuffix"), config.SelectAllValues())
	if err != nil {
		return BranchAndSortConfig{}, err
	}
	if len(newSuffixes) > 0 && len(oldSuffixes) > 0 {
		out.IgnoredDeprecatedPrerelease = true
	}
	chosenSuffixEntries := newSuffixes
	if len(chosenSuffixEntries) == 0 {
		chosenSuffixEntries = oldSuffixes
	}
	if len(chosenSuffixEntries) > 0 {
		out.VersionSortSuffixes = make([]string, 0, len(chosenSuffixEntries))
		for _, e := range chosenSuffixEntries {
			s, sErr := e.StringValue()
			if sErr != nil {
				return BranchAndSortConfig{}, sErr
			}
			out.VersionSortSuffixes = append(out.VersionSortSuffixes, s)
		}
	}

	entries, _ := view.Entries()
	optOut := make(map[string]bool)
	for _, entry := range entries {
		if entry.Key.Section() != "branch" || !entry.Key.HasSubsection() || entry.Key.Name() != "deletemerged" {
			continue
		}
		b, bErr := entry.Bool()
		if bErr != nil {
			return BranchAndSortConfig{}, bErr
		}
		if !b {
			optOut[entry.Key.Subsection()] = true
		} else {
			delete(optOut, entry.Key.Subsection())
		}
	}
	if len(optOut) > 0 {
		out.DeleteMergedOptOut = optOut
	}
	out.VersionSortSuffixes = slices.Clone(out.VersionSortSuffixes)
	return out, nil
}

func translateSortKeyEntries(view *config.View, key config.Key, typeName string) ([]settings.SortKey, error) {
	entries, _, err := config.LookupAllEffective(*view, key, config.SelectAllValues())
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	var keys []settings.SortKey
	for _, entry := range entries {
		val, sErr := entry.StringValue()
		if sErr != nil {
			return nil, sErr
		}
		if val == "" {
			keys = nil
			continue
		}
		sk, valid := settings.ParseSortSpec(val)
		if !valid {
			return nil, &config.ConversionError{
				Key:    entry.Key,
				Type:   typeName,
				Value:  entry.Value,
				Origin: entry.Origin,
				Detail: "invalid " + typeName + " (unsupported reference sort key)",
			}
		}
		keys = append(keys, sk)
	}
	slices.Reverse(keys)
	return keys, nil
}
