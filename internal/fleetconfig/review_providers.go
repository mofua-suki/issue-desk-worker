package fleetconfig

import (
	"encoding/json"
	"errors"
	"slices"
	"time"
)

var executionProviders = [...]string{"codex", "claude", "antigravity"}

func (c Configuration) providerDisabled(provider string, now time.Time) bool {
	setting := c.Settings["providerDisable."+provider]
	var entry struct {
		Until time.Time `json:"until"`
	}
	_ = json.Unmarshal(setting.Value, &entry)
	return entry.Until.After(now) || setting.Until.After(now)
}

func (c Configuration) providerConfigured(provider string) bool {
	if c.SelectedProviders != nil && !slices.Contains(c.SelectedProviders, provider) {
		return false
	}
	switch provider {
	case "codex":
		return c.Codex != ""
	case "claude":
		return c.Claude != ""
	case "antigravity":
		return c.Antigravity != nil && c.Antigravity.Command != "" && c.Antigravity.SettingsFile != "" && c.Antigravity.Model != ""
	}
	return false
}

func (c Configuration) availableProvider(preferred string, now time.Time) string {
	if c.providerConfigured(preferred) && !c.providerDisabled(preferred, now) {
		return preferred
	}
	for _, provider := range executionProviders {
		if c.providerConfigured(provider) && !c.providerDisabled(provider, now) {
			return provider
		}
	}
	return ""
}

// ReviewProviders returns two review slots. The implementation provider fills
// a missing slot when available. Each slot is executed in a separate session.
func (c Configuration) ReviewProviders(implementation string) ([2]string, error) {
	var pair [2]string
	now := time.Now()
	fallback := c.availableProvider(implementation, now)
	if fallback == "" {
		return pair, errors.New("独立レビューに使える実行先がありません")
	}
	i := 0
	for _, provider := range executionProviders {
		if provider == implementation {
			continue
		}
		if i == len(pair) {
			return pair, errors.New("実装の実行先が不正です")
		}
		pair[i] = fallback
		if c.providerConfigured(provider) && !c.providerDisabled(provider, now) {
			pair[i] = provider
		}
		i++
	}
	return pair, nil
}

// ReviewSettings checks the assigned slot again against the latest settings
// before launching its CLI.
func (c Configuration) ReviewSettings(provider, tier string) (string, string, string, error) {
	if !c.providerConfigured(provider) || c.providerDisabled(provider, time.Now()) {
		return "", "", "", errors.New("独立レビュー担当の " + provider + " が利用できません")
	}
	return c.providerSettings(provider, tier, true)
}
