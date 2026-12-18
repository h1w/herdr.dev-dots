package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"herdr-pool/internal/hindroute"
)

func TestRefreshRegisteredProviderModelsMergesDiscoveryAndManifest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Errorf("unexpected catalog request: %s %s auth=%q", r.Method, r.URL.String(), r.Header.Get("Authorization"))
		}
		_, _ = fmt.Fprint(w, `{"data":[{"id":"vendor/model:latest","name":"Discovered","context_window":65536,"max_output_tokens":65536,"input_modalities":["text","image","audio"],"unknown_field":{"ignored":true},"reasoning_levels":["low"]},{"id":"vendor/second","max_output_tokens":"bad","input_modalities":null},{"id":"vendor/image-only","max_output_tokens":null,"input_modalities":["image"]},{"id":"vendor/audio-only","max_output_tokens":{},"input_modalities":["audio"]},{"id":"vendor/mixed-invalid","max_output_tokens":-3,"input_modalities":["image",9,"video"]},{"id":"vendor/{env:KEY}"},{"id":"vendor/unsafe-name","name":"{file:/private/model-name}"},{"id":"vendor/secret-name","name":"fixture-key from upstream"},{"id":"fixture-key-leak"}]}`)
	}))
	defer server.Close()
	p := routerTestPaths(t)
	provider := hindroute.APIProvider{ID: "custom-fixture", Label: "Fixture", BaseURL: server.URL + "/v1", Models: []hindroute.Model{
		{ID: "vendor/model:latest", Name: "Manifest name", ReasoningLevels: []string{"low", "high"}},
		{ID: "vendor/manual:tag", Name: "Manual"},
	}}
	if err := saveAPIProviders(p.ConfigDir, []hindroute.APIProvider{provider}); err != nil {
		t.Fatal(err)
	}
	keys := APIKeyConfig{Keys: []APIKeyEntry{{ID: "api-custom-fixture-1", APIKey: "fixture-key", Enabled: true}}}
	if err := saveAPIKeyConfig(p, registeredAPIKeyProviderFrom(provider), keys); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(p.ConfigDir, provider.ID+".json")
	keyBefore, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	count, err := refreshRegisteredProviderCatalog(p, registeredAPIKeyProviderFrom(provider), "")
	if err != nil || count != 7 {
		t.Fatalf("refresh returned count=%d, err=%v", count, err)
	}
	if _, err := os.Stat(registeredProviderCatalogPath(p, provider.ID)); err != nil {
		t.Fatalf("provider catalog missing from dedicated cache directory: %v", err)
	}
	keyAfter, err := os.ReadFile(keyPath)
	if err != nil || string(keyAfter) != string(keyBefore) {
		t.Fatalf("refresh changed credential file: err=%v", err)
	}
	models := opencodeAPIModelCatalog(p, registeredAPIKeyProviderFrom(provider))
	if len(models) != 8 || models[0].ID != provider.ID+"/vendor/model:latest" || models[0].Name != "Manifest name" || models[0].ContextWindow != 65536 || models[0].MaxOutputTokens != 65536 || !slices.Equal(models[0].InputModalities, []string{"text", "image"}) || len(models[0].ReasoningLevels) != 2 ||
		models[1].ID != provider.ID+"/vendor/second" || models[1].MaxOutputTokens != 0 || len(models[1].InputModalities) != 0 ||
		models[2].ID != provider.ID+"/vendor/image-only" || !slices.Equal(models[2].InputModalities, []string{"image"}) || models[2].MaxOutputTokens != 0 ||
		models[3].ID != provider.ID+"/vendor/audio-only" || len(models[3].InputModalities) != 0 || models[3].MaxOutputTokens != 0 ||
		models[4].ID != provider.ID+"/vendor/mixed-invalid" || !slices.Equal(models[4].InputModalities, []string{"image"}) || models[4].MaxOutputTokens != 0 ||
		models[5].ID != provider.ID+"/vendor/unsafe-name" || models[5].Name != "vendor/unsafe-name" ||
		models[6].ID != provider.ID+"/vendor/secret-name" || models[6].Name != "vendor/secret-name" || models[7].ID != provider.ID+"/vendor/manual:tag" || models[7].Name != "Manual" {
		t.Fatalf("unexpected merged model catalog: %+v", models)
	}
	cacheBytes, err := os.ReadFile(registeredProviderCatalogPath(p, provider.ID))
	if err != nil || strings.Contains(string(cacheBytes), "fixture-key") || strings.Contains(string(cacheBytes), "{env:") || strings.Contains(string(cacheBytes), "{file:") ||
		strings.Contains(string(cacheBytes), `"reasoning_levels":["low"]`) {
		t.Fatalf("cache retained secret/interpolation/reasoning metadata: err=%v cache=%s", err, cacheBytes)
	}
	if got := workerAPIModelID(registeredAPIKeyProviderFrom(provider), provider.ID+"/vendor/second"); got != "vendor/second" {
		t.Fatalf("discovered ID was rejected by model validation: %q", got)
	}
	routerTestFile(t, filepath.Join(p.ConfigDir, "hindsight-model-priority.json"), `{"revision":1,"entries":[]}`)
	reg, err := loadRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := readRouterModels(p, reg, "")
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, entry := range catalog.Providers {
		if entry.ID == provider.ID {
			for _, model := range entry.Models {
				if model.ID == "vendor/second" {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatalf("Hindsight model chooser omitted discovered model: %+v", catalog.Providers)
	}
}

func TestRefreshRegisteredProviderModelsKeepsCacheOnFailureAndDoesNotFollowRedirect(t *testing.T) {
	redirected := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected = true }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-secret" {
			t.Errorf("missing bearer credential")
		}
		http.Redirect(w, r, target.URL+"/models", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	p := routerTestPaths(t)
	provider := apiKeyProvider{ID: "custom-safe", Label: "Safe", BaseURL: server.URL, OpenCode: true}
	path := registeredProviderCatalogPath(p, provider.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	old := []ModelInfoSnap{{ID: provider.ID + "/old-model", Name: "Old"}}
	encoded, _ := json.Marshal(registeredProviderCatalogCache{BaseURL: provider.BaseURL, Models: old})
	if err := os.WriteFile(path, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	if err := saveAPIKeyConfig(p, provider, APIKeyConfig{Keys: []APIKeyEntry{{ID: "api-custom-safe-1", APIKey: "fixture-secret", Enabled: true}}}); err != nil {
		t.Fatal(err)
	}
	_, err := refreshRegisteredProviderCatalog(p, provider, "")
	if err == nil || strings.Contains(err.Error(), "fixture-secret") || strings.Contains(err.Error(), target.URL) {
		t.Fatalf("unsafe or missing refresh error: %v", err)
	}
	if redirected {
		t.Fatal("catalog client followed redirect and forwarded credentials")
	}
	got := loadRegisteredProviderCatalog(p, provider)
	if len(got) != 1 || got[0].ID != old[0].ID {
		t.Fatalf("failed refresh replaced old cache: %+v", got)
	}
}

func TestRegisteredProviderCatalogCacheIsBoundToBaseURL(t *testing.T) {
	p := routerTestPaths(t)
	path := registeredProviderCatalogPath(p, "custom-bound")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(registeredProviderCatalogCache{BaseURL: "https://old.example/v1", Models: []ModelInfoSnap{{ID: "custom-bound/stale"}}})
	if err := os.WriteFile(path, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	if models := loadRegisteredProviderCatalog(p, apiKeyProvider{ID: "custom-bound", BaseURL: "https://new.example/v1"}); len(models) != 0 {
		t.Fatalf("stale URL-bound cache was served: %+v", models)
	}
}

func TestRefreshRegisteredProviderUsesAssignedProxy(t *testing.T) {
	proxySeen := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxySeen = r.Header.Get("Proxy-Authorization") == "Basic dXNlcjpwcm94eS1zZWNyZXQ=" && strings.Contains(r.RequestURI, "upstream.fixture/v1/models")
		_, _ = fmt.Fprint(w, `{"data":[{"id":"through-proxy"}]}`)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL.User = url.UserPassword("user", "proxy-secret")
	p := routerTestPaths(t)
	p.RegistryFile = filepath.Join(p.ConfigDir, "accounts.json")
	provider := hindroute.APIProvider{ID: "custom-proxy", Label: "Proxy", BaseURL: "http://upstream.fixture/v1", Models: []hindroute.Model{}}
	if err := saveAPIProviders(p.ConfigDir, []hindroute.APIProvider{provider}); err != nil {
		t.Fatal(err)
	}
	if err := saveRegistry(p, Registry{Proxies: []ProxyEntry{{ID: "proxy-1", URL: proxyURL.String()}}}); err != nil {
		t.Fatal(err)
	}
	keyProvider := registeredAPIKeyProviderFrom(provider)
	if err := saveAPIKeyConfig(p, keyProvider, APIKeyConfig{Keys: []APIKeyEntry{{ID: "api-custom-proxy-1", APIKey: "fixture-key", Enabled: true, ProxyID: "proxy-1"}}}); err != nil {
		t.Fatal(err)
	}
	count, err := refreshRegisteredProviderCatalog(p, keyProvider, "")
	if err != nil || count != 1 || !proxySeen {
		t.Fatalf("assigned proxy was not used: count=%d proxySeen=%v err=%v", count, proxySeen, err)
	}
}

func TestRefreshRegisteredProviderDoesNotBypassMissingAssignedProxy(t *testing.T) {
	directHit := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directHit = true
		_, _ = fmt.Fprint(w, `{"data":[{"id":"must-not-fetch-directly"}]}`)
	}))
	defer server.Close()
	p := routerTestPaths(t)
	p.RegistryFile = filepath.Join(p.ConfigDir, "accounts.json")
	provider := apiKeyProvider{ID: "custom-missing-proxy", Label: "Missing Proxy", BaseURL: server.URL, OpenCode: true}
	if err := saveAPIKeyConfig(p, provider, APIKeyConfig{Keys: []APIKeyEntry{{ID: "api-custom-missing-proxy-1", APIKey: "fixture-key", Enabled: true, ProxyID: "deleted-proxy"}}}); err != nil {
		t.Fatal(err)
	}
	_, err := refreshRegisteredProviderCatalog(p, provider, "")
	if err == nil || !strings.Contains(err.Error(), "configured proxy is missing") || directHit {
		t.Fatalf("missing proxy was bypassed: directHit=%v err=%v", directHit, err)
	}
}
