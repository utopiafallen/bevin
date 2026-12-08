// Package docs carries the HARNESS DOCS (the design log's KNOWLEDGE
// CLASSES section): the harness-shipped reference docs, embedded in the
// binary and seeded into each user's reserved harness workspace at boot
// (the agent's ensureHarnessWorkspace) so the docs are indexed and
// immediately searchable. The tool descriptions point at them: the pointer
// carries the timing, the doc the content — no duplicated skill.
package docs

import _ "embed"

//go:embed builtin/workspaces.md
var workspacesMD string

// WorkspacesDoc is the harness workspaces doc (the seed content of the
// reserved harness workspace's workspaces.md).
func WorkspacesDoc() string { return workspacesMD }
