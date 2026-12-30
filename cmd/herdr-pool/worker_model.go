package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"herdr-pool/shared/zcodecatalog"
)

func workerHarnessModel(harness, catalogID string) string {
	// The Kimi Code API lists wire IDs such as "k3", but the native CLI
	// takes managed aliases such as "kimi-code/k3".
	if harness == "kimi" && catalogID != "" && !strings.Contains(catalogID, "/") {
		return "kimi-code/" + catalogID
	}
	return catalogID
}

func permittedSavedZcodePreference(account string, snap AccountQuotaSnap, policy ResolvedSpacePolicy, preference zcodeModelPreference) (string, string) {
	if snap.Status != "ok" || preference.ModelID == "" {
		return "", ""
	}
	info, model, matched := matchAccountModel("zcode", snap, preference.model())
	if !matched || skipModelInCatalog("zcode", snap, info) ||
		isModelIDDisabledOnAccount(policy, account, "zcode", model, info.ID) {
		return "", ""
	}
	available := extractUsableModelsForAccount("zcode", account, snap, policy, false)
	if !slices.Contains(available, model) {
		return "", ""
	}
	effort := zcodecatalog.NormalizeEffort(preference.effort())
	if effort == "" {
		return model, ""
	}
	levels, allDisabled := allowedReasoningLevelsForAccount(policy, account, "zcode", model, info)
	if allDisabled || !slices.Contains(levels, effort) {
		return model, ""
	}
	return model, effort
}

// Resolve the exact model and effort that will reach the harness. Even manual
// workers with an implicit model must not ask the harness to choose a default.
func resolveWorkerLaunchModel(profile ProfileInfo, account string, snap AccountQuotaSnap, ranked *RankedAccount, policy ResolvedSpacePolicy, model, effort string) (string, string, error) {
	harness := profile.Harness
	snap = withZcodeSnapshotAccount(account, snap)
	if snap.Status != "ok" || len(snap.Models) == 0 {
		return "", "", fmt.Errorf("cannot verify the model catalog for account %q; refusing to launch a worker with an unverified model", account)
	}
	if ranked != nil && ranked.ResolvedModel != "" {
		model = ranked.ResolvedModel
	}
	zcodeContext := strings.EqualFold(harness, "zcode") || isZcodePolicyContext(harness, account)
	if model == "" {
		available := extractUsableModelsForAccount(harness, account, snap, policy, ranked != nil && ranked.FreeModelsOnly)
		if preferred := profileModelForAccount(profile, snap); preferred != "" {
			_, preferred, ok := matchAccountModelForAccount(harness, account, snap, preferred)
			if ok && slices.Contains(available, preferred) {
				model = preferred
			}
		}
		if model == "" && isCommandCodeAuthProvider(snap.Provider) {
			for _, m := range snap.Models {
				if m.IsDefault && slices.Contains(available, m.ID) {
					model = m.ID
					break
				}
			}
		}
		if model == "" {
			model = chooseFallbackFreeModel(available)
		}
		if model == "" {
			if reason, reset, hasCooldown := summarizeAccountModelCooldown(harness, account, snap, policy, ranked != nil && ranked.FreeModelsOnly); hasCooldown {
				if reset != "" {
					return "", "", fmt.Errorf("no eligible model is available on account %q: %s (earliest reset: %s)", account, reason, reset)
				}
				return "", "", fmt.Errorf("no eligible model is available on account %q: %s", account, reason)
			}
			return "", "", fmt.Errorf("no eligible model is enabled on account %q", account)
		}
	}

	info, canonical, matched := matchAccountModelForAccount(harness, account, snap, model)
	zcodeModelID := stripZcodeProviderPrefix(info.ID)
	if zcodeContext && matched && strings.HasPrefix(strings.ToLower(strings.TrimSpace(zcodeModelID)), "glm-") {
		if snap.APIKeyAccount && !zcodecatalog.IsNativeGLM(zcodeModelID) {
			return "", "", fmt.Errorf("model %q is listed by the account but is unavailable in the native ZCode model catalog", canonical)
		}
		if !snap.APIKeyAccount && !zcodecatalog.IsCodingPlanModel(zcodeModelID) {
			return "", "", fmt.Errorf("model %q is listed by the account but is unavailable in the native ZCode Coding Plan catalog (supported: GLM-5.4, GLM-5.3, GLM-5.3-Flash)", canonical)
		}
	}
	if !matched || skipModelInCatalogForAccount(harness, account, snap, info) || isModelIDDisabledOnAccount(policy, account, harness, canonical, info.ID) ||
		(ranked != nil && ranked.FreeModelsOnly && !isModelFree(info)) {
		return "", "", fmt.Errorf("model %q is disabled or unavailable on account %q", model, account)
	}
	if cd, inCooldown := modelCooldownForSnap(snap, canonical); inCooldown {
		if reset := strings.TrimSpace(cd.ResetTime); reset != "" {
			return "", "", fmt.Errorf("%s on account %q (reset: %s)", formatModelCooldownReason(canonical, cd), account, reset)
		}
		return "", "", fmt.Errorf("%s on account %q", formatModelCooldownReason(canonical, cd), account)
	}
	levels, allOff := allowedReasoningLevelsForAccount(policy, account, harness, canonical, info)
	effort = strings.ToLower(strings.TrimSpace(effort))
	if zcodeContext {
		effort = zcodecatalog.NormalizeEffort(effort)
	}
	if allOff || (effort != "" && !slices.Contains(levels, effort)) {
		return "", "", fmt.Errorf("reasoning effort %q is disabled or unavailable for %q on account %q", effort, canonical, account)
	}
	if effort == "" && len(levels) > 0 {
		effort = levels[0]
		// Prefer the provider's default unless the profile pins an allowed
		// effort for this same model.
		preferred := strings.ToLower(strings.TrimSpace(info.ReasoningDefault))
		if zcodeContext {
			preferred = zcodecatalog.NormalizeEffort(preferred)
		}
		if slices.Contains(levels, preferred) {
			effort = preferred
		}
		if zcodeContext {
			if preferred := zcodecatalog.NormalizeEffort(profile.ReasoningEffort); slices.Contains(levels, preferred) {
				effort = preferred
			}
		} else if _, pinned, ok := matchAccountModelForAccount(harness, account, snap, profile.DefaultModel); ok && pinned == canonical {
			if preferred := strings.ToLower(strings.TrimSpace(profile.ReasoningEffort)); slices.Contains(levels, preferred) {
				effort = preferred
			}
		}
	}
	return canonical, effort, nil
}

// AGY may initially reject the CLI model override while its native catalog is
// loading. Keep its saved picker default identical to the CLI selection and
// stop before the prompt if this account's native CLI cannot see that model.
func pinAgyWorkerModel(stateDir string, catalog []byte, model, effort string) error {
	label := ""
	for _, line := range strings.Split(string(catalog), "\n") {
		id, name, ok := strings.Cut(line, "\t")
		if ok && strings.TrimSpace(id) == model {
			label = strings.TrimSpace(name)
			break
		}
	}
	if label == "" {
		return fmt.Errorf("AGY does not list model %q for this account; refusing to run a fallback model", model)
	}
	path := filepath.Join(stateDir, "settings.json")
	cfg, err := readJSONMapFile(path)
	if err != nil {
		return err
	}
	cfg["model"] = label
	// When the catalog exposes effort as a separate field, make the
	// settings agree with --effort as well. Otherwise the label encodes it.
	delete(cfg, "effort")
	delete(cfg, "reasoningEffort")
	if effort != "" {
		cfg["reasoningEffort"] = effort
	}
	return writeJSONMapFileAtomic(path, cfg, 0o600)
}
