// Package zcodecatalog contains the ZCode-native GLM IDs and the small set of
// reasoning capabilities verified from ZCode's provider configuration/docs.
package zcodecatalog

import "strings"

type modelCapabilities struct {
	id      string
	efforts []string
}

var officialModels = map[string]string{
	"glm-5.4":                  "GLM-5.4",
	"glm-5.3":                  "GLM-5.3",
	"glm-5.3-flash":            "GLM-5.3-Flash",
	"glm-5.3-flashx":           "GLM-5.3-FlashX",
	"glm-5v-turbo":             "GLM-5V-Turbo",
	"glm-5.2":                  "GLM-5.2",
	"glm-5.1":                  "GLM-5.1",
	"glm-5.1-highspeed":        "GLM-5.1-Highspeed",
	"glm-5":                    "GLM-5",
	"glm-5-turbo":              "GLM-5-Turbo",
	"glm-4.7":                  "GLM-4.7",
	"glm-4.7-flashx":           "GLM-4.7-FlashX",
	"glm-4.7-flash":            "GLM-4.7-Flash",
	"glm-4.6":                  "GLM-4.6",
	"glm-4.5-air":              "GLM-4.5-Air",
	"glm-4.5":                  "GLM-4.5",
	"glm-4.6v":                 "GLM-4.6V",
	"glm-4.6v-flash":           "GLM-4.6V-Flash",
	"glm-4.6v-flashx":          "GLM-4.6V-FlashX",
	"glm-4.1v-thinking-flashx": "GLM-4.1V-Thinking-FlashX",
	"glm-4.1v-thinking-flash":  "GLM-4.1V-Thinking-Flash",
	"glm-4-flashx-250414":      "GLM-4-FlashX-250414",
	"glm-4-flash-250414":       "GLM-4-Flash-250414",
	"glm-4v-flash":             "GLM-4V-Flash",
}

// IsNativeGLM reports whether the GLM ID is present in ZCode's bundled model
// catalog. It is intentionally separate from reasoning capabilities: listed
// models without a verified effort rule remain selectable without an effort.
func IsNativeGLM(id string) bool {
	_, modelID, hasPrefix := strings.Cut(strings.TrimSpace(id), "/")
	if !hasPrefix {
		modelID = strings.TrimSpace(id)
	}
	return strings.HasPrefix(strings.ToLower(modelID), "glm-") && officialModels[strings.ToLower(modelID)] != ""
}

var capabilities = map[string]modelCapabilities{
	"glm-5.3":       {id: "GLM-5.3", efforts: []string{"low", "high", "max"}},
	"glm-5.3-flash": {id: "GLM-5.3-Flash", efforts: []string{"low", "high", "max"}},
	"glm-5.4":       {id: "GLM-5.4", efforts: []string{"low", "high", "max"}},
	"glm-5.2":       {id: "GLM-5.2", efforts: []string{"disabled", "high", "max"}},
}

var codingPlanModels = []string{"GLM-5.4", "GLM-5.3", "GLM-5.3-Flash"}

// CodingPlanModels returns the exact GLM models exposed by the bundled
// zai-api and bigmodel-api Coding Plan templates.
func CodingPlanModels() []string { return append([]string(nil), codingPlanModels...) }

func IsCodingPlanModel(id string) bool {
	_, modelID, hasPrefix := strings.Cut(strings.TrimSpace(id), "/")
	if !hasPrefix {
		modelID = strings.TrimSpace(id)
	}
	for _, candidate := range codingPlanModels {
		if strings.EqualFold(modelID, candidate) {
			return true
		}
	}
	return false
}

// Apply canonicalizes known official model IDs and returns only reasoning
// levels known to be native-applicable. Upstream metadata can narrow that set,
// but cannot add levels or capabilities for unknown models.
func Apply(id, _ string, upstreamLevels []string, upstreamDefault string) (string, []string, string) {
	id = strings.TrimSpace(id)
	prefix, modelID, hasPrefix := strings.Cut(id, "/")
	if !hasPrefix {
		modelID = id
	}
	key := strings.ToLower(modelID)
	canonical, known := officialModels[key]
	if known {
		modelID = canonical
	}
	if hasPrefix {
		id = prefix + "/" + modelID
	} else {
		id = modelID
	}

	caps, known := capabilities[key]
	if !known {
		return id, nil, ""
	}
	levels := append([]string(nil), caps.efforts...)
	if len(upstreamLevels) > 0 {
		requested := make(map[string]bool, len(upstreamLevels))
		for _, level := range upstreamLevels {
			requested[NormalizeEffort(level)] = true
		}
		levels = levels[:0]
		for _, level := range caps.efforts {
			if requested[level] {
				levels = append(levels, level)
			}
		}
	}
	if len(levels) == 0 {
		return id, nil, ""
	}

	defaultLevel := NormalizeEffort(upstreamDefault)
	for _, level := range levels {
		if defaultLevel == level {
			return id, levels, defaultLevel
		}
	}
	for _, level := range levels {
		if level == caps.efforts[len(caps.efforts)-1] {
			return id, levels, level
		}
	}
	return id, levels, levels[len(levels)-1]
}

// NormalizeEffort maps the documented user-facing “off” value to the native
// provider-config value used by ZCode's model registry.
func NormalizeEffort(level string) string {
	level = strings.ToLower(strings.TrimSpace(level))
	if level == "off" {
		return "disabled"
	}
	return level
}
