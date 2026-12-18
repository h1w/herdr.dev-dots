package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"herdr-pool/internal/hindroute"
)

const googleOpencodeProvider = "google"

var googleChatID = regexp.MustCompile(`^(gemini|gemma)-[a-z0-9][a-z0-9.-]*$`)

func googleStudioModelID(id string) string {
	raw, ok := strings.CutPrefix(id, googleOpencodeProvider+"/")
	if !ok || !googleChatID.MatchString(raw) {
		return ""
	}
	// Some media-only models also advertise generateContent.
	for _, part := range strings.Split(raw, "-") {
		switch part {
		case "image", "tts", "audio", "nativeaudio", "live", "robotics", "computer", "aqa", "embedding":
			return ""
		}
	}
	return raw
}

func fetchGoogleStudioCatalog(ctx context.Context, client *http.Client, endpoint, key string) ([]ModelInfoSnap, error) {
	var models []ModelInfoSnap
	seenModels, seenTokens := map[string]bool{}, map[string]bool{}
	for token := ""; ; {
		dest, err := url.Parse(endpoint)
		if err != nil {
			return nil, err
		}
		query := dest.Query()
		if token != "" {
			query.Set("pageToken", token)
		}
		dest.RawQuery = query.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dest.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("x-goog-api-key", key)
		res, err := client.Do(req)
		if err != nil {
			// Do not surface credential-bearing headers, proxy URLs or responses.
			return nil, fmt.Errorf("could not connect to Gemini model catalog")
		}
		var page struct {
			Models []struct {
				Name, DisplayName          string
				InputTokenLimit            int64
				OutputTokenLimit           json.RawMessage `json:"outputTokenLimit"`
				SupportedGenerationMethods []string
			}
			NextPageToken string
		}
		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			return nil, fmt.Errorf("Gemini model catalog returned HTTP %d", res.StatusCode)
		}
		err = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&page)
		res.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("could not decode Gemini model catalog")
		}
		for _, model := range page.Models {
			raw, ok := strings.CutPrefix(model.Name, "models/")
			id := googleOpencodeProvider + "/" + raw
			if !ok || googleStudioModelID(id) == "" || seenModels[id] ||
				!slices.Contains(model.SupportedGenerationMethods, "generateContent") {
				continue
			}
			seenModels[id] = true
			models = append(models, ModelInfoSnap{ID: id, Name: model.DisplayName, Type: "chat",
				Group: googleStudioKeys.Label, ContextWindow: model.InputTokenLimit, MaxOutputTokens: catalogPositiveInt64(model.OutputTokenLimit)})
		}
		token = page.NextPageToken
		if token == "" {
			break
		}
		if seenTokens[token] {
			return nil, fmt.Errorf("Gemini model catalog returned a repeated page token")
		}
		seenTokens[token] = true
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("Gemini returned no supported chat models")
	}
	return models, nil
}

func refreshGoogleStudioCatalog(p Paths, keyID string) (int, error) {
	reg, err := loadRegistry(p)
	if err != nil {
		return 0, err
	}
	cfg, err := loadAPIKeyConfig(p, googleStudioKeys, "")
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var lastErr error
	for _, key := range cfg.Keys {
		if (keyID != "" && key.ID != keyID) || (keyID == "" && !key.Enabled && !key.AllowHerdr) || !validAPIKey(key.APIKey) {
			continue
		}
		proxy, _, found := findProxyByID(reg.Proxies, key.ProxyID)
		var proxyURL *url.URL
		if key.ProxyID != "" {
			if !found {
				lastErr = fmt.Errorf("%s: configured proxy is missing", key.ID)
				continue
			}
			proxyURL, err = url.Parse(proxy.URL)
			if err != nil {
				lastErr = fmt.Errorf("%s: invalid configured proxy", key.ID)
				continue
			}
		}
		transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		client := &http.Client{Transport: transport, Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		models, err := fetchGoogleStudioCatalog(ctx, client, hindroute.GoogleGeminiBaseURL+"/models", key.APIKey)
		transport.CloseIdleConnections()
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", key.ID, err)
			continue
		}
		if err := saveWorkerAPICatalog(p, googleStudioKeys, models); err != nil {
			return 0, err
		}
		return len(models), nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("add a Google AI Studio key in Accounts first")
	}
	return 0, lastErr
}

func cmdRefreshGoogleStudioCatalog(p Paths, args []string) {
	keyID := ""
	if len(args) > 0 {
		keyID = args[0]
	}
	count, err := refreshGoogleStudioCatalog(p, keyID)
	if err != nil {
		fatal("refresh Google AI Studio models: %v", err)
	}
	printJSON(map[string]int{"models": count})
}
