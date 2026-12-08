package main

import (
	"encoding/json"

	"github.com/greatliontech/git-go/reference"
)

func initialGatewayConfig() map[string]any {
	return map[string]any{
		"database": map[string]any{
			"host":      "db-seed.internal",
			"max_conns": json.Number("50"),
			"tls":       true,
		},
		"features": map[string]any{
			"audit": true,
			"cache": false,
		},
	}
}

func cloneJSONMap(m map[string]any) (map[string]any, error) {
	raw, err := encodeCompactJSONMap(m)
	if err != nil {
		return nil, err
	}
	return decodeJSONMap(raw)
}

func countAuditPhases(entries []AuditEntry) map[reference.TransactionPhase]int {
	counts := make(map[reference.TransactionPhase]int)
	for _, e := range entries {
		counts[e.Phase]++
	}
	return counts
}
