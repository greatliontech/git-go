package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"

	mergetext "github.com/greatliontech/git-go/merge/text"
)

// mergeJSON3Way implements mergetext.Driver for structured JSON configuration maps.
// Even when JSON documents are stored on a single compact line, disjoint and nested
// key updates reconcile cleanly without text conflict markers.
func mergeJSON3Way(_ context.Context, req mergetext.DriverRequest) (mergetext.DriverResult, error) {
	var baseMap map[string]any
	if req.BasePresent && len(bytes.TrimSpace(req.Base)) > 0 {
		var err error
		baseMap, err = decodeJSONMap(req.Base)
		if err != nil {
			return mergetext.DriverResult{}, err
		}
	} else {
		baseMap = map[string]any{}
	}

	oursMap, err := decodeJSONMap(req.Ours)
	if err != nil {
		return mergetext.DriverResult{}, err
	}
	theirsMap, err := decodeJSONMap(req.Theirs)
	if err != nil {
		return mergetext.DriverResult{}, err
	}

	merged, conflicts := mergeJSONMaps("", baseMap, oursMap, theirsMap)
	if len(conflicts) > 0 {
		diag, encErr := encodeCompactJSONMap(map[string]any{
			"conflicting_keys": conflicts,
			"ours":             oursMap,
			"theirs":           theirsMap,
		})
		if encErr != nil {
			return mergetext.DriverResult{}, encErr
		}
		return mergetext.DriverResult{
			Content: diag,
			Clean:   false,
		}, nil
	}

	out, err := encodeCompactJSONMap(merged)
	if err != nil {
		return mergetext.DriverResult{}, err
	}
	return mergetext.DriverResult{
		Content: out,
		Clean:   true,
	}, nil
}

func mergeJSONMaps(prefix string, base, ours, theirs map[string]any) (map[string]any, []string) {
	keySet := make(map[string]struct{}, len(base)+len(ours)+len(theirs))
	for k := range base {
		keySet[k] = struct{}{}
	}
	for k := range ours {
		keySet[k] = struct{}{}
	}
	for k := range theirs {
		keySet[k] = struct{}{}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	result := make(map[string]any, len(keys))
	var conflicts []string

	for _, k := range keys {
		fullKey := k
		if prefix != "" {
			fullKey = prefix + "." + k
		}
		bVal, bOK := base[k]
		oVal, oOK := ours[k]
		tVal, tOK := theirs[k]

		// Identical post-state on both sides (including both deleted).
		if oOK == tOK && jsonValuesEqual(oVal, tVal) {
			if oOK {
				result[k] = oVal
			}
			continue
		}
		// Ours unchanged relative to base -> take theirs (addition, update, or deletion).
		if oOK == bOK && jsonValuesEqual(oVal, bVal) {
			if tOK {
				result[k] = tVal
			}
			continue
		}
		// Theirs unchanged relative to base -> take ours (addition, update, or deletion).
		if tOK == bOK && jsonValuesEqual(tVal, bVal) {
			if oOK {
				result[k] = oVal
			}
			continue
		}

		// Both sides changed this key differently: recurse if both post-states are JSON objects.
		oSub, oIsMap := oVal.(map[string]any)
		tSub, tIsMap := tVal.(map[string]any)
		if oOK && tOK && oIsMap && tIsMap {
			bSub, bIsMap := bVal.(map[string]any)
			if !bOK || !bIsMap {
				bSub = map[string]any{}
			}
			mergedSub, subConflicts := mergeJSONMaps(fullKey, bSub, oSub, tSub)
			result[k] = mergedSub
			conflicts = append(conflicts, subConflicts...)
			continue
		}

		conflicts = append(conflicts, fullKey)
	}
	return result, conflicts
}

func jsonValuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch av := a.(type) {
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case json.Number:
		bv, ok := b.(json.Number)
		return ok && av == bv
	case float64:
		bv, ok := b.(float64)
		return ok && av == bv
	case int:
		bv, ok := b.(int)
		return ok && av == bv
	case []any:
		bv, ok := b.([]any)
		return ok && slices.EqualFunc(av, bv, jsonValuesEqual)
	case map[string]any:
		bv, ok := b.(map[string]any)
		return ok && maps.EqualFunc(av, bv, jsonValuesEqual)
	default:
		return false
	}
}

func decodeJSONMap(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("expected top-level JSON object, got null")
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("unexpected trailing JSON token after top-level object")
		}
		return nil, err
	}
	return m, nil
}

func encodeCompactJSONMap(m map[string]any) ([]byte, error) {
	if m == nil {
		m = map[string]any{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
