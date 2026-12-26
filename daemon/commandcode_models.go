package main

import (
	"context"
	"errors"
	"slices"
	"strings"

	"herdr-pool/shared/commandcode"
)

type commandCodePublicModel struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Context   int64    `json:"context_length"`
	Endpoints []string `json:"supported_endpoints"`
}

type commandCodeClientModel struct {
	ID          string   `json:"id"`
	Hidden      bool     `json:"hidden"`
	MinimumPlan string   `json:"minimumPlan"`
	Input       []string `json:"inputModalities"`
	Output      int64    `json:"maxOutputTokens"`
	Efforts     []string `json:"reasoningEfforts"`
	Display     struct {
		Description string `json:"description"`
	} `json:"display"`
	Pricing struct {
		Input     *float64 `json:"inputCost"`
		Output    *float64 `json:"outputCost"`
		CacheRead *float64 `json:"cacheReadCost"`
	} `json:"pricing"`
}

// Both catalog views are public. In particular a successful /models request
// says nothing about the validity of the supplied account credential.
func (d *CommandCodeDriver) getCatalog(ctx context.Context, query string, dst any) error {
	_, _, err := d.getJSON(ctx, commandcode.ProviderPath+"/models"+query, "", dst)
	return err
}

func (d *CommandCodeDriver) FetchModels(ctx context.Context) ([]ModelInfo, error) {
	// The Provider API advertises routable IDs and endpoints. The client
	// view includes additional private models, prices and per-model efforts.
	// Join by exact ID and let SlotMonitor keep the last good pair on failure.
	var public struct {
		Data []commandCodePublicModel `json:"data"`
	}
	var client struct {
		Data  []commandCodeClientModel `json:"data"`
		Roles struct {
			Default string `json:"default"`
		} `json:"roles"`
	}
	if err := d.getCatalog(ctx, "", &public); err != nil {
		return nil, err
	}
	if err := d.getCatalog(ctx, "?view=client", &client); err != nil {
		return nil, err
	}
	details := make(map[string]commandCodeClientModel, len(client.Data))
	for _, m := range client.Data {
		details[m.ID] = m
	}
	models := make([]ModelInfo, 0, len(public.Data))
	for _, p := range public.Data {
		m, ok := details[p.ID]
		if !ok || m.Hidden || !commandcode.ValidID(p.ID) || commandcode.Endpoint(p.Endpoints) == "" {
			continue
		}
		delete(details, p.ID)
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = p.ID
		}
		model := ModelInfo{
			ID: commandcode.Provider + "/" + p.ID, Name: name, Group: "Command Code",
			Description: m.Display.Description, IsDefault: p.ID == client.Roles.Default,
			ContextWindow: p.Context, MaxOutputTokens: m.Output, InputModalities: m.Input,
			SupportedEndpoints: p.Endpoints, minimumPlan: m.MinimumPlan,
			InputPricePer1M: m.Pricing.Input, OutputPricePer1M: m.Pricing.Output,
			CacheReadPer1M: m.Pricing.CacheRead,
		}
		if m.Pricing.Input != nil && m.Pricing.Output != nil {
			free := *m.Pricing.Input == 0 && *m.Pricing.Output == 0
			model.IsFree = &free
		}
		for _, effort := range m.Efforts {
			if commandcode.ValidEffort(effort) && !slices.Contains(model.ReasoningLevels, effort) {
				model.ReasoningLevels = append(model.ReasoningLevels, effort)
			}
		}
		models = append(models, model)
	}
	if len(models) == 0 {
		return nil, errors.New("Command Code returned no supported models")
	}
	return models, nil
}

var commandCodePlans = []string{"individual-go", "individual-go-v1", "individual-goat", "individual-pro",
	"individual-pro-v1", "individual-provider", "individual-max", "individual-ultra", "teams-pro"}

// Fallback monthly credit allowances per plan (matching Command Code CLI) used
// when /v1/usage/summary is unavailable or does not report a billing period.
var commandCodePlanMonthlyCredits = map[string]float64{
	"individual-go":       10,
	"individual-go-v1":    10,
	"individual-goat":     70,
	"individual-pro":      30,
	"individual-pro-v1":   80,
	"individual-provider": 15,
	"individual-max":      150,
	"individual-ultra":    300,
	"teams-pro":           40,
}

func commandCodePlan(value string) string {
	id := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "_", "-")
	// Match a complete plan name before a billing-cycle suffix. In
	// particular, GOAT is a different tier from Go.
	for i := len(commandCodePlans) - 1; i >= 0; i-- {
		plan := commandCodePlans[i]
		if id == plan || strings.HasPrefix(id, plan+"-") {
			return plan
		}
	}
	return id
}

// Evaluate the current account against the cached public metadata on each
// quota refresh. Purchased or promotional credits unlock higher tiers. Go
// itself has no Provider API access, even if the account has credits.
func commandCodeAccessibleModels(models []ModelInfo, snap UsageSnapshot) []ModelInfo {
	if snap.PlanType == "individual-go" || snap.PlanType == "individual-go-v1" {
		return nil
	}
	rank := slices.Index(commandCodePlans, snap.PlanType)
	if rank < 0 || snap.commandCodeExtraCredits {
		return models
	}
	return slices.DeleteFunc(models, func(m ModelInfo) bool {
		return slices.Index(commandCodePlans, commandCodePlan(m.minimumPlan)) > rank
	})
}
