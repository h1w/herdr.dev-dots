package modelcards

import (
	"context"
	"net/url"
	"testing"
)

func TestArtificialAnalysisPublishedReferenceScores(t *testing.T) {
	rows := []map[string]any{
		aaRowJSON("a", "Model (Low)", "model", "Acme", "2026-01-01", 10),
		aaRowJSON("b", "Model (High)", "model", "Acme", "2026-01-01", 20),
		aaRowJSON("c", "Model", "model", "Acme", "2025-12-01", 30),
		aaRowJSON("wrong", "Model (Max)", "model", "Other", "2026-01-01", 99),
	}
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return aaPageJSON(1, 1, false, 5, rows...), nil })
	d := &sourceDiagnostic{}
	got, err := ArtificialAnalysis(context.Background(), get, []Target{{Canonical: "acme/model", Release: "2026-01-01", Levels: []string{"high"}, diagnostic: d}})
	if err != nil {
		t.Fatal(err)
	}
	if got["acme/model"].AA["high"] != 20 {
		t.Fatalf("Ratings AA = %+v", got["acme/model"].AA)
	}
	if len(d.Published) != 3 {
		t.Fatalf("Published = %+v", d.Published)
	}
	seen := map[string]float64{}
	for _, p := range d.Published {
		if p.AA != nil {
			seen[p.Release+"/"+p.Effort] = *p.AA
		}
	}
	if seen["2026-01-01/low"] != 10 || seen["2026-01-01/high"] != 20 || seen["2025-12-01/"] != 30 {
		t.Fatalf("Published = %+v", seen)
	}
}

func TestArtificialAnalysisPublishedSkipsInvalidAndAmbiguousScores(t *testing.T) {
	rows := []map[string]any{
		aaRowJSON("a", "Model (High)", "model", "Acme", "2026-01-01", 10),
		aaRowJSON("b", "Model (High)", "model", "Acme", "2026-01-01", 11),
		aaRowJSON("c", "Model (Low)", "model", "Acme", "bad-date", 12),
	}
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return aaPageJSON(1, 1, false, 5, rows...), nil })
	d := &sourceDiagnostic{}
	_, err := ArtificialAnalysis(context.Background(), get, []Target{{Canonical: "acme/model", Release: "2026-02-01", diagnostic: d}})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Published) != 0 {
		t.Fatalf("Published = %+v, want invalid and conflicting rows omitted", d.Published)
	}
}

func TestPublishedReasoningIsNotHigh(t *testing.T) {
	raw := aaRowJSON("a", "Nemotron 3 Ultra 550B A55B (Reasoning)", "nvidia-nemotron-3-ultra-550b-a55b", "NVIDIA", "2026-06-04", 12)
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return aaPageJSON(1, 1, false, 5, raw), nil })
	d := &sourceDiagnostic{}
	target := Target{Canonical: "nvidia/nemotron-3-ultra-550b-a55b", Release: "2026-06-04", Levels: []string{"high"}, lookup: "nvidia-nemotron-3-ultra-550b-a55b", diagnostic: d}
	got, err := ArtificialAnalysis(context.Background(), get, []Target{target})
	if err != nil || len(got) != 0 || len(d.Published) != 1 || d.Published[0].Effort != "reasoning" || *d.Published[0].AA != 12 || d.attribution != aaAttribution {
		t.Fatalf("unexpected scores: %+v, diagnostic: %+v, error: %v", got, d, err)
	}
}

func TestPublishedShortNamesRequireIndependentEvidence(t *testing.T) {
	score := 18.0
	row := aaRow{name: "beam-1-0", creator: "Reflection AI", release: "2026-10-16", rawSlug: "reflection-beam", normSlug: "reflection-beam", intelligence: &score}
	target := Target{Canonical: "reflection/beam-1.0-501b-a23b", Release: "2026-12-01"}
	base := map[string]Score{"agent": {Value: 51.4}}
	for _, test := range []struct {
		name  string
		proof PublishedScore
		want  int
	}{
		{"unconfirmed", PublishedScore{}, 0},
		{"other publisher key", PublishedScore{Key: "other-beam", Release: row.release, Base: base}, 0},
		{"other release", PublishedScore{Key: row.rawSlug, Release: target.Release, Base: base}, 0},
		{"no scores", PublishedScore{Key: row.rawSlug, Release: row.release}, 0},
		{"same key and date", PublishedScore{Key: row.rawSlug, Release: row.release, Base: base}, 1},
	} {
		target.benchReferences = []PublishedScore{test.proof}
		if got := aaPublished([]aaRow{row}, target, "reflection"); len(got) != test.want {
			t.Errorf("%s: %+v", test.name, got)
		}
	}
	row.creator = "Another organization"
	if got := aaPublished([]aaRow{row}, target, "reflection"); len(got) != 0 {
		t.Error("cross-reference allowed an unrelated creator")
	}
	row = aaRow{name: "nemotron-3-5-super-vl", rawSlug: "nemotron-3-5-super-vl", creator: "NVIDIA", release: "2026-10-15", intelligence: &score}
	target = Target{Canonical: "nvidia/nemotron-3.5-super-vl-120b-a12b", Release: row.release}
	if got := aaPublished([]aaRow{row}, target, "nvidia"); len(got) != 1 {
		t.Error("exact short slug and date were missed")
	}
	target.Release = "2026-10-16"
	if got := aaPublished([]aaRow{row}, target, "nvidia"); len(got) != 0 {
		t.Error("short name with a different date was accepted")
	}
}

func TestArtificialAnalysisPublishedDeepSeekPerEffortSlugs(t *testing.T) {
	rows := []map[string]any{
		aaRowJSON("a", "DeepSeek V4.1 Flash 1214 (Max)", "deepseek-v4-1-flash", "DeepSeek", "2026-12-14", 56),
		aaRowJSON("b", "DeepSeek V4.1 Flash 1214 (High)", "deepseek-v4-1-flash-1214-high", "DeepSeek", "2026-12-14", 44),
		aaRowJSON("c", "DeepSeek V4.1 Flash 1017 (High)", "deepseek-v4-1-flash-1017-high", "DeepSeek", "2026-10-17", 40),
		aaRowJSON("d", "DeepSeek V4.1 Flash 1214 (Mystery)", "deepseek-v4-1-flash-1214-mystery", "DeepSeek", "2026-12-14", 99),
	}
	get, _ := recordingFetch(t, func(string, url.Values) (string, error) { return aaPageJSON(1, 1, false, 5, rows...), nil })
	d := &sourceDiagnostic{}
	got, err := ArtificialAnalysis(context.Background(), get, []Target{{Canonical: "deepseek/deepseek-v4-1-flash-1214", Release: "2026-12-14", Levels: []string{"high"}, diagnostic: d}})
	if err != nil {
		t.Fatal(err)
	}
	if got["deepseek/deepseek-v4-1-flash-1214"].AA["high"] != 44 {
		t.Fatalf("Ratings AA = %+v", got["deepseek/deepseek-v4-1-flash-1214"].AA)
	}
	seen := map[string]float64{}
	for _, p := range d.Published {
		if p.AA != nil {
			seen[p.Key+"/"+p.Release+"/"+p.Effort] = *p.AA
		}
	}
	if seen["deepseek-v4-1-flash/2026-12-14/max"] != 56 || seen["deepseek-v4-1-flash-1214-high/2026-12-14/high"] != 44 {
		t.Fatalf("Published = %+v", seen)
	}
	if _, ok := seen["deepseek-v4-1-flash-1017-high/2026-10-17/high"]; ok {
		t.Fatalf("1017 reference mixed into 1214 target: %+v", seen)
	}
	if _, ok := seen["deepseek-v4-1-flash-1214-mystery/2026-12-14/"]; ok {
		t.Fatalf("unknown effort published: %+v", seen)
	}
}
