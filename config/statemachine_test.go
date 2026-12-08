package config_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"pgregory.net/rapid"
)

type refEntry struct {
	key       config.Key
	value     string
	valueless bool
}

func (e refEntry) toEntry() config.Entry {
	return config.Entry{
		Key:       e.key,
		Value:     e.value,
		Valueless: e.valueless,
	}
}

type refSection struct {
	sec     config.SectionKey
	entries []refEntry
}

// refDocModel models the exact section-and-entry structure of a Git config file
// across EditSet, EditAdd, EditUnset, EditUnsetAll, EditReplaceAll,
// EditRenameSection, EditCopySection, and EditRemoveSection.
type refDocModel struct {
	sections []refSection
}

func (m *refDocModel) clone() refDocModel {
	out := refDocModel{
		sections: make([]refSection, len(m.sections)),
	}
	for i, s := range m.sections {
		entries := make([]refEntry, len(s.entries))
		copy(entries, s.entries)
		out.sections[i] = refSection{
			sec:     s.sec,
			entries: entries,
		}
	}
	return out
}

func (m *refDocModel) entries() []config.Entry {
	var out []config.Entry
	for _, s := range m.sections {
		for _, e := range s.entries {
			out = append(out, e.toEntry())
		}
	}
	return out
}

type entryPos struct {
	secIdx   int
	entryIdx int
}

func (m *refDocModel) apply(op config.EditOp) error {
	if err := config.ValidateEditOp(op); err != nil {
		return err
	}

	switch op.Kind {
	case config.EditSet, config.EditAdd, config.EditUnset, config.EditUnsetAll, config.EditReplaceAll:
		targetKey, _ := op.Key.Validate()
		targetSec := targetKey.SectionKey()
		val := op.Value
		if op.Valueless {
			val = ""
		}
		newEntry := refEntry{
			key:       targetKey,
			value:     val,
			valueless: op.Valueless,
		}

		var matches []entryPos
		lastSecIdx := -1
		for si, sec := range m.sections {
			if sec.sec.Equal(targetSec) {
				lastSecIdx = si
			}
			if op.Kind != config.EditAdd {
				for ei, e := range sec.entries {
					if e.key.Equal(targetKey) && op.Selector.Matches(e.toEntry()) {
						matches = append(matches, entryPos{secIdx: si, entryIdx: ei})
					}
				}
			}
		}

		switch op.Kind {
		case config.EditSet:
			if len(matches) > 1 {
				return config.ErrConflict
			}
			if len(matches) == 1 {
				pos := matches[0]
				m.sections[pos.secIdx].entries[pos.entryIdx] = newEntry
				return nil
			}
		case config.EditUnset:
			if len(matches) != 1 {
				return config.ErrConflict
			}
			pos := matches[0]
			s := &m.sections[pos.secIdx]
			s.entries = append(s.entries[:pos.entryIdx], s.entries[pos.entryIdx+1:]...)
			return nil
		case config.EditUnsetAll:
			if len(matches) == 0 {
				return config.ErrConflict
			}
			for i := len(matches) - 1; i >= 0; i-- {
				pos := matches[i]
				s := &m.sections[pos.secIdx]
				s.entries = append(s.entries[:pos.entryIdx], s.entries[pos.entryIdx+1:]...)
			}
			return nil
		case config.EditReplaceAll:
			if len(matches) > 0 {
				lastPos := matches[len(matches)-1]
				m.sections[lastPos.secIdx].entries[lastPos.entryIdx] = newEntry
				for i := len(matches) - 2; i >= 0; i-- {
					pos := matches[i]
					s := &m.sections[pos.secIdx]
					s.entries = append(s.entries[:pos.entryIdx], s.entries[pos.entryIdx+1:]...)
				}
				return nil
			}
		}

		// Insert into last matching section if present; otherwise append a new section.
		if lastSecIdx >= 0 {
			m.sections[lastSecIdx].entries = append(m.sections[lastSecIdx].entries, newEntry)
			return nil
		}
		m.sections = append(m.sections, refSection{
			sec:     targetSec,
			entries: []refEntry{newEntry},
		})
		return nil

	case config.EditRenameSection:
		oldSec, _ := op.OldSection.Validate()
		newSec, _ := op.NewSection.Validate()
		matched := 0
		for si := range m.sections {
			if m.sections[si].sec.Equal(oldSec) {
				matched++
				m.sections[si].sec = newSec
				for ei := range m.sections[si].entries {
					oldKey := m.sections[si].entries[ei].key
					m.sections[si].entries[ei].key = rekeyToSection(oldKey, newSec)
				}
			}
		}
		if matched == 0 {
			return config.ErrConflict
		}
		return nil

	case config.EditCopySection:
		oldSec, _ := op.OldSection.Validate()
		newSec, _ := op.NewSection.Validate()
		lastMatch := -1
		var copied []refSection
		for si, sec := range m.sections {
			if sec.sec.Equal(oldSec) {
				lastMatch = si
				newEntries := make([]refEntry, len(sec.entries))
				for ei, e := range sec.entries {
					newEntries[ei] = refEntry{
						key:       rekeyToSection(e.key, newSec),
						value:     e.value,
						valueless: e.valueless,
					}
				}
				copied = append(copied, refSection{
					sec:     newSec,
					entries: newEntries,
				})
			}
		}
		if lastMatch < 0 {
			return config.ErrConflict
		}
		out := make([]refSection, 0, len(m.sections)+len(copied))
		out = append(out, m.sections[:lastMatch+1]...)
		out = append(out, copied...)
		out = append(out, m.sections[lastMatch+1:]...)
		m.sections = out
		return nil

	case config.EditRemoveSection:
		oldSec, _ := op.OldSection.Validate()
		filtered := make([]refSection, 0, len(m.sections))
		matched := 0
		for _, sec := range m.sections {
			if sec.sec.Equal(oldSec) {
				matched++
				continue
			}
			filtered = append(filtered, sec)
		}
		if matched == 0 {
			return config.ErrConflict
		}
		m.sections = filtered
		return nil

	default:
		return config.ErrInvalidConfig
	}
}

func rekeyToSection(k config.Key, sec config.SectionKey) config.Key {
	if sec.Subsection() == "" && sec.HasSubsection() {
		nk, err := config.NewKeyWithEmptySubsection(sec.Section(), k.Name())
		if err != nil {
			panic(err)
		}
		return nk
	}
	nk, err := config.NewKey(sec.Section(), sec.Subsection(), k.Name())
	if err != nil {
		panic(err)
	}
	return nk
}

func errorKindOf(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, config.ErrInvalidKey):
		return config.ErrInvalidKey
	case errors.Is(err, config.ErrInvalidPattern):
		return config.ErrInvalidPattern
	case errors.Is(err, config.ErrConflict):
		return config.ErrConflict
	case errors.Is(err, config.ErrInvalidConfig):
		return config.ErrInvalidConfig
	default:
		return err
	}
}

func TestEditBytesStateMachine(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		hasBOM := rapid.Bool().Draw(t, "hasBOM")
		var initial bytes.Buffer
		if hasBOM {
			initial.WriteString("\xEF\xBB\xBF")
		}
		initial.WriteString("# top-standalone-comment\n")
		initial.WriteString("[core] ; header comment\n")
		initial.WriteString("\t# inside-core-standalone-comment\n")
		initial.WriteString("\tbare = false ; inline comment\n")
		initial.WriteString("[remote \"origin\"]\r\n")
		initial.WriteString("\turl = https://example.com/\\\nrepo.git\r\n")

		raw := initial.Bytes()
		origin := config.Origin{
			Scope: config.ScopeLocal,
			Kind:  config.OriginKindFile,
			Name:  ".git/config",
		}

		coreBare, _ := config.NewKey("core", "", "bare")
		remoteURL, _ := config.NewKey("remote", "origin", "url")
		model := refDocModel{
			sections: []refSection{
				{
					sec:     coreBare.SectionKey(),
					entries: []refEntry{{key: coreBare, value: "false"}},
				},
				{
					sec:     remoteURL.SectionKey(),
					entries: []refEntry{{key: remoteURL, value: "https://example.com/repo.git"}},
				},
			},
		}

		steps := rapid.IntRange(1, 25).Draw(t, "steps")
		for step := 0; step < steps; step++ {
			kind := rapid.SampledFrom([]config.EditKind{
				config.EditSet,
				config.EditAdd,
				config.EditUnset,
				config.EditUnsetAll,
				config.EditReplaceAll,
				config.EditRenameSection,
				config.EditCopySection,
				config.EditRemoveSection,
			}).Draw(t, "kind")

			var op config.EditOp
			op.Kind = kind
			switch kind {
			case config.EditSet, config.EditAdd, config.EditReplaceAll:
				op.Key = drawConfigKey(t, "key")
				op.Valueless = rapid.Bool().Draw(t, "valueless")
				if !op.Valueless {
					op.Value = drawConfigValue(t, "value")
				}
				if kind != config.EditAdd {
					op.Selector = drawValueSelector(t, "selector")
				}
				if rapid.Bool().Draw(t, "withComment") {
					op.Comment = opt.Of(" # inline-note")
				}
			case config.EditUnset, config.EditUnsetAll:
				op.Key = drawConfigKey(t, "key")
				op.Selector = drawValueSelector(t, "selector")
			case config.EditRenameSection, config.EditCopySection:
				op.OldSection = drawConfigSectionKey(t, "oldSec")
				op.NewSection = drawConfigSectionKey(t, "newSec")
			case config.EditRemoveSection:
				op.OldSection = drawConfigSectionKey(t, "oldSec")
			}

			nextModel := model.clone()
			wantErr := nextModel.apply(op)
			nextRaw, gotErr := config.EditBytes(raw, origin, op)

			if errorKindOf(gotErr) != errorKindOf(wantErr) {
				t.Fatalf("step %d (%+v): EditBytes err = %v, model err = %v\nraw:\n%s",
					step, op, gotErr, wantErr, string(raw))
			}
			if gotErr != nil {
				continue
			}

			raw = nextRaw
			model = nextModel

			parsed, err := config.Parse(raw, origin)
			if err != nil {
				t.Fatalf("step %d (%+v): Parse after EditBytes failed: %v\nraw:\n%s",
					step, op, err, string(raw))
			}
			assertEntriesMatch(t, parsed.Entries, model.entries())

			// Standalone comments and BOM must remain intact across all edits.
			if hasBOM && !bytes.HasPrefix(raw, []byte("\xEF\xBB\xBF")) {
				t.Fatalf("step %d: UTF-8 BOM lost after %+v", step, op)
			}
			if !strings.Contains(string(raw), "# top-standalone-comment") {
				t.Fatalf("step %d: top standalone comment lost after %+v\nraw:\n%s", step, op, string(raw))
			}
			if !strings.Contains(string(raw), "# inside-core-standalone-comment") {
				t.Fatalf("step %d: inside-core standalone comment lost after %+v\nraw:\n%s", step, op, string(raw))
			}
		}
	})
}

type refValueSourceModel struct {
	baseOrigin config.Origin
	entries    []config.Entry
}

func (m *refValueSourceModel) clone() refValueSourceModel {
	entries := make([]config.Entry, len(m.entries))
	copy(entries, m.entries)
	return refValueSourceModel{
		baseOrigin: m.baseOrigin,
		entries:    entries,
	}
}

func (m *refValueSourceModel) apply(op config.EditOp) error {
	if err := config.ValidateEditOp(op); err != nil {
		return err
	}

	switch op.Kind {
	case config.EditSet, config.EditAdd, config.EditUnset, config.EditUnsetAll, config.EditReplaceAll:
		targetKey, _ := op.Key.Validate()
		targetSec := targetKey.SectionKey()
		val := op.Value
		if op.Valueless {
			val = ""
		}
		newEntry := config.Entry{
			Key:       targetKey,
			Value:     val,
			Valueless: op.Valueless,
			Origin:    m.baseOrigin,
		}

		var matches []int
		lastInSec := -1
		for i, e := range m.entries {
			if e.Key.SectionKey().Equal(targetSec) {
				lastInSec = i
			}
			if op.Kind != config.EditAdd && e.Key.Equal(targetKey) && op.Selector.Matches(e) {
				matches = append(matches, i)
			}
		}

		switch op.Kind {
		case config.EditSet:
			if len(matches) > 1 {
				return config.ErrConflict
			}
			if len(matches) == 1 {
				m.entries[matches[0]] = newEntry
				return nil
			}
		case config.EditUnset:
			if len(matches) != 1 {
				return config.ErrConflict
			}
			idx := matches[0]
			m.entries = append(m.entries[:idx], m.entries[idx+1:]...)
			return nil
		case config.EditUnsetAll:
			if len(matches) == 0 {
				return config.ErrConflict
			}
			for i := len(matches) - 1; i >= 0; i-- {
				idx := matches[i]
				m.entries = append(m.entries[:idx], m.entries[idx+1:]...)
			}
			return nil
		case config.EditReplaceAll:
			if len(matches) > 0 {
				lastMatch := matches[len(matches)-1]
				m.entries[lastMatch] = newEntry
				for i := len(matches) - 2; i >= 0; i-- {
					idx := matches[i]
					m.entries = append(m.entries[:idx], m.entries[idx+1:]...)
				}
				return nil
			}
		}

		if lastInSec >= 0 && lastInSec+1 < len(m.entries) {
			out := make([]config.Entry, 0, len(m.entries)+1)
			out = append(out, m.entries[:lastInSec+1]...)
			out = append(out, newEntry)
			out = append(out, m.entries[lastInSec+1:]...)
			m.entries = out
			return nil
		}
		m.entries = append(m.entries, newEntry)
		return nil

	case config.EditRenameSection:
		oldSec, _ := op.OldSection.Validate()
		newSec, _ := op.NewSection.Validate()
		matched := 0
		for i, e := range m.entries {
			if e.Key.SectionKey().Equal(oldSec) {
				matched++
				m.entries[i].Key = rekeyToSection(e.Key, newSec)
				m.entries[i].Origin = m.baseOrigin
			}
		}
		if matched == 0 {
			return config.ErrConflict
		}
		return nil

	case config.EditCopySection:
		oldSec, _ := op.OldSection.Validate()
		newSec, _ := op.NewSection.Validate()
		lastMatch := -1
		var copied []config.Entry
		for i, e := range m.entries {
			if e.Key.SectionKey().Equal(oldSec) {
				lastMatch = i
				copied = append(copied, config.Entry{
					Key:       rekeyToSection(e.Key, newSec),
					Value:     e.Value,
					Valueless: e.Valueless,
					Origin:    m.baseOrigin,
				})
			}
		}
		if lastMatch < 0 {
			return config.ErrConflict
		}
		out := make([]config.Entry, 0, len(m.entries)+len(copied))
		out = append(out, m.entries[:lastMatch+1]...)
		out = append(out, copied...)
		out = append(out, m.entries[lastMatch+1:]...)
		m.entries = out
		return nil

	case config.EditRemoveSection:
		oldSec, _ := op.OldSection.Validate()
		var filtered []config.Entry
		matched := 0
		for _, e := range m.entries {
			if e.Key.SectionKey().Equal(oldSec) {
				matched++
				continue
			}
			filtered = append(filtered, e)
		}
		if matched == 0 {
			return config.ErrConflict
		}
		m.entries = filtered
		return nil

	default:
		return config.ErrInvalidConfig
	}
}

func TestEditValueSourceStateMachine(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		coreBare := config.MustNewKey("core", "", "bare")
		remoteURL := config.MustNewKey("remote", "origin", "url")
		seedOrig1 := config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindValue, Name: "seed-1", Line: 11}
		seedOrig2 := config.Origin{Scope: config.ScopeSystem, Kind: config.OriginKindValue, Name: "seed-2", Line: 22}
		srcOrigin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindValue, Name: "memory", Line: 99}

		src := config.Source{
			Origin: srcOrigin,
			Entries: []config.Entry{
				{Key: coreBare, Value: "false", Origin: seedOrig1},
				{Key: remoteURL, Value: "https://example.com/repo.git", Origin: seedOrig2},
			},
		}

		model := refValueSourceModel{
			baseOrigin: srcOrigin.WithoutLine(),
			entries: []config.Entry{
				{Key: coreBare, Value: "false", Origin: seedOrig1},
				{Key: remoteURL, Value: "https://example.com/repo.git", Origin: seedOrig2},
			},
		}

		steps := rapid.IntRange(1, 25).Draw(t, "steps")

		for step := 0; step < steps; step++ {
			kind := rapid.SampledFrom([]config.EditKind{
				config.EditSet,
				config.EditAdd,
				config.EditUnset,
				config.EditUnsetAll,
				config.EditReplaceAll,
				config.EditRenameSection,
				config.EditCopySection,
				config.EditRemoveSection,
			}).Draw(t, "kind")

			var op config.EditOp
			op.Kind = kind
			switch kind {
			case config.EditSet, config.EditAdd, config.EditReplaceAll:
				op.Key = drawConfigKey(t, "key")
				op.Valueless = rapid.Bool().Draw(t, "valueless")
				if !op.Valueless {
					op.Value = drawConfigValue(t, "value")
				}
				if kind != config.EditAdd {
					op.Selector = drawValueSelector(t, "selector")
				}
			case config.EditUnset, config.EditUnsetAll:
				op.Key = drawConfigKey(t, "key")
				op.Selector = drawValueSelector(t, "selector")
			case config.EditRenameSection, config.EditCopySection:
				op.OldSection = drawConfigSectionKey(t, "oldSec")
				op.NewSection = drawConfigSectionKey(t, "newSec")
			case config.EditRemoveSection:
				op.OldSection = drawConfigSectionKey(t, "oldSec")
			}

			nextModel := model.clone()
			wantErr := nextModel.apply(op)
			nextSrc, gotErr := config.EditValueSource(src, op)

			if errorKindOf(gotErr) != errorKindOf(wantErr) {
				t.Fatalf("step %d (%+v): EditValueSource err = %v, model err = %v", step, op, gotErr, wantErr)
			}
			if gotErr != nil {
				continue
			}

			assertEntriesMatch(t, nextSrc.Entries, nextModel.entries)
			for i := range nextModel.entries {
				if nextSrc.Entries[i].Origin != nextModel.entries[i].Origin {
					t.Fatalf("step %d: entry[%d].Origin = %+v, want %+v",
						step, i, nextSrc.Entries[i].Origin, nextModel.entries[i].Origin)
				}
			}
			src = nextSrc
			model = nextModel
		}
	})
}
