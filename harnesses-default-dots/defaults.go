// Package harnessdefaults embeds the starter files used to initialize profiles.
package harnessdefaults

import (
	"embed"
	"io/fs"
)

//go:embed agy codex kimi opencode zcode
var files embed.FS

// For returns the defaults rooted at the directory for a harness ID.
func For(harness string) (fs.FS, error) {
	// Stat first: fs.Sub on an embed.FS does not check that the path exists.
	if _, err := fs.Stat(files, harness); err != nil {
		return nil, err
	}
	return fs.Sub(files, harness)
}
