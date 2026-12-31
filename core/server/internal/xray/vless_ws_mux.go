package xray

import (
	"encoding/json"
	"fmt"
)

// Xray 26.12 requires flat settings and ignores top-level "mux". Keep the
// native per-instance dialer/DNS and move only the fields of legacy profiles.
// Never discard extra servers, users or ambiguous fields to make a link fit.
func upgradeLegacyOutbound(protocol string, out map[string]json.RawMessage) (bool, error) {
	var key string
	switch protocol {
	case "vless", "vmess":
		key = "vnext"
	case "http", "socks", "trojan", "shadowsocks":
		key = "servers"
	default:
		return false, nil
	}
	if out["settings"] == nil {
		return false, nil
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(out["settings"], &settings); err != nil {
		return false, err
	}
	if settings == nil {
		return false, fmt.Errorf("empty outbound settings")
	}
	flatten := func(name string) error {
		var entries []map[string]json.RawMessage
		if err := json.Unmarshal(settings[name], &entries); err != nil || len(entries) != 1 || entries[0] == nil {
			return fmt.Errorf("expected exactly one %s entry", name)
		}
		delete(settings, name)
		for k, v := range entries[0] {
			if _, exists := settings[k]; exists {
				return fmt.Errorf("ambiguous %s entry", name)
			}
			settings[k] = v
		}
		return nil
	}
	changed := false
	if settings[key] != nil {
		if err := flatten(key); err != nil {
			return false, err
		}
		if settings["users"] != nil {
			if err := flatten("users"); err != nil {
				return false, err
			}
		}
		changed = true
	}
	if key == "vnext" && out["mux"] != nil {
		var old struct {
			Enabled         bool
			Concurrency     int
			XudpConcurrency int
			XudpProxyUDP443 string
		}
		if err := json.Unmarshal(out["mux"], &old); err != nil {
			return false, err
		}
		if settings["multiplex"] != nil {
			return false, fmt.Errorf("conflicting multiplex settings")
		}
		delete(out, "mux")
		changed = true
		if old.Enabled {
			if old.Concurrency == 0 {
				old.Concurrency = 8
			}
			if old.XudpConcurrency == 0 {
				old.XudpConcurrency = 16
			}
			settings["multiplex"], _ = json.Marshal(map[string]any{
				"maxInnerConns":     max(0, old.Concurrency),
				"xudpMaxInnerConns": max(0, old.XudpConcurrency),
				"xudpProxyUDP443":   old.XudpProxyUDP443,
			})
		}
	}
	if !changed {
		return false, nil
	}
	b, err := json.Marshal(settings)
	if err == nil {
		out["settings"] = b
	}
	return true, err
}
