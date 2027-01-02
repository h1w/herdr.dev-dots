package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestFetchJevModels(t *testing.T) {
	for _, tt := range []struct {
		provider string
		payload  string
		want     []jevCatalogModel
	}{
		{JevProviderTypesafe, `{"models":[{"name":"jev-latest"},{"name":"jev-1.14.0"},{"name":"jev-latest"}]}`,
			[]jevCatalogModel{{"jev-latest", "jev-latest"}, {"jev-1.14.0", "jev-1.14.0"}}},
		{JevProviderOpencodeZen, `{"data":[{"id":"chat","type":"chat"},{"id":"image","type":"image"},{"id":"model-decision","name":"Decision Model","type":"decision"},{"id":"jev-1.13-free"}]}`,
			[]jevCatalogModel{{"model-decision", "Decision Model"}, {"jev-1.13-free", "jev-1.13-free"}}},
		{JevProviderOpencodeGo, `{"data":[{"id":"chat","type":"chat"}]}`, nil},
	} {
		t.Run(tt.provider, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer test-key" {
					t.Errorf("expected an authenticated GET to the catalog")
				}
				_, _ = io.WriteString(w, tt.payload)
			}))
			defer server.Close()
			got, err := fetchJevModels(context.Background(), server.Client(), server.URL, JevResolvedBackend{
				Provider: tt.provider, apiKey: "test-key",
			})
			if (err != nil) != (tt.want == nil) || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v (%v), want %+v", got, err, tt.want)
			}
		})
	}
}

func TestFetchJevCatalogTriesAlternativesAfterFallbacks(t *testing.T) {
	var attempts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		attempts = append(attempts, key)
		if key != "alt-key" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"jev-alt","name":"Alt","type":"decision"}]}`)
	}))
	defer server.Close()
	backend := JevResolvedBackend{
		Provider: JevProviderTypesafe, Model: "jev-latest", apiKey: "primary-key",
		fallbacks:    []JevResolvedBackend{{Provider: JevProviderTypesafe, Model: "jev-latest", apiKey: "fallback-key"}},
		alternatives: []JevResolvedBackend{{Provider: JevProviderOpencodeZen, Model: "jev-alt", apiKey: "alt-key"}},
	}
	chosen, models, err := fetchJevCatalog(context.Background(), backend, func(JevResolvedBackend) string { return server.URL })
	if err != nil || chosen.Provider != JevProviderOpencodeZen || len(models) != 1 || models[0].ID != "jev-alt" {
		t.Fatalf("catalog chosen=%+v models=%+v err=%v", chosen, models, err)
	}
	if !reflect.DeepEqual(attempts, []string{"primary-key", "fallback-key", "alt-key"}) {
		t.Fatalf("catalog attempts = %v", attempts)
	}
}
