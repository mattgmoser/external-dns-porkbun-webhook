//go:build race

package provider

// With the race detector a history takes about ten times as long.
func init() { simHistories = 4 }
