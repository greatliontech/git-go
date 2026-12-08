package repo

import (
	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/object"
)

// SwitchConfig holds repository configuration settings translated for
// `porcelain/worktree.Switch`.
type SwitchConfig struct {
	Guess             bool
	DefaultRemote     string
	RecurseSubmodules bool
}

// DefaultSwitchConfig returns Git's default [SwitchConfig] (`Guess: true`).
func DefaultSwitchConfig() SwitchConfig {
	return SwitchConfig{
		Guess: true,
	}
}

// TranslateSwitchConfig translates `checkout.guess`, `checkout.defaultRemote`,
// and `submodule.recurse` from view.
func TranslateSwitchConfig(view *config.View) (SwitchConfig, error) {
	out := DefaultSwitchConfig()
	if view == nil {
		return out, nil
	}
	entries, _ := view.Entries()
	for _, entry := range entries {
		if entry.Key.HasSubsection() {
			continue
		}
		switch entry.Key.Section() {
		case "checkout":
			if entry.Key.Name() == "guess" {
				b, err := entry.Bool()
				if err != nil {
					return SwitchConfig{}, err
				}
				out.Guess = b
			}
		case "submodule":
			if entry.Key.Name() == "recurse" {
				b, err := entry.Bool()
				if err != nil {
					return SwitchConfig{}, err
				}
				out.RecurseSubmodules = b
			}
		}
	}
	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("checkout", "", "defaultRemote"), config.SelectAllValues()); err != nil {
		return SwitchConfig{}, err
	} else if ok {
		v, vErr := entry.StringValue()
		if vErr != nil {
			return SwitchConfig{}, vErr
		}
		out.DefaultRemote = v
	}
	return out, nil
}

// CleanConfig holds repository configuration settings translated for
// `porcelain/worktree.Clean`.
type CleanConfig struct {
	RequireForce bool
}

// DefaultCleanConfig returns Git's default [CleanConfig]
// (`clean.requireForce = true`).
func DefaultCleanConfig() CleanConfig {
	return CleanConfig{
		RequireForce: true,
	}
}

// TranslateCleanConfig translates `clean.requireForce` (default true) from
// view.
func TranslateCleanConfig(view *config.View) (CleanConfig, error) {
	out := DefaultCleanConfig()
	if view == nil {
		return out, nil
	}
	if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("clean", "", "requireForce"), config.SelectAllValues()); err != nil {
		return CleanConfig{}, err
	} else if ok {
		b, bErr := entry.Bool()
		if bErr != nil {
			return CleanConfig{}, bErr
		}
		out.RequireForce = b
	}
	return out, nil
}

// StashConfig holds repository configuration settings translated for
// `porcelain/stash`.
type StashConfig struct {
	RestoreIndex         bool
	ShowStat             bool
	ShowPatch            bool
	ShowIncludeUntracked bool
	AbbrevLen            int
	Abbreviator          object.IDAbbreviator
	CommitEncoding       string
	RerereEnabled        bool
	HasRerereEnabled     bool
	RerereAutoUpdate     bool
}

// DefaultStashConfig returns Git's default [StashConfig]
// (`stash.index = false`, `stash.showStat = true`, `core.abbrev = auto`).
func DefaultStashConfig() StashConfig {
	return StashConfig{
		ShowStat:    true,
		AbbrevLen:   -1,
		Abbreviator: object.UniqueIDAbbreviator(nil, -1, 0, object.SHA1),
	}
}

// TranslateStashConfig translates `stash.index`, `stash.showStat`,
// `stash.showPatch`, `stash.showIncludeUntracked`, `core.abbrev`,
// `i18n.commitEncoding`, `rerere.enabled`, and `rerere.autoUpdate` from view
// for SHA-1.
func TranslateStashConfig(view *config.View) (StashConfig, error) {
	return TranslateStashConfigWithAbbrev(view, nil, 0, object.SHA1)
}

// TranslateStashConfigWithAbbrev translates [StashConfig] from view using
// resolver, approxObjectCount, and format for `core.abbrev`.
func TranslateStashConfigWithAbbrev(
	view *config.View,
	resolver object.PrefixResolver,
	approxObjectCount uint64,
	format object.Format,
) (StashConfig, error) {
	abbreviator, effAbbrev, _, err := TranslateAbbrevConfig(view, resolver, approxObjectCount, format)
	if err != nil {
		return StashConfig{}, err
	}
	out := DefaultStashConfig()
	out.AbbrevLen = effAbbrev
	out.Abbreviator = abbreviator
	if view == nil {
		return out, nil
	}
	entries, _ := view.Entries()
	for _, entry := range entries {
		if entry.Key.HasSubsection() {
			continue
		}
		switch entry.Key.Section() {
		case "stash":
			switch entry.Key.Name() {
			case "index":
				b, err := entry.Bool()
				if err != nil {
					return StashConfig{}, err
				}
				out.RestoreIndex = b
			case "showstat":
				b, err := entry.Bool()
				if err != nil {
					return StashConfig{}, err
				}
				out.ShowStat = b
			case "showpatch":
				b, err := entry.Bool()
				if err != nil {
					return StashConfig{}, err
				}
				out.ShowPatch = b
			case "showincludeuntracked":
				b, err := entry.Bool()
				if err != nil {
					return StashConfig{}, err
				}
				out.ShowIncludeUntracked = b
			}
		case "i18n":
			if entry.Key.Name() == "commitencoding" {
				v, err := entry.StringValue()
				if err != nil {
					return StashConfig{}, err
				}
				out.CommitEncoding = v
			}
		case "rerere":
			switch entry.Key.Name() {
			case "enabled":
				b, err := entry.Bool()
				if err != nil {
					return StashConfig{}, err
				}
				out.RerereEnabled = b
				out.HasRerereEnabled = true
			case "autoupdate":
				b, err := entry.Bool()
				if err != nil {
					return StashConfig{}, err
				}
				out.RerereAutoUpdate = b
			}
		}
	}
	return out, nil
}
