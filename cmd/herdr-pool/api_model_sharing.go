package main

import (
	"fmt"
	"slices"
	"strings"
)

func (r Registry) sharesAPIModelsInSpace(sp SpacePolicy, provider string) bool {
	if _, ok := r.apiKeyProvider(provider); !ok {
		return false
	}
	if share, ok := sp.APIModelSharing[provider]; ok {
		return share
	}
	return r.sharesAPIModels(provider)
}

func setSpaceAPIModelSharing(sp *SpacePolicy, arg string) error {
	return setSpaceAPIModelSharingFor(sp, arg, nil)
}

func (r Registry) setSpaceAPIModelSharing(sp *SpacePolicy, arg string) error {
	return setSpaceAPIModelSharingFor(sp, arg, &r)
}

func setSpaceAPIModelSharingFor(sp *SpacePolicy, arg string, reg *Registry) error {
	provider, state, ok := strings.Cut(strings.TrimSpace(arg), "=")
	validProvider := isOpencodeAPIProvider(provider)
	if reg != nil {
		_, validProvider = reg.apiKeyProvider(provider)
	}
	if !ok || !validProvider {
		return fmt.Errorf("invalid --api-model-sharing %q (expected <provider>=<inherit|shared|separate>)", arg)
	}
	switch state {
	case "inherit":
		delete(sp.APIModelSharing, provider)
	case "shared", "separate":
		if sp.APIModelSharing == nil {
			sp.APIModelSharing = map[string]bool{}
		}
		sp.APIModelSharing[provider] = state == "shared"
	default:
		return fmt.Errorf("invalid --api-model-sharing state %q (expected inherit, shared, or separate)", state)
	}
	return nil
}

func (r Registry) sharedSpaceAPIModelOverrides(sp SpacePolicy, provider string) AccountModelPolicy {
	if ov, exists := sp.APIModelOverrides[provider]; exists {
		return ov
	}
	// Existing Spaces may have per-key overrides from before provider sharing.
	// Carry them into the shared view until it is edited. Explicit exclusions
	// still win if the old overrides disagree between keys.
	var legacy AccountModelPolicy
	for _, acc := range r.OpenCodeAPIAccounts {
		if acc.Provider == provider {
			ov := sp.AccountModelOverrides[acc.ID]
			legacy.EnabledModels = append(legacy.EnabledModels, ov.EnabledModels...)
			legacy.DisabledModels = append(legacy.DisabledModels, ov.DisabledModels...)
		}
	}
	return normalizeAccountModelPolicy(legacy)
}

func (r Registry) resolveSpaceAPIModels(sp SpacePolicy, accounts []Account) (map[string]bool, map[string]bool, map[string]AccountModelPolicy, map[string]AccountModelPolicy) {
	global, effective := map[string]bool{}, map[string]bool{}
	sharedOverrides, accountOverrides := map[string]AccountModelPolicy{}, map[string]AccountModelPolicy{}
	common := map[string][]string{}
	for _, provider := range r.opencodeAPIKeyProviders() {
		id := provider.ID
		global[id] = r.sharesAPIModels(id)
		effective[id] = r.sharesAPIModelsInSpace(sp, id)
		if effective[id] {
			common[id] = r.sharedAPIModels(id)
			sharedOverrides[id] = r.sharedSpaceAPIModelOverrides(sp, id)
		}
	}
	for i := range accounts {
		a := &accounts[i]
		ov := sp.AccountModelOverrides[a.ID]
		if effective[a.Provider] {
			a.EnabledModels = common[a.Provider]
			ov = sharedOverrides[a.Provider]
		}
		accountOverrides[a.ID] = ov
	}
	return global, effective, sharedOverrides, accountOverrides
}

func applySpaceModelOverride(ov AccountModelPolicy, model, state string) (AccountModelPolicy, error) {
	withoutModel := func(models []string) []string {
		// Copy before editing so inherited or derived lists are not mutated.
		return slices.DeleteFunc(slices.Clone(models), func(id string) bool {
			return strings.EqualFold(strings.TrimSpace(id), model)
		})
	}
	ov.DisabledModels = withoutModel(ov.DisabledModels)
	ov.EnabledModels = withoutModel(ov.EnabledModels)
	switch state {
	case "inherit", "default":
	case "disabled", "disable", "false", "0", "off":
		ov.DisabledModels = append(ov.DisabledModels, model)
	case "enabled", "enable", "true", "1", "on":
		ov.EnabledModels = append(ov.EnabledModels, model)
	default:
		return AccountModelPolicy{}, fmt.Errorf("invalid --account-model state %q (expected inherit, enabled, or disabled)", state)
	}
	return normalizeAccountModelPolicy(ov), nil
}
