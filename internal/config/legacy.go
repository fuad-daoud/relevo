package config

import (
	"encoding/json"
	"fmt"
)

// ignoredLegacyWarnings names the order, tier and roles keys that older settings
// said what the actors now say with. An actors section hides them.
func ignoredLegacyWarnings(candBody []byte, candOK bool, polBody []byte, polOK bool) []string {
	var out []string
	if polOK && jsonHasAnyKey(polBody, "order") {
		out = append(out, "config: policy.order is ignored; actors decide")
	}
	if polOK && jsonHasAnyKey(polBody, "tier") {
		out = append(out, "config: policy.tier is ignored; actors decide")
	}
	if !candOK {
		return out
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(candBody, &rows); err != nil {
		return out
	}
	for i, row := range rows {
		if _, ok := row["roles"]; ok {
			out = append(out, fmt.Sprintf("config: candidates[%d].roles is ignored; actors decide", i))
		}
		if _, ok := row["tier"]; ok {
			out = append(out, fmt.Sprintf("config: candidates[%d].tier is ignored; actors decide", i))
		}
	}
	return out
}

func jsonHasAnyKey(body []byte, keys ...string) bool {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return false
	}
	for _, k := range keys {
		if _, ok := obj[k]; ok {
			return true
		}
	}
	return false
}
