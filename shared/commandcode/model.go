package commandcode

import (
	"regexp"
	"slices"
	"strings"
)

const (
	Provider     = "commandcode"
	APIBase      = "https://api.commandcode.ai"
	ProviderPath = "/provider/v1"
	Chat         = "/chat/completions"
	Messages     = "/messages"
	Responses    = "/responses"
)

// Model IDs are opaque and case sensitive. Some contain a vendor namespace
// or a suffix such as ":free". Do not treat either as an effort separator.
var modelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_:.@+~%-]*(/[a-zA-Z0-9][a-zA-Z0-9_:.@+~%-]*)*$`)

func ValidID(id string) bool {
	return len(id) <= 256 && modelID.MatchString(id)
}

func RawID(id string) (string, bool) {
	raw, found := strings.CutPrefix(id, Provider+"/")
	return raw, found && ValidID(raw)
}

// Pick exactly one native OpenCode adapter per model. The same provider
// serves both OpenAI-compatible and Anthropic-only models.
func Endpoint(supported []string) string {
	for _, path := range []string{Chat, Messages, Responses} {
		if slices.Contains(supported, path) {
			return path
		}
	}
	return ""
}

func ValidEffort(s string) bool {
	switch s {
	case "off", "low", "medium", "high", "xhigh", "max":
		return true
	}
	return false
}
