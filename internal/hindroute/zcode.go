package hindroute

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	ZcodeProvider = "zcode"

	// DefaultChatBaseURL values are OpenAI-compatible Coding Plan endpoints.
	DefaultZcodeChatBaseURL    = "https://api.z.ai/api/coding/paas/v4"
	DefaultBigModelChatBaseURL = "https://open.bigmodel.cn/api/coding/paas/v4"
)

var zcodeAccountID = regexp.MustCompile(`^zcode-[1-9][0-9]*$`)

// ZcodeCredentials returns the vault API key and OpenAI-compatible chat base
// URL for a canonical ZCode account, or ("", "") when the account, proxy or
// credential is missing or unusable. vaultRoot is the *vaults* directory, not
// one account's vault. The caller remains responsible for checking the
// account's identity and pending state.
func ZcodeCredentials(vaultRoot, accountID, proxyID, proxyURL string) (apiKey, baseURL string) {
	if strings.TrimSpace(vaultRoot) == "" || !zcodeAccountID.MatchString(accountID) {
		return "", ""
	}
	// An assigned proxy must be a usable SOCKS5 endpoint. Never let a broken
	// assignment turn into direct traffic.
	if strings.TrimSpace(proxyID) != "" || strings.TrimSpace(proxyURL) != "" {
		if !usableCommandCodeProxy(proxyURL) {
			return "", ""
		}
	}
	home := filepath.Join(vaultRoot, accountID)
	key, extractedBase, fromBigModel := extractZcodeFile(filepath.Join(home, ".zcode", "cli", "config.json"))
	if key == "" {
		key, extractedBase, fromBigModel = extractZcodeFile(filepath.Join(home, ".zcode", "v2", "credentials.json"))
	}
	if key == "" || !validZcodeKey(key) {
		return "", ""
	}
	resolvedBase := zcodeChatBaseURL(extractedBase, fromBigModel)
	if resolvedBase == "" {
		return "", ""
	}
	return key, resolvedBase
}

func extractZcodeFile(path string) (apiKey, baseURL string, fromBigModel bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", "", false
	}
	var obj map[string]any
	if json.Unmarshal(trimmed, &obj) != nil || obj == nil {
		return "", "", false
	}
	return extractZcodeKeyFromMap(obj)
}

func extractZcodeKeyFromMap(obj map[string]any) (apiKey, baseURL string, fromBigModel bool) {
	if obj == nil {
		return "", "", false
	}
	if provs, ok := obj["provider"].(map[string]any); ok {
		for _, pref := range []string{"zai", "glm", "bigmodel"} {
			pm, ok := provs[pref].(map[string]any)
			if !ok {
				continue
			}
			if opts, ok := pm["options"].(map[string]any); ok {
				if k := zcodeString(opts["apiKey"]); k != "" {
					apiKey = k
					fromBigModel = pref == "bigmodel"
				}
				if u := zcodeString(opts["baseURL"]); u != "" {
					baseURL = u
				}
			}
			if apiKey != "" {
				break
			}
		}
		if apiKey == "" {
			names := make([]string, 0, len(provs))
			for name := range provs {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				pm, ok := provs[name].(map[string]any)
				if !ok {
					continue
				}
				opts, ok := pm["options"].(map[string]any)
				if !ok {
					continue
				}
				if k := zcodeString(opts["apiKey"]); k != "" {
					apiKey = k
					fromBigModel = strings.Contains(strings.ToLower(name), "bigmodel")
					if u := zcodeString(opts["baseURL"]); u != "" {
						baseURL = u
					}
					break
				}
			}
		}
	}
	if apiKey == "" {
		for _, keyName := range []string{
			"api_key", "apiKey", "ZAI_API_KEY", "GLM_API_KEY",
			"zcodejwttoken", "access_token", "token",
			"oauth:zai:access_token", "oauth:bigmodel:access_token", "oauth:zai_cn:access_token",
		} {
			if k := zcodeString(obj[keyName]); k != "" {
				apiKey = k
				fromBigModel = strings.Contains(strings.ToLower(keyName), "bigmodel")
				break
			}
		}
	}
	// ZCode v0.18+ standalone manual API key entries in v2/credentials.json:
	// account-provider:coding-plan:account:<zai|bigmodel>-individual-coding-plan:account:<id>:api-key
	if apiKey == "" {
		names := sortedZcodeKeys(obj)
		for _, keyName := range names {
			if !strings.HasPrefix(keyName, "account-provider:coding-plan:") || !strings.HasSuffix(keyName, ":api-key") {
				continue
			}
			if k := zcodeString(obj[keyName]); k != "" {
				apiKey = k
				fromBigModel = strings.Contains(strings.ToLower(keyName), "bigmodel")
				break
			}
		}
	}
	// Any other OAuth access-token / API-key entry in a v2 store.
	if apiKey == "" {
		names := sortedZcodeKeys(obj)
		for _, keyName := range names {
			lower := strings.ToLower(keyName)
			if !strings.HasPrefix(lower, "oauth:") {
				continue
			}
			if !strings.HasSuffix(lower, ":access_token") && !strings.HasSuffix(lower, ":api-key") && !strings.HasSuffix(lower, ":api_key") {
				continue
			}
			if k := zcodeString(obj[keyName]); k != "" {
				apiKey = k
				fromBigModel = strings.Contains(lower, "bigmodel")
				break
			}
		}
	}
	if baseURL == "" {
		for _, keyName := range []string{"base_url", "baseURL"} {
			if u := zcodeString(obj[keyName]); u != "" {
				baseURL = u
				break
			}
		}
	}
	return apiKey, baseURL, fromBigModel
}

func sortedZcodeKeys(obj map[string]any) []string {
	names := make([]string, 0, len(obj))
	for name := range obj {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func zcodeString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func validZcodeKey(key string) bool {
	if key == "" {
		return false
	}
	return !strings.ContainsFunc(key, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func zcodeChatBaseURL(raw string, fromBigModel bool) string {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)
	if trimmed == "" {
		if fromBigModel {
			return DefaultBigModelChatBaseURL
		}
		return DefaultZcodeChatBaseURL
	}
	if strings.Contains(lower, "bigmodel.cn") {
		return DefaultBigModelChatBaseURL
	}
	if isZcodeHostedURL(trimmed) {
		return DefaultZcodeChatBaseURL
	}
	trimmed = strings.TrimRight(trimmed, "/")
	if trimmed == "" {
		return DefaultZcodeChatBaseURL
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return trimmed
}

func isZcodeHostedURL(raw string) bool {
	u, err := url.Parse(raw)
	if err == nil && u.Hostname() != "" {
		host := strings.ToLower(u.Hostname())
		return host == "z.ai" || strings.HasSuffix(host, ".z.ai")
	}
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "api.z.ai") || strings.HasPrefix(lower, "z.ai")
}
