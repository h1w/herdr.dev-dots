package main

import (
	"fmt"
	"slices"
	"strings"
)

func (r Registry) setSpaceAPIKeyMode(sp *SpacePolicy, arg string) error {
	accountID, mode, ok := strings.Cut(strings.TrimSpace(arg), "=")
	accountID, mode = strings.TrimSpace(accountID), strings.ToLower(strings.TrimSpace(mode))
	if !ok || accountID == "" {
		return fmt.Errorf("invalid --api-key-mode %q (expected <account-id>=<pool|separate|off|inherit>)", arg)
	}
	var account *Account
	accounts := r.routingAccounts()
	for i := range accounts {
		if accounts[i].ID == accountID {
			if _, isAPIKey := r.apiKeyProvider(accounts[i].Provider); isAPIKey {
				account = &accounts[i]
			}
			break
		}
	}
	if account == nil {
		return fmt.Errorf("API key account %q not found", accountID)
	}
	if mode != "pool" && mode != "separate" && mode != "off" && mode != "inherit" {
		return fmt.Errorf("invalid --api-key-mode state %q (expected pool, separate, off, or inherit)", mode)
	}
	if mode == "pool" && (!account.AllowHerdr || account.ManualOnly) {
		return fmt.Errorf("API key %q cannot be promoted to pool above its global mode", accountID)
	}
	if mode == "separate" && !account.AllowHerdr {
		return fmt.Errorf("API key %q cannot be promoted to separate above its global mode", accountID)
	}
	if sp.APIKeyModes == nil {
		sp.APIKeyModes = map[string]string{}
	}
	switch mode {
	case "pool", "inherit":
		delete(sp.APIKeyModes, accountID)
	case "separate", "off":
		sp.APIKeyModes[accountID] = mode
	}
	if (mode == "pool" || mode == "separate") && !sp.UseDefaultAccounts {
		if !slices.Contains(sp.AllowedAccounts, accountID) {
			sp.AllowedAccounts = append(sp.AllowedAccounts, accountID)
		}
	}
	return nil
}

func apiKeyModeAllows(policy ResolvedSpacePolicy, accountID string, pinned, allowHerdr, manualOnly bool) bool {
	if !allowHerdr {
		return false
	}
	if policy.EffectiveAPIKeyModes == nil {
		// Older policies omit the map; preserve global-only semantics.
		return pinned || !manualOnly
	}
	mode, ok := policy.EffectiveAPIKeyModes[accountID]
	if !ok {
		// Missing entries in a modern policy are malformed and fail closed.
		return false
	}
	switch mode {
	case "pool":
		return !manualOnly
	case "separate":
		return pinned
	default:
		return false
	}
}
