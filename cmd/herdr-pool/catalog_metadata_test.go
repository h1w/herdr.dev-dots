package main

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestCatalogPositiveInt64(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want int64
	}{
		{name: "positive", raw: `65536`, want: 65536},
		{name: "zero", raw: `0`},
		{name: "negative", raw: `-1`},
		{name: "null", raw: `null`},
		{name: "string", raw: `"65536"`},
		{name: "object", raw: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := catalogPositiveInt64(json.RawMessage(tc.raw)); got != tc.want {
				t.Fatalf("catalogPositiveInt64(%s) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
	if got := catalogPositiveInt64(nil); got != 0 {
		t.Fatalf("absent value = %d, want unknown (0)", got)
	}
}

func TestSafeInputModalities(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want []string
	}{
		{name: "text and image", raw: `["text","image","audio"]`, want: []string{"text", "image"}},
		{name: "image only", raw: `["image"]`, want: []string{"image"}},
		{name: "unknown only", raw: `["audio"]`},
		{name: "mixed invalid", raw: `["image",9,"video"]`, want: []string{"image"}},
		{name: "null", raw: `null`},
		{name: "malformed", raw: `{"image":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := safeInputModalities(json.RawMessage(tc.raw)); !slices.Equal(got, tc.want) {
				t.Fatalf("safeInputModalities(%s) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
	if got := safeInputModalities(nil); len(got) != 0 {
		t.Fatalf("absent modalities = %v, want unknown", got)
	}
}
