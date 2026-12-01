// Package skills is the HARNESS SKILL SET (the design log's HARNESS SKILLS
// section): the global skills the harness ships with the binary — the
// versioned FLOOR of procedural knowledge, available to every conversation.
//
// The provenance is structural, not row metadata: a harness skill has NO
// store row and is never seeded into the user's data. It is surfaced
// virtually — skill_search offers it (tier "harness"), skill_load reads its
// body from here, and the conversation's active set references it as
// "harness:<name>". Consequences the design decided:
//
//   - READ-ONLY: the user's agent cannot create/edit/delete a harness skill
//     (skill_create refuses the name; skill_edit / skill_delete refuse the
//     tier). The agent's own skills are the live, adaptable layer that
//     builds on the floor.
//   - HIDE-ABLE, per user: the user can hide a harness skill on the Skills
//     page (a user_state row of names) — hidden = not offered by
//     skill_search; a skill already loaded stays loaded. Hiding is an
//     offering choice, not an erasure (the body stays in the binary).
//   - RELEASE-ATOMIC: the set updates with the build. A skill is a procedure
//     over the tool surface, so it is versioned with the tools it calls;
//     the build version is the skill version (no per-skill version string).
//
// The set is allowed to be EMPTY: a skill is withheld from the build while
// it is still being iterated (research, 2026-11-29 — the mechanism ships,
// the skill comes back once it settles). The binary, the loader, the
// search injection and the Skills page all treat an empty set as a normal
// state ("no harness skills in this build yet"); the tests exercise the
// tier machinery with a RegisterForTest fixture instead of a shipped skill.
//
// The JSON files carry the P10 skill fields minus the timestamps (the build
// is the changelog).
package skills

import (
	"embed"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// all:builtin (not builtin/*.json): the pattern must keep matching while
// the set is empty — a *.json glob with zero files is a BUILD ERROR, but a
// directory pattern just embeds whatever is there (nothing, for now). The
// loader parses only *.json entries, so the README.md that keeps the
// directory (and documents the convention) is inert.
//
//go:embed all:builtin
var builtinFS embed.FS

// Skill is one harness skill (the P10 fields: name/description/content).
type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     string `json:"content"`
}

// baseList/baseByName are the EMBEDDED set (parsed once, memoized).
var (
	loadOnce   sync.Once
	baseList   []Skill
	baseByName map[string]Skill
)

// testExtra holds TEST-ONLY skills (RegisterForTest). The embedded set can
// legitimately be empty (a withheld skill), but the harness tier machinery
// must stay testable — the agent/server tests register a fixture here
// instead of shipping a real skill. Production code never calls it: the
// binary's set is exactly what the build embeds. Atomic (map swap, no
// lock) because the read path is the live agent loop.
var testExtra atomic.Value // map[string]Skill

// RegisterForTest adds or overwrites a harness skill for this process
// (tests only — see testExtra). It takes effect whether or not the
// embedded set has been loaded already, and it never shadows an embedded
// skill of the same name (the build is truth; the fixture fills gaps).
func RegisterForTest(name, description, content string) {
	cur := currentTestExtra()
	m := make(map[string]Skill, len(cur)+1)
	for k, v := range cur {
		m[k] = v
	}
	m[name] = Skill{Name: name, Description: description, Content: content}
	testExtra.Store(m)
}

func currentTestExtra() map[string]Skill {
	if v := testExtra.Load(); v != nil {
		return v.(map[string]Skill)
	}
	return nil
}

// All returns the full harness set (embedded + test fixtures, sorted by
// name). A corrupt embedded set is a build defect — TestEmbeddedSetValid
// pins it — and degrades to an empty set at runtime (the skills simply
// don't exist) rather than failing the binary. An empty set is itself a
// normal state (a withheld skill).
func All() []Skill {
	loadOnce.Do(load)
	extra := currentTestExtra()
	list := make([]Skill, 0, len(baseList)+len(extra))
	list = append(list, baseList...)
	seen := make(map[string]bool, len(baseList))
	for _, s := range baseList {
		seen[s.Name] = true
	}
	for _, s := range extra {
		if !seen[s.Name] { // the embedded set wins on a name collision
			list = append(list, s)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list
}

// ByName returns the harness skill with this exact name, or nil when the
// build ships no skill by that name (embedded set first, then test
// fixtures). The returned pointer aliases the memoized set — treat it as
// immutable (harness skills are read-only).
func ByName(name string) *Skill {
	loadOnce.Do(load)
	if s, ok := baseByName[name]; ok {
		return &s
	}
	if s, ok := currentTestExtra()[name]; ok {
		return &s
	}
	return nil
}

func load() {
	entries, err := builtinFS.ReadDir("builtin")
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := builtinFS.ReadFile("builtin/" + e.Name())
		if err != nil {
			continue
		}
		var s Skill
		if err := json.Unmarshal(data, &s); err != nil {
			continue
		}
		// Validate (the same shape the agent's skill_create enforces):
		// a malformed file degrades the WHOLE set to empty — better loud
		// in the test than a silently half-loaded floor.
		name := strings.TrimSpace(s.Name)
		if name == "" || len(name) > 120 || name != s.Name {
			return
		}
		if strings.TrimSpace(s.Description) == "" || len(s.Description) > 500 {
			return
		}
		if strings.TrimSpace(s.Content) == "" {
			return
		}
		s.Name = name
		baseList = append(baseList, s)
		if baseByName == nil {
			baseByName = make(map[string]Skill, len(entries))
		}
		baseByName[name] = s
	}
	sort.Slice(baseList, func(i, j int) bool { return baseList[i].Name < baseList[j].Name })
	if baseList == nil {
		baseList = []Skill{}
	}
}

// Names returns the harness skill names (sorted) — the listing helper for
// error messages ("the build ships: <names>"; an empty list when the set
// is empty).
func Names() []string {
	all := All()
	names := make([]string, 0, len(all))
	for _, s := range all {
		names = append(names, s.Name)
	}
	return names
}
