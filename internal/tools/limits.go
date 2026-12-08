package tools

import "sutracoder/internal/branding"

// Fallbacks used when a brand override sets a limit to zero or less.
const (
	fallbackReadLines   = 2000
	fallbackGrepResults = 200
	fallbackGlobResults = 300
	fallbackLsEntries   = 500
	fallbackCheckpoints = 20
)

// limits returns the brand's tool caps (brand.yaml tools), with
// non-positive values replaced by safe fallbacks.
func limits() branding.Tools {
	t := branding.Current().Tools
	t.ReadDefaultLines = positive(t.ReadDefaultLines, fallbackReadLines)
	t.GrepMaxResults = positive(t.GrepMaxResults, fallbackGrepResults)
	t.GlobMaxResults = positive(t.GlobMaxResults, fallbackGlobResults)
	t.LsMaxEntries = positive(t.LsMaxEntries, fallbackLsEntries)
	t.MaxCheckpoints = positive(t.MaxCheckpoints, fallbackCheckpoints)
	return t
}

// tempPrefix is the brand's prefix for atomic-write temp files.
func tempPrefix() string {
	if p := branding.Current().Paths.TempPrefix; p != "" {
		return p
	}
	return ".tmp-"
}

// positive returns v when it is above zero, else def.
func positive(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}
