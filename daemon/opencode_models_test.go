package main

import (
	"slices"
	"testing"
)

func TestParseOpencodeModelsInputModalities(t *testing.T) {
	raw := `{"data":[
		{"id":"mime-variants","name":"MIME Variants","modalities":{"input":["text","image/jpeg","image/png","image/webp","application/pdf"],"output":["text"]}},
		{"id":"image-mimes","name":"Image MIMEs","modalities":{"input":["image/PNG","image","image/gif"]}},
		{"id":"text-only","name":"Text Only","modalities":{"input":["text"],"output":["text"]}},
		{"id":"missing","name":"Missing"},
		{"id":"output-only","name":"Output Only","modalities":{"output":["text","image"]}},
		{"id":"malformed-modalities","name":"Malformed Modalities","modalities":"image/jpeg"},
		{"id":"malformed-input","name":"Malformed Input","modalities":{"input":"text"}},
		{"id":"mixed-malformed-list","name":"Mixed Malformed List","modalities":{"input":["text",7,"image/png"]}},
		{"id":"empty-image-subtype","name":"Empty Image Subtype","modalities":{"input":["text","image/"]}}
	]}`
	models, err := parseOpencodeModelsPayload([]byte(raw), "OpenCode Go", false)
	if err != nil {
		t.Fatalf("parseOpencodeModelsPayload returned error: %v", err)
	}
	if len(models) != 9 {
		t.Fatalf("got %d models, want 9: %+v", len(models), models)
	}
	byID := make(map[string]ModelInfo, len(models))
	for _, model := range models {
		byID[model.ID] = model
	}

	for _, tc := range []struct {
		id   string
		want []string
	}{
		{id: "mime-variants", want: []string{"text", "image"}},
		{id: "image-mimes", want: []string{"image"}},
		{id: "text-only", want: []string{"text"}},
		{id: "missing"},
		{id: "output-only"},
		{id: "malformed-modalities"},
		{id: "malformed-input"},
		{id: "mixed-malformed-list"},
		{id: "empty-image-subtype", want: []string{"text"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			got := byID[tc.id].InputModalities
			if !slices.Equal(got, tc.want) {
				t.Fatalf("%s InputModalities = %v, want %v", tc.id, got, tc.want)
			}
		})
	}
}

func TestParseOpencodeMalformedModalitiesPreservesCatalog(t *testing.T) {
	raw := `{"data":[
		{"id":"broken","name":"Broken","modalities":{"input":123},"limit":{"context":200000,"output":32000},"capabilities":{"reasoning":{"supported":true,"effort":["low","high"]}},"cost":{"text":{"input":{"price":0.15},"output":{"price":0.6}}}},
		{"id":"healthy","name":"Healthy","modalities":{"input":["text","image/png"]},"cost":{"text":{"input":{"price":0},"output":{"price":0}}}}
	]}`
	models, err := parseOpencodeModelsPayload([]byte(raw), "OpenCode Zen", true)
	if err != nil {
		t.Fatalf("malformed optional modalities broke catalog: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("got %d models, want 2: %+v", len(models), models)
	}
	byID := make(map[string]ModelInfo, len(models))
	for _, model := range models {
		byID[model.ID] = model
	}
	broken := byID["broken"]
	if len(broken.InputModalities) != 0 {
		t.Fatalf("broken InputModalities = %v, want unknown", broken.InputModalities)
	}
	if broken.ContextWindow != 200000 || broken.MaxOutputTokens != 32000 ||
		!slices.Equal(broken.ReasoningLevels, []string{"low", "high"}) ||
		broken.InputPricePer1M == nil || *broken.InputPricePer1M != 0.15 ||
		broken.OutputPricePer1M == nil || *broken.OutputPricePer1M != 0.6 {
		t.Fatalf("malformed modalities changed other model metadata: %+v", broken)
	}
	healthy := byID["healthy"]
	if !slices.Equal(healthy.InputModalities, []string{"text", "image"}) {
		t.Fatalf("healthy InputModalities = %v, want [text image]", healthy.InputModalities)
	}
}
