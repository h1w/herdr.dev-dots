package zcodecatalog

import (
	"reflect"
	"testing"
)

func TestApplyKnownModelsUsesNativeIDsAndEffortRules(t *testing.T) {
	tests := []struct {
		id, canonical, defaultEffort string
		levels                       []string
	}{
		{"glm-5.3-flash", "GLM-5.3-Flash", "max", []string{"low", "high", "max"}},
		{"GLM-5.4", "GLM-5.4", "max", []string{"low", "high", "max"}},
		{"glm-5.2", "GLM-5.2", "max", []string{"disabled", "high", "max"}},
		{"zai/GLM-5.3", "zai/GLM-5.3", "max", []string{"low", "high", "max"}},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			id, levels, defaultEffort := Apply(tt.id, "", nil, "")
			if id != tt.canonical || !reflect.DeepEqual(levels, tt.levels) || defaultEffort != tt.defaultEffort {
				t.Fatalf("Apply(%q) = %q, %v, %q", tt.id, id, levels, defaultEffort)
			}
		})
	}
}

func TestApplyRejectsUpstreamEffortsOutsideNativeApplicability(t *testing.T) {
	id, levels, defaultEffort := Apply("glm-5.3-flash", "Flash", []string{"ultra", "max", "low", "off"}, "ultra")
	if id != "GLM-5.3-Flash" || !reflect.DeepEqual(levels, []string{"low", "max"}) || defaultEffort != "max" {
		t.Fatalf("unvalidated upstream capabilities: %q, %v, %q", id, levels, defaultEffort)
	}
}

func TestApplyDoesNotInventEffortsForUnknownModels(t *testing.T) {
	id, levels, defaultEffort := Apply("glm-5.9-flash", "Future Flash", []string{"low", "high"}, "low")
	if id != "glm-5.9-flash" || len(levels) != 0 || defaultEffort != "" {
		t.Fatalf("unknown model gained native capabilities: %q, %v, %q", id, levels, defaultEffort)
	}
}

func TestNormalizeEffortMapsDocumentedOffToNativeDisabled(t *testing.T) {
	if got := NormalizeEffort(" OFF "); got != "disabled" {
		t.Fatalf("NormalizeEffort(off) = %q, want disabled", got)
	}
}
