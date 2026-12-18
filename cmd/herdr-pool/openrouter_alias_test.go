package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"herdr-pool/internal/modelcards"
)

func TestOpenRouterRedirect(t *testing.T) {
	for _, tc := range []struct{ source, slug, want string }{
		{"~z-ai/glm-latest:free", "z-ai/glm-5.3", "z-ai/glm-5.3:free"},
		{"~z-ai/glm-latest", "z-ai/glm-5.4", "z-ai/glm-5.4"},
		{"~other/glm-latest", "z-ai/glm-5.3", ""},
		{"~z-ai/glm-latest", "z-ai/other-5.3", ""},
		{"z-ai/glm-latest", "z-ai/glm-5.3", ""},
		{"~z-ai/../glm-latest", "z-ai/glm-5.3", ""},
		{"~z-ai/glm-latest ", "z-ai/glm-5.3", ""},
	} {
		if got := modelcards.OpenRouterRedirect(tc.source, tc.slug); got != tc.want {
			t.Errorf("redirect(%q,%q)=%q want %q", tc.source, tc.slug, got, tc.want)
		}
	}
}

func TestOpenRouterAliasParsingAndPersistence(t *testing.T) {
	body := `{"data":[
	 {"id":"~z-ai/glm-latest:free","alias_target":{"slug":"z-ai/glm-5.3","name":"GLM"}},
	 {"id":"z-ai/glm-5.3:free","pricing":{"prompt":"0","completion":"0"}},
	 {"id":"~z-ai/glm-latest","alias_target":{"slug":"z-ai/glm-5.4"}},
	 {"id":"z-ai/glm-5.4"},
	 {"id":"~z-ai/bad-latest","alias_target":{"slug":"other/bad-1.0"}},
	 {"id":"~z-ai/no-target-latest","alias_target":{"slug":"z-ai/no-target-1.0"}},
	 {"id":"~z-ai/padded-latest","alias_target":{"slug":"z-ai/padded-1.0"}},
	 {"id":" z-ai/padded-1.0"},
	 {"id":"~z-ai/image-latest","alias_target":{"slug":"z-ai/image-1.0"}},
	 {"id":"z-ai/image-1.0","architecture":{"output_modalities":["image"]}},
	 {"id":"~z-ai/duplicate-latest","alias_target":{"slug":"z-ai/duplicate-1.0"}},
	 {"id":"z-ai/duplicate-1.0"},
	 {"id":"z-ai/duplicate-1.0"},
	 {"id":"~z-ai/duplicate-source-latest","alias_target":{"slug":"z-ai/duplicate-source-1.0"}},
	 {"id":"~z-ai/duplicate-source-latest","alias_target":{"slug":"z-ai/duplicate-source-1.0"}},
	 {"id":"z-ai/duplicate-source-1.0"},
	 {"id":"~z-ai/nested-latest","alias_target":{"slug":"z-ai/nested-1.0"}},
	 {"id":"z-ai/nested-1.0","alias_target":{"slug":"z-ai/nested-2.0"}},
	 {"id":"~z-ai/type-latest","alias_target":"bogus"},
	 {"id":"z-ai/type-1.0"}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	models, err := fetchOpenRouterCatalog(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"openrouter/~z-ai/glm-latest:free": "openrouter/z-ai/glm-5.3:free", "openrouter/~z-ai/glm-latest": "openrouter/z-ai/glm-5.4"}
	for _, model := range models {
		if model.AliasTarget != want[model.ID] {
			t.Errorf("%s AliasTarget=%q want %q", model.ID, model.AliasTarget, want[model.ID])
		}
	}
	dir := t.TempDir()
	p := Paths{ConfigDir: dir, LockFile: dir + "/lock"}
	if err := saveWorkerAPICatalog(p, openRouterKeys, models); err != nil {
		t.Fatal(err)
	}
	loaded := loadWorkerAPICatalog(p, openRouterKeys)
	for _, model := range loaded {
		if model.AliasTarget != want[model.ID] {
			t.Errorf("loaded %s AliasTarget=%q want %q", model.ID, model.AliasTarget, want[model.ID])
		}
	}
}

func TestOldOpenRouterCatalogLoadsWithoutAliasTarget(t *testing.T) {
	dir := t.TempDir()
	p := Paths{ConfigDir: dir, LockFile: dir + "/lock"}
	if err := os.WriteFile(openRouterCatalogPath(p), []byte(`[{"id":"openrouter/old/model"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	models := loadWorkerAPICatalog(p, openRouterKeys)
	if len(models) != 1 || models[0].AliasTarget != "" {
		t.Fatalf("old catalog: %+v", models)
	}
}
