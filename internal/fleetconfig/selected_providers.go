package fleetconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// LoadSelectedProviders reads the optional selection beside the connection configuration.
func LoadSelectedProviders(configPath string) ([]string, error) {
	path := filepath.Join(filepath.Dir(configPath), "providers.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("providers.jsonを読めません: %w", err)
	}
	var selected []string
	if err := json.Unmarshal(data, &selected); err != nil {
		return nil, fmt.Errorf("providers.jsonが不正です: %w", err)
	}
	if len(selected) == 0 || len(selected) > 3 {
		return nil, errors.New("providers.jsonには1〜3件のAIを指定してください")
	}
	seen := make(map[string]bool)
	for _, name := range selected {
		if (name != "codex" && name != "claude" && name != "antigravity") || seen[name] {
			return nil, fmt.Errorf("providers.jsonのAIが不正または重複しています: %q", name)
		}
		seen[name] = true
	}
	return selected, nil
}
