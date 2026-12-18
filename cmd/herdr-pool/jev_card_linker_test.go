package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"herdr-pool/internal/modelcards"
)

func TestChooseCardLinksBatchResults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := JevSystemOneResponse{Answers: map[string]JevSystemOneAnswer{
			"q0": {Type: "choice", Choice: "0", Confidence: 0.9},
			"q1": {Type: "choice", Choice: "none", Confidence: 0.9},
		}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	backend := JevResolvedBackend{Endpoint: srv.URL, Model: "m"}
	qs := []modelcards.LinkQuestion{
		{Hint: "openai/gpt-4", Candidates: []modelcards.LinkCandidate{{Key: "openai/gpt-4", Canonical: "openai/gpt-4", Release: "2024-01-01"}}},
		{Hint: "anthropic/claude", Candidates: []modelcards.LinkCandidate{{Key: "anthropic/claude", Canonical: "anthropic/claude", Release: "2024-02-02"}}},
	}
	got, err := chooseCardLinks(context.Background(), backend, qs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != 0 || got[1] != -1 {
		t.Fatalf("got %v", got)
	}
}

func TestChooseCardLinksInvalidDateTargetUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := JevSystemOneResponse{Answers: map[string]JevSystemOneAnswer{
			"q0": {Type: "choice", Choice: "9", Confidence: 0.9},
		}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	backend := JevResolvedBackend{Endpoint: srv.URL, Model: "m"}

	// invalid release date should not send
	called := false
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true; w.WriteHeader(500) }))
	defer srv2.Close()
	b2 := JevResolvedBackend{Endpoint: srv2.URL, Model: "m"}
	qs := []modelcards.LinkQuestion{{Hint: "a/b", Candidates: []modelcards.LinkCandidate{{Key: "a/b", Canonical: "a/b", Release: "not-a-date"}}}}
	if _, err := chooseCardLinks(context.Background(), b2, qs); err == nil || called {
		t.Fatalf("expected validation error, called=%v", called)
	}

	// unsafe target should not send
	qs2 := []modelcards.LinkQuestion{{Hint: "bad target", Candidates: []modelcards.LinkCandidate{{Key: "a/b", Canonical: "a/b"}}}}
	if _, err := chooseCardLinks(context.Background(), b2, qs2); err == nil {
		t.Fatal("expected unsafe hint error")
	}

	// unknown choice from server
	qs3 := []modelcards.LinkQuestion{{Hint: "a/b", Candidates: []modelcards.LinkCandidate{{Key: "a/b", Canonical: "a/b", Release: "2024-01-01"}}}}
	if _, err := chooseCardLinks(context.Background(), backend, qs3); err == nil {
		t.Fatal("expected unknown choice error")
	}
}

func TestChooseCardLinksTie(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := JevSystemOneResponse{Answers: map[string]JevSystemOneAnswer{
			"q0": {Type: "choice", Choice: "", Confidence: 0.9, Probabilities: map[string]float64{"0": 0.5, "none": 0.5}},
		}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	backend := JevResolvedBackend{Endpoint: srv.URL, Model: "m"}
	qs := []modelcards.LinkQuestion{{Hint: "a/b", Candidates: []modelcards.LinkCandidate{{Key: "a/b", Canonical: "a/b", Release: "2024-01-01"}}}}
	_, err := chooseCardLinks(context.Background(), backend, qs)
	if err == nil {
		t.Fatal("expected tie error")
	}
}

func TestChooseCardLinksRedactedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = w.Write([]byte("secret-token should not leak"))
	}))
	defer srv.Close()
	backend := JevResolvedBackend{Endpoint: srv.URL, Model: "m", apiKey: "secret-token"}
	qs := []modelcards.LinkQuestion{{Hint: "a/b", Candidates: []modelcards.LinkCandidate{{Key: "a/b", Canonical: "a/b", Release: "2024-01-01"}}}}
	_, err := chooseCardLinks(context.Background(), backend, qs)
	if err == nil {
		t.Fatal("expected error")
	}
	if contains(err.Error(), "secret-token") {
		t.Fatalf("secret leaked: %v", err)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
