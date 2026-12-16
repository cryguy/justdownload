package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// harnessRegistry is the Hub's /api/agent-harnesses document.
type harnessRegistry struct {
	StandardEnvVars []string         `json:"standardEnvVars"`
	Harnesses       orderedHarnesses `json:"harnesses"`
}

type harness struct {
	id      string
	envVars [][2]string
}

// orderedHarnesses keeps the registry's key order: the first match wins.
type orderedHarnesses []harness

func (h *orderedHarnesses) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	if _, err := dec.Token(); err != nil {
		return err
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		var info struct {
			EnvVars json.RawMessage `json:"envVars"`
		}
		if err := dec.Decode(&info); err != nil {
			return err
		}
		item := harness{id: key.(string)}
		if len(info.EnvVars) > 0 && string(info.EnvVars) != "null" {
			vars, err := orderedStringMap(info.EnvVars)
			if err != nil {
				return err
			}
			item.envVars = vars
		}
		*h = append(*h, item)
	}
	return nil
}

func orderedStringMap(data []byte) ([][2]string, error) {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	var out [][2]string
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v string
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, [2]string{key.(string), v})
	}
	return out, nil
}

const registryTTL = 24 * time.Hour

// detectAgent mirrors hf's detect_agent: true when an AI coding agent runs
// us. The registry comes from <HF_HOME>/.agent_harnesses.json, refreshed
// from the Hub at most daily; any failure means "no agent".
func detectAgent(ctx context.Context, getenv func(string) string, hfHome, endpoint string, offline bool, client *http.Client, now time.Time) bool {
	reg := loadRegistry(ctx, filepath.Join(hfHome, ".agent_harnesses.json"), endpoint, offline, client, now)
	if reg == nil {
		return false
	}
	for _, h := range reg.Harnesses {
		if envVarsMatch(h.envVars, getenv) {
			return true
		}
		for _, v := range reg.StandardEnvVars {
			if strings.TrimSpace(getenv(v)) == h.id {
				return true
			}
		}
	}
	for _, v := range reg.StandardEnvVars {
		if strings.TrimSpace(getenv(v)) != "" {
			return true
		}
	}
	return false
}

func envVarsMatch(vars [][2]string, getenv func(string) string) bool {
	for _, kv := range vars {
		value := getenv(kv[0])
		if value == "" {
			continue
		}
		if kv[1] == "*" || value == kv[1] {
			return true
		}
	}
	return false
}

func loadRegistry(ctx context.Context, path, endpoint string, offline bool, client *http.Client, now time.Time) *harnessRegistry {
	if reg := readRegistry(path, now, true); reg != nil {
		return reg
	}
	if !offline {
		if reg, raw := fetchRegistry(ctx, endpoint, client); reg != nil {
			if os.MkdirAll(filepath.Dir(path), 0o777) == nil {
				os.WriteFile(path, raw, 0o666)
			}
			return reg
		}
	}
	return readRegistry(path, now, false)
}

func readRegistry(path string, now time.Time, fresh bool) *harnessRegistry {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	if fresh && now.Sub(info.ModTime()) >= registryTTL {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var reg harnessRegistry
	if json.Unmarshal(raw, &reg) != nil {
		return nil
	}
	return &reg
}

func fetchRegistry(ctx context.Context, endpoint string, client *http.Client) (*harnessRegistry, []byte) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/api/agent-harnesses", nil)
	if err != nil {
		return nil, nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, nil
	}
	var raw json.RawMessage
	if json.NewDecoder(resp.Body).Decode(&raw) != nil {
		return nil, nil
	}
	var reg harnessRegistry
	if json.Unmarshal(raw, &reg) != nil {
		return nil, nil
	}
	return &reg, raw
}
