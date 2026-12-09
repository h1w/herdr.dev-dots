package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type modelRefreshTestDriver struct {
	HarnessDriver
	models []ModelInfo
	err    error
	calls  int
}

func (d *modelRefreshTestDriver) FetchModels(context.Context) ([]ModelInfo, error) {
	d.calls++
	return d.models, d.err
}

func TestRefreshModelsHandler(t *testing.T) {
	d := &modelRefreshTestDriver{models: []ModelInfo{{ID: "fresh"}}}
	other := &modelRefreshTestDriver{}
	now := time.Now()
	mon := &SlotMonitor{
		cfg:    SlotConfig{ID: "account-1"},
		driver: d,
		snapshot: UsageSnapshot{
			AccountID: "account-1", Status: "error", Error: "quota unavailable",
			UpdatedAt: "usage timestamp", Models: []ModelInfo{{ID: "old"}},
		},
		models: []ModelInfo{{ID: "old"}}, modelsTTL: time.Hour,
		modelsLastAttempt: now, lastAttempt: now, backoffUntil: now.Add(time.Hour),
	}
	handler := refreshModelsHandler(map[string]*SlotMonitor{"account-1": mon, "account-2": {driver: other}})
	request := func(method, account string, wantCode int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, "/models/refresh?account="+account, nil))
		if rec.Code != wantCode {
			t.Fatalf("%s %q returned %d, want %d: %s", method, account, rec.Code, wantCode, rec.Body)
		}
		return rec
	}

	request(http.MethodOptions, "", http.StatusNoContent)
	request(http.MethodGet, "account-1", http.StatusMethodNotAllowed)
	request(http.MethodPost, "", http.StatusNotFound)
	request(http.MethodPost, "missing", http.StatusNotFound)
	rec := request(http.MethodPost, "account-1", http.StatusOK)
	var catalog UsageSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &catalog); err != nil {
		t.Fatal(err)
	}
	if catalog.AccountID != "account-1" || len(catalog.Models) != 1 || catalog.Models[0].ID != "fresh" || catalog.ModelsUpdatedAt == "" {
		t.Fatalf("unexpected refreshed catalog: %+v", catalog)
	}
	if d.calls != 1 || other.calls != 0 {
		t.Fatalf("wrong provider calls: requested=%d other=%d", d.calls, other.calls)
	}
	snap := mon.Get()
	if snap.Status != "error" || snap.Error != "quota unavailable" || snap.UpdatedAt != "usage timestamp" ||
		!mon.lastAttempt.Equal(now) || !mon.backoffUntil.Equal(now.Add(time.Hour)) {
		t.Fatalf("model refresh changed quota state: %+v", snap)
	}

	d.err = errors.New("provider temporarily unavailable")
	request(http.MethodPost, "account-1", http.StatusBadGateway)
	d.err, d.models = nil, nil
	request(http.MethodPost, "account-1", http.StatusBadGateway)
	snap = mon.Get()
	if d.calls != 3 || len(snap.Models) != 1 || snap.Models[0].ID != "fresh" || snap.ModelsUpdatedAt != catalog.ModelsUpdatedAt {
		t.Fatalf("failed refresh discarded last good catalog: calls=%d snapshot=%+v", d.calls, snap)
	}
}
