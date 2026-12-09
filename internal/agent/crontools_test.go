// Tests for the cron tools render helpers (internal/agent/crontools.go): actionConfigLines must survive a non-string config value - the built-ins bind hook context with literals (the doc curation job binds "mem_start": 0 as a number), and the string-map unmarshal the renderer starts from fails on a number.
package agent

import (
	"strings"
	"testing"
)

// A numeric value must not drop the config lines: the doc curation job
// binds mem_start as the literal 0.
func TestActionConfigLinesNonStringValue(t *testing.T) {
	got := actionConfigLines(`{"title":"doc curation","description":"the framing","mem_start":0,"mem_end":"context.mem_end"}`)
	for _, want := range []string{
		"title: doc curation",
		"description: the framing",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("actionConfigLines non-string value: missing %q in %q", want, got)
		}
	}
}

// The all-string configs (the other two built-ins, user jobs) render as before.
func TestActionConfigLinesStringValues(t *testing.T) {
	got := actionConfigLines(`{"title":"memory curation","description":"the framing"}`)
	for _, want := range []string{
		"title: memory curation",
		"description: the framing",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("actionConfigLines string values: missing %q in %q", want, got)
		}
	}
}

// Malformed JSON renders nothing: there is no config to show.
func TestActionConfigLinesInvalidJSON(t *testing.T) {
	if got := actionConfigLines(`{"title":`); got != "" {
		t.Errorf("actionConfigLines invalid json: %q, want empty", got)
	}
}
