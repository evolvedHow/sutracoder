// Package brand holds the default white-label assets of this build: the
// identity (brand.yaml), provider presets (providers.yaml), TUI colors
// (theme.yaml), prompts, bundled skills and bundled slash commands. They are
// embedded into the binary; internal/branding loads them and overlays any
// runtime brand folder on top.
package brand

import "embed"

// FS is the embedded default brand folder.
//
//go:embed *.yaml prompts skills commands
var FS embed.FS
