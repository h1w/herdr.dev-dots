package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	sandbaseOfficialBaseURL = "https://api.sandbase.ai/v1"
	sandbaseDetailLimit     = 8
	sandbaseDetailBytes     = 64 << 10
	sandbaseDetailTimeout   = 3 * time.Second
	sandbaseModelsURL       = "https://api.sandbase.ai/api/models?type=llm"
	sandbaseModelsBytes     = 1 << 20
)

// The authenticated model list contains only IDs, owners and creation times.
// Enrich selected entries at refresh time. A listing's publishing timestamp
// does not identify a rolling model's checkpoint.
func enrichSandbaseModels(ctx context.Context, client *http.Client, key string, provider apiKeyProvider, selected []string, models []ModelInfoSnap) {
	if provider.BaseURL != sandbaseOfficialBaseURL || len(selected) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, sandbaseDetailTimeout)
	defer cancel()
	indexes := make(map[string]int, len(models))
	for i := range models {
		indexes[models[i].ID] = i
	}
	count := 0
	missingContext := make(map[sandbaseIdentity]int)
	for _, id := range cleanModelIDList(selected) {
		if count >= sandbaseDetailLimit || ctx.Err() != nil {
			break
		}
		index, listed := indexes[id]
		raw := workerAPIModelID(provider, id)
		if !listed || !sandbaseModelPath.MatchString(raw) {
			continue
		}
		count++
		facts, ok := fetchSandbaseDetail(ctx, client, key, provider, raw)
		if !ok {
			continue
		}
		model := &models[index]
		if model.ContextWindow == 0 && facts.context == 0 {
			missingContext[sandbaseIdentity{raw, facts.id}] = index
		}
		if facts.maxOutput > 0 && model.MaxOutputTokens == 0 {
			model.MaxOutputTokens = facts.maxOutput
		}
		if facts.context > 0 && model.ContextWindow == 0 {
			model.ContextWindow = facts.context
		}
		if facts.image && !slices.Contains(model.InputModalities, "image") {
			model.InputModalities = append(model.InputModalities, "image")
		}
		if facts.paid && model.IsFree == nil {
			model.IsFree = boolPtr(false)
		}
		if facts.free && model.IsFree == nil && !hasPositiveCatalogPrice(*model) {
			model.IsFree = boolPtr(true)
		}
	}
	if len(missingContext) > 0 && ctx.Err() == nil {
		contexts := fetchSandbasePublicContexts(ctx, client)
		for identity, index := range missingContext {
			if limit := contexts[identity]; limit > 0 && models[index].ContextWindow == 0 {
				models[index].ContextWindow = limit
			}
		}
	}
}

var (
	sandbaseModelPath   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]*(/[a-zA-Z0-9][a-zA-Z0-9._:-]*)*$`)
	sandbaseContextLine = regexp.MustCompile(`^- Context window: ([1-9][0-9]*|[1-9][0-9]{0,2}(,[0-9]{3})+) tokens[.]$`)
)

type sandbaseFacts struct {
	id        string
	maxOutput int64
	context   int64
	image     bool
	paid      bool
	free      bool
}

func fetchSandbaseDetail(ctx context.Context, client *http.Client, key string, provider apiKeyProvider, raw string) (sandbaseFacts, bool) {
	if provider.BaseURL != sandbaseOfficialBaseURL || !sandbaseModelPath.MatchString(raw) {
		return sandbaseFacts{}, false
	}
	// IDs contain a literal slash. The allow-list above excludes dot segments,
	// queries, fragments and escapes. The catalog client rejects redirects.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sandbaseOfficialBaseURL+"/models/"+raw, nil)
	if err != nil {
		return sandbaseFacts{}, false
	}
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		return sandbaseFacts{}, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Request == nil || res.Request.URL.String() != req.URL.String() {
		return sandbaseFacts{}, false
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, sandbaseDetailBytes+1))
	if err != nil || len(body) > sandbaseDetailBytes {
		return sandbaseFacts{}, false
	}
	var detail struct {
		ID           string   `json:"id"`
		Name         string   `json:"name"`
		Enabled      bool     `json:"enabled"`
		Capabilities []string `json:"capability_tags"`
		Schema       struct {
			Properties map[string]struct {
				Type    string      `json:"type"`
				Maximum json.Number `json:"maximum"`
			} `json:"properties"`
		} `json:"unified_schema"`
		Card struct {
			Prompt     string          `json:"prompt_token_price"`
			Completion string          `json:"completion_token_price"`
			Free       *bool           `json:"free_quota_eligible"`
			Formula    string          `json:"price_formula"`
			Reasoning  json.RawMessage `json:"reasoning_price"`
			BasePrice  json.RawMessage `json:"base_price"`
			Markup     json.RawMessage `json:"markup_ratio"`
			Readme     string          `json:"readme"`
		} `json:"model_card"`
	}
	if json.Unmarshal(body, &detail) != nil || detail.Name != raw || !detail.Enabled || detail.ID == "" {
		return sandbaseFacts{}, false
	}
	var facts sandbaseFacts
	facts.id = detail.ID
	if prop, ok := detail.Schema.Properties["max_tokens"]; ok && prop.Type == "integer" {
		if n, err := strconv.ParseInt(string(prop.Maximum), 10, 64); err == nil && n > 0 && n <= 1_000_000 {
			facts.maxOutput = n
		}
	}
	facts.image = slices.Contains(detail.Capabilities, "vision")
	// Some model cards publish an exact limit. Other descriptions use
	// rounded numbers, so only accept the explicit context line.
	for _, line := range strings.Split(detail.Card.Readme, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "- Context window:") {
			continue
		}
		match := sandbaseContextLine.FindStringSubmatch(line)
		if facts.context != 0 || match == nil {
			facts.context = 0
			break
		}
		n, err := strconv.ParseInt(strings.ReplaceAll(match[1], ",", ""), 10, 64)
		if err != nil || n <= 0 || n > 10_000_000 {
			break
		}
		facts.context = n
	}
	positivePrice := func(s string) bool {
		n, err := strconv.ParseFloat(s, 64)
		return err == nil && n > 0 && n < 1e9
	}
	facts.paid = !strings.HasSuffix(raw, ":free") && !strings.HasSuffix(raw, "-free") &&
		detail.Card.Free != nil && !*detail.Card.Free &&
		(positivePrice(detail.Card.Prompt) || positivePrice(detail.Card.Completion))
	// Quota eligibility is separate from pricing. An explicitly zero-priced
	// LLM can still require an eligible account before inference succeeds.
	noExtraPrice := nullOrMissing(detail.Card.Reasoning) && nullOrMissing(detail.Card.BasePrice) && nullOrMissing(detail.Card.Markup)
	facts.free = strings.HasSuffix(raw, ":free") && detail.Card.Free != nil &&
		detail.Card.Prompt == "0" && detail.Card.Completion == "0" && noExtraPrice &&
		detail.Card.Formula == "usage.prompt_tokens * 0 / 1000000 + usage.completion_tokens * 0 / 1000000"
	return facts, true
}

type sandbaseIdentity struct{ name, id string }

// A single unauthenticated listing covers all selected models whose
// individual cards omit the context. Both name and ID must match.
func fetchSandbasePublicContexts(ctx context.Context, client *http.Client) map[sandbaseIdentity]int64 {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sandbaseModelsURL, nil)
	if err != nil {
		return nil
	}
	res, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Request == nil || res.Request.URL.String() != req.URL.String() {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, sandbaseModelsBytes+1))
	if err != nil || len(body) > sandbaseModelsBytes {
		return nil
	}
	var response struct {
		Code *int `json:"code"`
		Data []struct {
			Name    string `json:"name"`
			Type    string `json:"type"`
			ID      string `json:"id"`
			Enabled bool   `json:"enabled"`
			Context int64  `json:"context_length"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &response) != nil || response.Code == nil || *response.Code != 0 {
		return nil
	}
	contexts := map[sandbaseIdentity]int64{}
	for _, item := range response.Data {
		key := sandbaseIdentity{item.Name, item.ID}
		// Mark ambiguous or unusable entries as zero even if a later
		// duplicate supplies a valid limit.
		_, duplicate := contexts[key]
		if !duplicate && item.Type == "llm" && item.Enabled && item.Context > 0 && item.Context <= 10_000_000 {
			contexts[key] = item.Context
		} else {
			contexts[key] = 0
		}
	}
	return contexts
}

func nullOrMissing(value json.RawMessage) bool {
	return len(value) == 0 || string(value) == "null"
}

func hasPositiveCatalogPrice(model ModelInfoSnap) bool {
	return model.InputPricePer1M != nil && *model.InputPricePer1M > 0 ||
		model.OutputPricePer1M != nil && *model.OutputPricePer1M > 0
}
