package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

type opencodeModelRef struct {
	ProviderID string `json:"providerID"`
	ID         string `json:"id"`
	Variant    string `json:"variant,omitempty"`
}

func opencodeVariant(v string) string {
	if v == "default" {
		return ""
	}
	return v
}

// Pin the session before attaching the full-screen TUI. A config default alone
// is not sufficient: the TUI can submit its initial prompt with a fallback.
// The two API calls use the same sandbox and account as the subsequent TUI.
func prepareOpencodeSession(ctx context.Context, call func(context.Context, ...string) ([]byte, error), cwd, model, effort, previousID string) (string, error) {
	provider, id, ok := strings.Cut(model, "/")
	if !ok || provider == "" || id == "" {
		return "", fmt.Errorf("invalid OpenCode model %q (expected provider/model)", model)
	}
	id, inlineEffort, _ := strings.Cut(id, "#")
	if inlineEffort != "" {
		effort = inlineEffort
	}
	want := opencodeModelRef{ProviderID: provider, ID: id, Variant: opencodeVariant(effort)}
	raw, err := call(ctx, "GET", "/api/model")
	if err != nil {
		return "", fmt.Errorf("read OpenCode's active model catalog: %w", err)
	}
	var catalog struct {
		Data []struct {
			opencodeModelRef
			Enabled  bool `json:"enabled"`
			Variants []struct {
				ID string `json:"id"`
			} `json:"variants"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil || catalog.Data == nil {
		return "", fmt.Errorf("unexpected response from OpenCode's model catalog")
	}
	found := false
	for _, entry := range catalog.Data {
		if !entry.Enabled || entry.ProviderID != want.ProviderID || entry.ID != want.ID {
			continue
		}
		found = want.Variant == ""
		for _, variant := range entry.Variants {
			found = found || variant.ID == want.Variant
		}
		break
	}
	if !found {
		name := formatOpencodeModelWithEffort(model, effort)
		return "", fmt.Errorf("OpenCode does not have %q enabled for this account; refusing to run a fallback model", name)
	}

	if previousID != "" {
		raw, err = call(ctx, "session.get", "--param", "sessionID="+previousID)
	} else {
		body, merr := json.Marshal(map[string]any{"model": want, "location": map[string]string{"directory": cwd}})
		if merr != nil {
			return "", merr
		}
		raw, err = call(ctx, "session.create", "--data", string(body))
	}
	if err != nil {
		return "", fmt.Errorf("prepare the pinned OpenCode session: %w", err)
	}
	var session struct {
		Data struct {
			ID    string           `json:"id"`
			Model opencodeModelRef `json:"model"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &session); err != nil || !strings.HasPrefix(session.Data.ID, "ses_") || !validRunID(session.Data.ID) {
		return "", fmt.Errorf("unexpected response from the OpenCode session API")
	}
	actual := session.Data.Model
	actual.Variant = opencodeVariant(actual.Variant)
	if actual != want || (previousID != "" && session.Data.ID != previousID) {
		return "", fmt.Errorf("OpenCode session uses %s/%s#%s, expected %s; refusing to run a fallback model",
			actual.ProviderID, actual.ID, actual.Variant, formatOpencodeModelWithEffort(model, effort))
	}
	return session.Data.ID, nil
}
