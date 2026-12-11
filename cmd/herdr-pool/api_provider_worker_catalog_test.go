package main

import (
	"path/filepath"
	"testing"
)

func TestWorkerAPICatalogRetainsDiscoveredMetadataAndManualModels(t *testing.T) {
	dir := t.TempDir()
	p := Paths{ConfigDir: dir, LockFile: filepath.Join(dir, ".lock")}
	for _, tt := range []struct {
		provider             apiKeyProvider
		prefix, known, added string
	}{
		{openRouterKeys, "openrouter/", "vendor/known", "vendor/Undiscovered:tag"},
		{googleStudioKeys, "google/", "gemini-known", "gemini-undiscovered"},
	} {
		t.Run(tt.provider.ID, func(t *testing.T) {
			for _, id := range []string{tt.known, tt.added} {
				if err := cmdAPIAddModel(p, tt.provider.ID, id); err != nil {
					t.Fatal(err)
				}
			}
			known := ModelInfoSnap{ID: tt.prefix + tt.known, Name: "Discovered name", ContextWindow: 100000}
			if err := saveWorkerAPICatalog(p, tt.provider, []ModelInfoSnap{known}); err != nil {
				t.Fatal(err)
			}
			models := opencodeAPIModelCatalog(p, tt.provider)
			if len(models) != 2 || models[0].Name != known.Name || models[0].ContextWindow != known.ContextWindow ||
				models[1].ID != tt.prefix+tt.added || workerAPIModelID(tt.provider, models[1].ID) != tt.added {
				t.Fatalf("unexpected merged catalog: %+v", models)
			}
		})
	}
}
