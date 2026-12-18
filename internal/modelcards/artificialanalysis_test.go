package modelcards

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func aaFixtureFetch(t *testing.T) (Fetch, *[]recordedRequest) {
	t.Helper()
	page1 := readFixture(t, "aa-models-free-page1.json")
	page2 := readFixture(t, "aa-models-free-page2.json")
	return recordingFetch(t, func(path string, query url.Values) (string, error) {
		if path != aaFreeModelsPath {
			t.Errorf("path = %q, want %q", path, aaFreeModelsPath)
		}
		switch query.Get("page") {
		case "1":
			return page1, nil
		case "2":
			return page2, nil
		default:
			return "", fmt.Errorf("unexpected page %q", query.Get("page"))
		}
	})
}

func TestArtificialAnalysisExactEffortOnly(t *testing.T) {
	get, calls := aaFixtureFetch(t)
	targets := []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-02", Levels: []string{"high"}},
		{Canonical: "zhipuai/glm-5.3-flash", Release: "2026-08-26", Levels: []string{"low", "high"}},
		{Canonical: "openai/gpt-6-luna", Release: "2026-09-22"},
		{Canonical: "mystery/model"},
	}
	got, err := ArtificialAnalysis(context.Background(), get, targets)
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if len(*calls) != 2 {
		t.Fatalf("requests = %d, want 2 pages", len(*calls))
	}

	gemini := got["google/gemini-3.8-flash"]
	if gemini.AA["high"] != 31 {
		t.Errorf("gemini AA = %+v, want high=31", gemini.AA)
	}
	if len(gemini.AA) != 1 {
		t.Errorf("gemini AA = %+v, want only the exact high effort", gemini.AA)
	}
	if gemini.FC2 != nil {
		t.Errorf("FC2 = %+v, want unknown without harness and effort binding", gemini.FC2)
	}
	if gemini.Method != "AA Intelligence Index v5" || gemini.Attribution != "Artificial Analysis" {
		t.Errorf("provenance = %q / %q", gemini.Method, gemini.Attribution)
	}

	glm := got["zhipuai/glm-5.3-flash"]
	if len(glm.AA) != 1 || glm.AA["high"] != 25 {
		t.Errorf("glm AA = %+v, want only high=25; max must not move to low or high", glm.AA)
	}

	luna := got["openai/gpt-6-luna"]
	if len(luna.AA) != 1 || luna.AA[aaDefaultEffort] != 0 {
		t.Errorf("luna AA = %+v, want default=0 (zero is not missing)", luna.AA)
	}

	if _, ok := got["mystery/model"]; ok {
		t.Errorf("mystery = %+v, want absent for a null index", got["mystery/model"])
	}
}

func TestArtificialAnalysisNeverTransfersDefaultOrMax(t *testing.T) {
	get, _ := aaFixtureFetch(t)
	targets := []Target{
		{Canonical: "openai/gpt-6-luna", Release: "2026-09-22", Levels: []string{"high"}},
		{Canonical: "zhipuai/glm-5.3-flash", Release: "2026-08-26", Levels: []string{"low"}},
	}
	got, err := ArtificialAnalysis(context.Background(), get, targets)
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want no transferred values", got)
	}
}

func TestArtificialAnalysisReleaseDateMismatch(t *testing.T) {
	get, _ := aaFixtureFetch(t)
	diagnostic := &sourceDiagnostic{}
	got, err := ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "google/gemini-3.8-flash", Release: "2026-09-03", Levels: []string{"high"}, diagnostic: diagnostic},
	})
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want a verified miss for a release mismatch", got)
	}
	if diagnostic.Reason != "release_mismatch" || diagnostic.SourceRelease != "2026-09-02" {
		t.Fatalf("diagnostic = %+v", diagnostic)
	}
}

func TestArtificialAnalysisNonV5IsNotTransferred(t *testing.T) {
	body := readFixture(t, "aa-models-free-v4.json")
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return body, nil })
	got, err := ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "zhipuai/glm-5.3-flash", Release: "2026-08-26", Levels: []string{"high"}},
	})
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want no values from a non-v5 index", got)
	}
}

func TestArtificialAnalysisInconsistentPaginationIsInvalid(t *testing.T) {
	body := aaPageJSON(1, 2, false, 5)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return body, nil })
	_, err := ArtificialAnalysis(context.Background(), get, []Target{{Canonical: "vendor/model"}})
	if err == nil || !strings.Contains(err.Error(), "inconsistent") {
		t.Fatalf("error = %v, want pagination inconsistency", err)
	}
}

func TestArtificialAnalysisPageBoundIsEnforced(t *testing.T) {
	body := aaPageJSON(1, aaMaxPages+1, true, 5)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return body, nil })
	_, err := ArtificialAnalysis(context.Background(), get, []Target{{Canonical: "vendor/model"}})
	if err == nil || !strings.Contains(err.Error(), "bound") {
		t.Fatalf("error = %v, want page bound error", err)
	}
}

func TestArtificialAnalysisTransportError(t *testing.T) {
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return "", errors.New("offline") })
	got, err := ArtificialAnalysis(context.Background(), get, []Target{{Canonical: "vendor/model"}})
	if err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("error = %v, want transport error", err)
	}
	if got != nil {
		t.Errorf("results = %+v, want nil on an incomplete page set", got)
	}
}

func TestArtificialAnalysisMalformedRowIsSkipped(t *testing.T) {
	row := map[string]any{
		"id":            "m1",
		"name":          "No Slug (High)",
		"model_creator": map[string]any{"name": "Acme"},
		"evaluations":   map[string]any{"artificial_analysis_intelligence_index": 10},
	}
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return aaPageJSON(1, 1, false, 5, row), nil
	})
	got, err := ArtificialAnalysis(context.Background(), get, []Target{{Canonical: "acme/no-slug"}})
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v, want the malformed row skipped", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want no match", got)
	}
}

func TestArtificialAnalysisMalformedUnrelatedRowDoesNotBlock(t *testing.T) {
	broken := map[string]any{
		"id":            "broken",
		"name":          "Broken (High)",
		"slug":          "broken",
		"model_creator": map[string]any{"name": "Acme"},
		"evaluations":   nil,
	}
	good := aaRowJSON("good", "Good (High)", "good", "Acme", "2026-01-01", 42)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return aaPageJSON(1, 1, false, 5, broken, good), nil
	})
	got, err := ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "acme/good", Release: "2026-01-01", Levels: []string{"high"}},
	})
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if got["acme/good"].AA["high"] != 42 {
		t.Errorf("AA = %+v, want the valid row", got["acme/good"].AA)
	}
}

func TestArtificialAnalysisMalformedRelatedRowKeepsOtherResults(t *testing.T) {
	broken := map[string]any{
		"id":            "broken",
		"name":          "Broken (High)",
		"slug":          "broken",
		"model_creator": map[string]any{"name": "Acme"},
		"evaluations":   nil,
	}
	good := aaRowJSON("good", "Good (High)", "good", "Acme", "2026-01-01", 42)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return aaPageJSON(1, 1, false, 5, broken, good), nil
	})
	got, err := ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "acme/broken", Release: "2026-01-01", Levels: []string{"high"}},
		{Canonical: "acme/good", Release: "2026-01-01", Levels: []string{"high"}},
	})
	if err == nil {
		t.Fatal("error = nil, want a malformed-row error for the requested model")
	}
	if got["acme/good"].AA["high"] != 42 {
		t.Errorf("AA = %+v, want the valid target kept alongside the error", got["acme/good"].AA)
	}
}

func TestArtificialAnalysisConflictingDuplicateRowsAreInvalid(t *testing.T) {
	first := aaRowJSON("x", "Shared (High)", "shared", "Acme", "2026-01-01", 10)
	second := aaRowJSON("x", "Shared (High)", "shared", "Acme", "2026-01-01", 20)
	get, _ := recordingFetch(t, func(path string, query url.Values) (string, error) {
		if query.Get("page") == "1" {
			return aaPageJSON(1, 2, true, 5, first), nil
		}
		return aaPageJSON(2, 2, false, 5, second), nil
	})
	_, err := ArtificialAnalysis(context.Background(), get, []Target{{Canonical: "acme/shared", Levels: []string{"high"}}})
	if err == nil || !strings.Contains(err.Error(), "ambiguous values") {
		t.Fatalf("error = %v, want duplicate conflict", err)
	}
}

func TestArtificialAnalysisCreatorFiltersRows(t *testing.T) {
	acme := aaRowJSON("a", "Shared (High)", "shared", "Acme", "2026-01-01", 10)
	other := aaRowJSON("b", "Shared (High)", "shared", "Other", "2026-01-01", 20)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return aaPageJSON(1, 1, false, 5, acme, other), nil
	})
	got, err := ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "acme/shared", Levels: []string{"high"}},
	})
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if got["acme/shared"].AA["high"] != 10 {
		t.Errorf("AA = %+v, want the Acme row", got["acme/shared"].AA)
	}
}

func TestArtificialAnalysisWrongCreatorIsNotAssigned(t *testing.T) {
	row := aaRowJSON("a", "Shared (High)", "shared", "Other", "2026-01-01", 20)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return aaPageJSON(1, 1, false, 5, row), nil
	})
	got, err := ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "acme/shared", Levels: []string{"high"}},
	})
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want no score from a conflicting creator", got)
	}
}

func TestArtificialAnalysisCreatorAliasIsAccepted(t *testing.T) {
	row := aaRowJSON("a", "GLM-5.3-Flash (High)", "glm-5-3-flash", "Z.ai", "2026-08-26", 25)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return aaPageJSON(1, 1, false, 5, row), nil
	})
	got, err := ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "zhipuai/glm-5.3-flash", Release: "2026-08-26", Levels: []string{"low", "high"}},
	})
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if got["zhipuai/glm-5.3-flash"].AA["high"] != 25 {
		t.Errorf("AA = %+v, want the Z.ai alias to match zhipuai", got["zhipuai/glm-5.3-flash"].AA)
	}
}

func TestArtificialAnalysisLatestAliasIsNotScored(t *testing.T) {
	get, calls := recordingFetch(t, func(string, url.Values) (string, error) {
		return "", errors.New("must not fetch")
	})
	got, err := ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "vendor/model-latest", Levels: []string{"high"}},
	})
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want nothing for a latest alias", got)
	}
	if len(*calls) != 0 {
		t.Errorf("requests = %d, want none", len(*calls))
	}
}

func TestArtificialAnalysisRejectsCollidingLevels(t *testing.T) {
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return aaPageJSON(1, 1, false, 5), nil
	})
	_, err := ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "vendor/model", Levels: []string{"x-high", "xhigh"}},
	})
	if err == nil || !strings.Contains(err.Error(), "normalize to the same effort") {
		t.Fatalf("error = %v, want level collision", err)
	}
}

func TestArtificialAnalysisMissingReleaseIsOnlyUsedWithoutATargetDate(t *testing.T) {
	row := aaRowJSON("m1", "No Date (High)", "no-date", "Acme", "", 42)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return aaPageJSON(1, 1, false, 5, row), nil
	})
	got, err := ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "acme/no-date", Release: "2026-01-01", Levels: []string{"high"}},
	})
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %+v, want no value without a verified release date", got)
	}

	got, err = ArtificialAnalysis(context.Background(), get, []Target{
		{Canonical: "acme/no-date", Levels: []string{"high"}},
	})
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	if got["acme/no-date"].AA["high"] != 42 {
		t.Errorf("AA = %+v, want high=42 when no target date is requested", got["acme/no-date"].AA)
	}
}

func TestArtificialAnalysisReportsExactReleaseEfforts(t *testing.T) {
	rows := []map[string]any{
		aaRowJSON("m1", "Model (Low)", "model", "Acme", "2026-01-01", 41),
		aaRowJSON("m2", "Model (High)", "model", "Acme", "2026-01-01", 73),
	}
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return aaPageJSON(1, 1, false, 5, rows...), nil })
	diagnostic := &sourceDiagnostic{}
	got, err := ArtificialAnalysis(context.Background(), get, []Target{{Canonical: "acme/model", Release: "2026-01-01", Levels: []string{"medium"}, diagnostic: diagnostic}})
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
	if diagnostic.Reason != "no_matching_effort" || diagnostic.SourceRelease != "2026-01-01" || !slices.Equal(diagnostic.AvailableEfforts, []string{"low", "high"}) {
		t.Fatalf("diagnostic = %+v", diagnostic)
	}
}

func TestArtificialAnalysisRejectsConflictingTargets(t *testing.T) {
	get, calls := recordingFetch(t, func(string, url.Values) (string, error) { return "", errors.New("must not fetch") })
	targets := []Target{
		{Canonical: "vendor/model", Levels: []string{"high"}},
		{Canonical: "vendor/model", Levels: []string{"low"}},
	}
	_, err := ArtificialAnalysis(context.Background(), get, targets)
	if err == nil || !strings.Contains(err.Error(), "conflicting identities") {
		t.Fatalf("error = %v, want target conflict", err)
	}
	if len(*calls) != 0 {
		t.Errorf("requests = %d, want none", len(*calls))
	}
}

func TestArtificialAnalysisEffortSlugIdentity(t *testing.T) {
	rows := []map[string]any{
		aaRowJSON("luna", "GPT-6 Luna (Low)", "gpt-6-luna-low", "OpenAI", "2026-09-22", 61),
		aaRowJSON("neon", "Gemini 4 Neon (High)", "gemini-4-neon-high", "Google", "2026-09-22", 72),
		aaRowJSON("claude-m", "Claude Opus 5.5 (Medium, Default Fallback)", "claude-opus-5-5-medium", "Anthropic", "2026-09-22", 83),
		aaRowJSON("claude-h", "Claude Opus 5.5 (High, Default Fallback)", "claude-opus-5-5-high", "Anthropic", "2026-09-22", 84),
		aaRowJSON("foo-low-name", "Foo Low (Low)", "foo-low", "Acme", "2026-09-22", 90),
		aaRowJSON("foo", "Foo (Low)", "foo-low", "Acme", "2026-09-22", 91),
		aaRowJSON("foo-max", "Foo (Max)", "foo-max", "Acme", "2026-09-22", 92),
		aaRowJSON("comment", "Comment (High, Experimental)", "comment-high", "Acme", "2026-09-22", 93),
		aaRowJSON("conflict", "Conflict (High)", "conflict-low", "Acme", "2026-09-22", 94),
		aaRowJSON("creator", "Creator (Low)", "creator-low", "Other", "2026-09-22", 95),
		aaRowJSON("release", "Release (Low)", "release-low", "Acme", "2026-09-21", 96),
	}
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) {
		return aaPageJSON(1, 1, false, 5, rows...), nil
	})
	targets := []Target{
		{Canonical: "openai/gpt-6-luna", Release: "2026-09-22", Levels: []string{"low"}},
		{Canonical: "google/gemini-4-neon", Release: "2026-09-22", Levels: []string{"high"}},
		{Canonical: "anthropic/claude-opus-5.5", Release: "2026-09-22", Levels: []string{"medium", "high"}},
		{Canonical: "acme/foo", Release: "2026-09-22", Levels: []string{"low", "max"}},
		{Canonical: "acme/foo-low", Release: "2026-09-22", Levels: []string{"low"}},
		{Canonical: "acme/comment", Release: "2026-09-22", Levels: []string{"high"}},
		{Canonical: "acme/conflict", Release: "2026-09-22", Levels: []string{"low", "high"}},
		{Canonical: "acme/creator", Release: "2026-09-22", Levels: []string{"low"}},
		{Canonical: "acme/release", Release: "2026-09-22", Levels: []string{"low"}},
	}
	got, err := ArtificialAnalysis(context.Background(), get, targets)
	if err != nil {
		t.Fatalf("ArtificialAnalysis() error: %v", err)
	}
	wants := map[string]map[string]float64{
		"openai/gpt-6-luna": {"low": 61}, "google/gemini-4-neon": {"high": 72},
		"anthropic/claude-opus-5.5": {"medium": 83, "high": 84}, "acme/foo": {"low": 91, "max": 92},
		"acme/foo-low": {"low": 90},
	}
	for key, levels := range wants {
		for level, want := range levels {
			if got[key].AA[level] != want {
				t.Errorf("%s %s = %v, want %v", key, level, got[key].AA[level], want)
			}
		}
	}
	for _, key := range []string{"acme/comment", "acme/conflict", "acme/creator", "acme/release"} {
		if _, ok := got[key]; ok {
			t.Errorf("%s unexpectedly matched: %+v", key, got[key])
		}
	}
}

func aaRowJSON(id, name, slug, creator, release string, intelligence any) map[string]any {
	row := map[string]any{
		"id":            id,
		"name":          name,
		"slug":          slug,
		"model_creator": map[string]any{"name": creator},
		"evaluations":   map[string]any{"artificial_analysis_intelligence_index": intelligence},
	}
	if release != "" {
		row["release_date"] = release
	}
	return row
}

func aaPageJSON(page, totalPages int, hasMore bool, version float64, rows ...map[string]any) string {
	if rows == nil {
		rows = []map[string]any{}
	}
	body, err := json.Marshal(map[string]any{
		"tier":                       "free",
		"intelligence_index_version": version,
		"pagination": map[string]any{
			"page":        page,
			"page_size":   200,
			"total_pages": totalPages,
			"has_more":    hasMore,
		},
		"data": rows,
	})
	if err != nil {
		panic(err)
	}
	return string(body)
}
