package modelcards

import "testing"

func TestZcodeOpencodeRouteReusesNativeZcodeReference(t *testing.T) {
	native := Route{Harness: "zcode", Model: "GLM-5.3"}
	opencode := Route{Harness: "opencode", Model: "zcode/GLM-5.3"}
	np, ni := native.reference()
	op, oi := opencode.reference()
	if np != "zai-coding-plan" || ni != "glm-5.3" {
		t.Fatalf("native zcode reference = %q/%q", np, ni)
	}
	if op != np || oi != ni {
		t.Fatalf("opencode zcode reference = %q/%q, want %q/%q", op, oi, np, ni)
	}
	if native.key() != opencode.key() || opencode.key() != "zai-coding-plan/glm-5.3" {
		t.Fatalf("zcode route keys differ: %q vs %q", native.key(), opencode.key())
	}
	// Other OpenCode providers retain their own namespace.
	other := Route{Harness: "opencode", Model: "openrouter/z-ai/glm-5.3"}
	if p, id := other.reference(); p != "openrouter" || id != "z-ai/glm-5.3" {
		t.Fatalf("other opencode reference = %q/%q", p, id)
	}
}
