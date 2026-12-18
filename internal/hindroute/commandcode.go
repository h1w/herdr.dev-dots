package hindroute

import (
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"herdr-pool/shared/commandcode"
)

var commandCodeAccountID = regexp.MustCompile(`^` + regexp.QuoteMeta(commandcode.Provider) + `-[1-9][0-9]*$`)

// CommandCodeKey returns the vault API key for a canonical Command Code
// account, or "" when the account, proxy or credential is missing or unusable.
// vaultRoot is the *vaults* directory, not one account's vault. The caller
// remains responsible for checking the account's identity and pending state.
func CommandCodeKey(vaultRoot, accountID, proxyID, proxyURL string) string {
	if strings.TrimSpace(vaultRoot) == "" || !commandCodeAccountID.MatchString(accountID) {
		return ""
	}
	// An assigned proxy must be a usable SOCKS5 endpoint. Never let a broken
	// assignment turn into direct traffic.
	if strings.TrimSpace(proxyID) != "" || strings.TrimSpace(proxyURL) != "" {
		if !usableCommandCodeProxy(proxyURL) {
			return ""
		}
	}
	key, err := commandcode.ReadKey(filepath.Join(vaultRoot, accountID))
	if err != nil || strings.TrimSpace(key) == "" {
		return ""
	}
	return key
}

func usableCommandCodeProxy(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h":
	default:
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port >= 1 && port <= 65535
}
