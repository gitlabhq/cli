// Package mcpannotations defines constants for MCP command annotations
package mcpannotations

import "github.com/spf13/cobra"

// MCP annotation keys for command classification
const (
	// Destructive marks commands that modify state (create, update, delete operations)
	Destructive = "mcp:destructive"
	// Safe marks commands that only read data (list, view, get operations)
	Safe = "mcp:safe"
	// Interactive marks commands that require an interactive TTY and should be excluded from MCP
	Interactive = "mcp:interactive"
	// Exclude marks commands that should never be exposed via MCP
	Exclude = "mcp:exclude"
)

// HasAnnotation checks if the given annotations map contains any valid MCP annotation.
// Returns false if annotations is nil or contains no MCP annotations.
// Commands without MCP annotations should not be exposed as MCP tools.
func HasAnnotation(annotations map[string]string) bool {
	if annotations == nil {
		return false
	}
	_, hasSafe := annotations[Safe]
	_, hasDestructive := annotations[Destructive]
	_, hasExclude := annotations[Exclude]
	_, hasInteractive := annotations[Interactive]
	return hasSafe || hasDestructive || hasExclude || hasInteractive
}

// ExcludeTree marks cmd and every command under it, because the MCP server
// reads the annotation on each command, not on its parents.
func ExcludeTree(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[Exclude] = "true"
	for _, sub := range cmd.Commands() {
		ExcludeTree(sub)
	}
}
