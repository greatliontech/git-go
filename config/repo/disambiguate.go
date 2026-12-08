package repo

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/revision"
)

// TranslateDisambiguateConfig translates `core.disambiguate` from view into a
// typed [revision.DisambiguationHint] and its provenance [config.Origin] (nil
// when view is nil or `core.disambiguate` is unset).
func TranslateDisambiguateConfig(view *config.View) (revision.DisambiguationHint, *config.Origin, error) {
	if view == nil {
		return revision.HintNone, nil, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("core", "", "disambiguate"), config.SelectAllValues())
	if err != nil || !ok {
		return revision.HintNone, nil, err
	}
	origin := entry.Origin
	val, sErr := entry.StringValue()
	if sErr != nil {
		return revision.HintNone, &origin, sErr
	}
	hint, valid := revision.ParseDisambiguationHint(val)
	if !valid {
		return revision.HintNone, &origin, &config.ConversionError{
			Key:    entry.Key,
			Type:   "core.disambiguate",
			Value:  entry.Value,
			Origin: entry.Origin,
			Detail: fmt.Sprintf("unknown core.disambiguate hint %q (want none, commit, committish, tree, treeish, or blob)", val),
		}
	}
	return hint, &origin, nil
}
