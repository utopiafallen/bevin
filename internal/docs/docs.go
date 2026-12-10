// Package docs carries the HARNESS DOCS: the harness-shipped reference docs, embedded in the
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

// brand.md is a byte-exact copy of web/BRAND.md (the canonical brand
// doc, edited on the web side): TestBrandDocMatchesWebBrand pins the
// two, so the seed below cannot drift from the source.
//
//go:embed builtin/brand.md
var brandMD string

// BrandDoc is the harness brand doc (the seed content of the reserved
// harness workspace's brand.md — the design language the email-branding
// harness skill points at).
func BrandDoc() string { return brandMD }
