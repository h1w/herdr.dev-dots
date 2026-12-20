package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"unicode"
)

//go:embed opencode_catalog.py
var opencodeCatalogProbe string

const opencodePython = "/usr/bin/python3"

// Mirrors opencode_catalog.py's READINESS_ERROR so the parent can report a
// bounded readiness timeout separately from an unreachable private server.
const opencodeCatalogReadinessError = "OpenCode did not publish the pinned model within its catalog readiness deadline"

// Keep the readiness check in the same network namespace as its server.
// In particular, an isolated or offline worker cannot reach a host listener.
// Cold Google and custom catalogs can take more than five seconds on the
// first read. Use the existing 12s readiness window without changing how
// the Google TUI or a native resume starts.
func opencodePreflightArgs(binary, model string, readiness bool, args ...string) []string {
	if slices.Equal(args, []string{"GET", "/api/model"}) {
		probe := []string{opencodePython, "-I", "-c", opencodeCatalogProbe, binary, model}
		if readiness || strings.HasPrefix(model, googleOpencodeProvider+"/") {
			probe = append(probe, "--readiness")
		}
		return probe
	}
	return append([]string{binary, "api", "--standalone"}, args...)
}

// opencodeWarmArgs starts one private server, waits until it publishes the
// pinned model, then launches the TUI against that same server. A cold
// standalone TUI can mark its startup prompt as sent as soon as a partial
// catalog exists; registered providers finish loading later, so their first
// prompt is left in the editor.
func opencodeWarmArgs(binary, model string) []string {
	return []string{opencodePython, "-I", "-c", opencodeCatalogProbe, binary, model, "--warm", "--"}
}

func registeredOpencodeProvider(provider apiKeyProvider) bool {
	return provider.OpenCode && provider.ID != googleStudioKeys.ID && provider.ID != openRouterKeys.ID
}

func opencodeWarmLaunch(pinOpenCode, interactiveTTY, isAPIKey bool, provider apiKeyProvider, task string) bool {
	return pinOpenCode && interactiveTTY && isAPIKey && strings.TrimSpace(task) != "" && registeredOpencodeProvider(provider)
}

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

func sanitizeOpencodeDiagnostic(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, truncateRunes(s, 128))
}

func formatOpencodeModelRef(ref opencodeModelRef) string {
	base := sanitizeOpencodeDiagnostic(ref.ProviderID) + "/" + sanitizeOpencodeDiagnostic(ref.ID)
	if ref.Variant != "" && ref.Variant != "default" {
		return base + "#" + sanitizeOpencodeDiagnostic(ref.Variant)
	}
	return base
}

func parseOpencodeModelRef(model, effort string) (opencodeModelRef, error) {
	provider, id, ok := strings.Cut(strings.TrimSpace(model), "/")
	if !ok || provider == "" || id == "" {
		return opencodeModelRef{}, fmt.Errorf("invalid OpenCode model %q (expected provider/model)", sanitizeOpencodeDiagnostic(model))
	}
	id, inlineEffort, hasHash := strings.Cut(id, "#")
	if id == "" || (hasHash && strings.TrimSpace(inlineEffort) == "") {
		return opencodeModelRef{}, fmt.Errorf("invalid OpenCode model %q (expected provider/model)", sanitizeOpencodeDiagnostic(model))
	}
	if inlineEffort != "" {
		effort = inlineEffort
	}
	return opencodeModelRef{ProviderID: provider, ID: id, Variant: opencodeVariant(strings.TrimSpace(effort))}, nil
}

func validateOpencodeCatalogModel(raw []byte, want opencodeModelRef) error {
	var catalog struct {
		Data []*struct {
			opencodeModelRef
			Enabled  bool `json:"enabled"`
			Variants []*struct {
				ID string `json:"id"`
			} `json:"variants"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil || catalog.Data == nil {
		return fmt.Errorf("unexpected response from OpenCode's model catalog")
	}
	if len(catalog.Data) == 0 {
		return fmt.Errorf("OpenCode's active model catalog is empty (providers/plugins may still be starting up); refusing to run a fallback model for %q", formatOpencodeModelRef(want))
	}

	var validEntries int
	var providerSeen, modelSeen, modelEnabled, variantMatched bool
	var supportedVariants []string
	for _, entry := range catalog.Data {
		if entry == nil || entry.ProviderID == "" || entry.ID == "" {
			continue
		}
		validEntries++
		if entry.ProviderID != want.ProviderID {
			continue
		}
		providerSeen = true
		if entry.ID != want.ID {
			continue
		}
		modelSeen = true
		if !entry.Enabled {
			continue
		}
		modelEnabled = true
		if want.Variant == "" {
			variantMatched = true
			continue
		}
		for _, variant := range entry.Variants {
			if variant == nil || variant.ID == "" {
				continue
			}
			if variant.ID == want.Variant {
				variantMatched = true
			}
			safeID := sanitizeOpencodeDiagnostic(variant.ID)
			if !slices.Contains(supportedVariants, safeID) {
				supportedVariants = append(supportedVariants, safeID)
			}
		}
	}
	if validEntries == 0 {
		return fmt.Errorf("unexpected response from OpenCode's model catalog")
	}
	switch {
	case !providerSeen:
		return fmt.Errorf("OpenCode does not have provider %q in its active model catalog; refusing to run a fallback model", sanitizeOpencodeDiagnostic(want.ProviderID))
	case !modelSeen:
		return fmt.Errorf("OpenCode does not have model %q for provider %q in its active catalog; refusing to run a fallback model", sanitizeOpencodeDiagnostic(want.ID), sanitizeOpencodeDiagnostic(want.ProviderID))
	case !modelEnabled:
		return fmt.Errorf("OpenCode model %s/%s is disabled in its active catalog; refusing to run a fallback model", sanitizeOpencodeDiagnostic(want.ProviderID), sanitizeOpencodeDiagnostic(want.ID))
	case !variantMatched:
		supported := "none"
		if len(supportedVariants) > 0 {
			supported = strings.Join(supportedVariants, ", ")
		}
		return fmt.Errorf("OpenCode does not have reasoning variant %q for %s/%s (supported variants: %s); refusing to run a fallback model",
			sanitizeOpencodeDiagnostic(want.Variant), sanitizeOpencodeDiagnostic(want.ProviderID), sanitizeOpencodeDiagnostic(want.ID), supported)
	}
	return nil
}

func verifyOpencodeSessionResponse(raw []byte, want opencodeModelRef, previousID string) (string, error) {
	var session struct {
		Data *struct {
			ID    string           `json:"id"`
			Model opencodeModelRef `json:"model"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &session); err != nil || session.Data == nil || !strings.HasPrefix(session.Data.ID, "ses_") || !validRunID(session.Data.ID) {
		return "", fmt.Errorf("unexpected response from the OpenCode session API")
	}
	if previousID != "" && session.Data.ID != previousID {
		return "", fmt.Errorf("OpenCode resumed session %q instead of requested %q; refusing to run a fallback session",
			sanitizeOpencodeDiagnostic(session.Data.ID), sanitizeOpencodeDiagnostic(previousID))
	}
	actual := session.Data.Model
	actual.Variant = opencodeVariant(actual.Variant)
	if actual.ProviderID == "" || actual.ID == "" {
		return "", fmt.Errorf("OpenCode session %q omitted its model binding (expected %s); refusing to run a fallback model",
			sanitizeOpencodeDiagnostic(session.Data.ID), formatOpencodeModelRef(want))
	}
	if actual != want {
		return "", fmt.Errorf("OpenCode session uses %s, expected %s; refusing to run a fallback model",
			formatOpencodeModelRef(actual), formatOpencodeModelRef(want))
	}
	return session.Data.ID, nil
}

// Pin the session before attaching the full-screen TUI. A config default alone
// is not sufficient: the TUI can submit its initial prompt with a fallback.
// The two API calls use the same sandbox and account as the subsequent TUI.
func prepareOpencodeSession(ctx context.Context, call func(context.Context, ...string) ([]byte, error), cwd, model, effort, previousID string) (string, error) {
	want, err := parseOpencodeModelRef(model, effort)
	if err != nil {
		return "", err
	}
	if previousID != "" && (!strings.HasPrefix(previousID, "ses_") || !validRunID(previousID)) {
		return "", fmt.Errorf("invalid OpenCode session ID %q", sanitizeOpencodeDiagnostic(previousID))
	}

	raw, err := call(ctx, "GET", "/api/model")
	if err != nil {
		// Do not surface arbitrary sandbox stderr or provider response bodies.
		var exit *exec.ExitError
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if errors.As(err, &exit) {
			switch msg := strings.TrimSpace(string(exit.Stderr)); msg {
			case "OpenCode's private model API is unavailable", "Invalid response from OpenCode's private model API", opencodeCatalogReadinessError:
				err = errors.New(msg)
			}
		}
		return "", fmt.Errorf("read OpenCode's active model catalog: %w", err)
	}
	if err := validateOpencodeCatalogModel(raw, want); err != nil {
		return "", err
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
	return verifyOpencodeSessionResponse(raw, want, previousID)
}
