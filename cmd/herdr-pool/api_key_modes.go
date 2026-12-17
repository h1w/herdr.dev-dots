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
	globalMode := configuredAPIKeyMode(*account)
	if mode == "pool" && (account.Pending || globalMode != "pool") {
		return fmt.Errorf("API key %q cannot be promoted to pool above its global mode", accountID)
	}
	if mode == "separate" && (account.Pending || globalMode == "off") {
		return fmt.Errorf("API key %q cannot be promoted to separate above its global mode", accountID)
	}
	previousMode := configuredSpaceAPIKeyMode(*sp, *account)
	if sp.APIKeyModes == nil {
		sp.APIKeyModes = map[string]string{}
	}
	switch mode {
	case "pool", "inherit":
		delete(sp.APIKeyModes, accountID)
	case "separate", "off":
		sp.APIKeyModes[accountID] = mode
	}
	poolHerdrEnabled, hasLocalPoolPreference := sp.APIPoolHerdrEnabled[account.Provider]
	globallyPausedPool := !account.AllowHerdr && account.HerdrPaused && !account.ManualOnly
	locallyPausedPool := hasLocalPoolPreference && !poolHerdrEnabled
	if mode == "separate" && previousMode == "pool" && (globallyPausedPool || locallyPausedPool) {
		if sp.APISeparateHerdrEnabled == nil {
			sp.APISeparateHerdrEnabled = map[string]bool{}
		}
		if _, chosen := sp.APISeparateHerdrEnabled[accountID]; !chosen {
			sp.APISeparateHerdrEnabled[accountID] = false
		}
	}
	if (mode == "pool" || mode == "separate") && !sp.UseDefaultAccounts {
		if !slices.Contains(sp.AllowedAccounts, accountID) {
			sp.AllowedAccounts = append(sp.AllowedAccounts, accountID)
		}
	}
	if previousMode == "separate" && (mode == "pool" || mode == "off") {
		if sp.APISeparateHerdrEnabled == nil {
			sp.APISeparateHerdrEnabled = map[string]bool{}
		}
		if _, chosen := sp.APISeparateHerdrEnabled[accountID]; !chosen {
			// Capture the implicit enabled preference only when this transition
			// actually leaves Separate mode.
			sp.APISeparateHerdrEnabled[accountID] = true
		}
	}
	return nil
}

func (r Registry) setSpaceAPIPoolHerdr(sp *SpacePolicy, arg string) error {
	providerID, value, ok := strings.Cut(strings.TrimSpace(arg), "=")
	providerID, value = strings.TrimSpace(providerID), strings.ToLower(strings.TrimSpace(value))
	if !ok || providerID == "" {
		return fmt.Errorf("invalid --api-pool-herdr %q (expected <provider-id>=<true|false|inherit>)", arg)
	}
	if _, exists := r.apiKeyProvider(providerID); !exists {
		return fmt.Errorf("API key provider %q not found", providerID)
	}
	if value != "true" && value != "false" && value != "inherit" {
		return fmt.Errorf("invalid --api-pool-herdr state %q (expected true, false, or inherit)", value)
	}
	if sp.APIPoolHerdrEnabled == nil {
		sp.APIPoolHerdrEnabled = map[string]bool{}
	}
	if value == "inherit" || value == "true" {
		delete(sp.APIPoolHerdrEnabled, providerID)
	} else {
		sp.APIPoolHerdrEnabled[providerID] = false
	}
	return nil
}

func (r Registry) setSpaceAPISeparateHerdr(sp *SpacePolicy, arg string) error {
	accountID, value, ok := strings.Cut(strings.TrimSpace(arg), "=")
	accountID, value = strings.TrimSpace(accountID), strings.ToLower(strings.TrimSpace(value))
	if !ok || accountID == "" {
		return fmt.Errorf("invalid --api-separate-herdr %q (expected <account-id>=<true|false|inherit>)", arg)
	}
	if value != "true" && value != "false" && value != "inherit" {
		return fmt.Errorf("invalid --api-separate-herdr state %q (expected true, false, or inherit)", value)
	}
	var account *Account
	for _, candidate := range r.routingAccounts() {
		if candidate.ID == accountID {
			if _, isAPIKey := r.apiKeyProvider(candidate.Provider); isAPIKey {
				account = &candidate
			}
			break
		}
	}
	if account == nil || account.Pending {
		return fmt.Errorf("API key account %q not found", accountID)
	}
	if configuredSpaceAPIKeyMode(*sp, *account) != "separate" {
		return fmt.Errorf("API key %q is not configured for Separate mode", accountID)
	}
	if sp.APISeparateHerdrEnabled == nil {
		sp.APISeparateHerdrEnabled = map[string]bool{}
	}
	if value == "inherit" {
		delete(sp.APISeparateHerdrEnabled, accountID)
	} else {
		sp.APISeparateHerdrEnabled[accountID] = value == "true"
	}
	return nil
}

func configuredAPIKeyMode(account Account) string {
	if account.Pending {
		return "off"
	}
	if account.AllowHerdr || account.HerdrPaused {
		if account.ManualOnly {
			return "separate"
		}
		return "pool"
	}
	return "off"
}

func configuredSpaceAPIKeyMode(sp SpacePolicy, account Account) string {
	baseMember := sp.UseDefaultAccounts || slices.Contains(sp.AllowedAccounts, account.ID)
	return configuredSpaceAPIKeyModeForMembership(sp, account, baseMember)
}

func configuredSpaceAPIKeyModeForMembership(sp SpacePolicy, account Account, baseMember bool) string {
	globalMode := configuredAPIKeyMode(account)
	if globalMode == "off" {
		return "off"
	}
	if !baseMember {
		return "off"
	}
	if restriction, exists := sp.APIKeyModes[account.ID]; exists {
		switch restriction {
		case "off":
			return "off"
		case "separate":
			return "separate"
		default:
			// Persisted restrictions may only narrow global configuration.
			return "off"
		}
	}
	return globalMode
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
