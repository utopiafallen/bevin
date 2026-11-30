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
// The JSON files carry the P10 skill fields minus the timestamps (the build
// is the changelog).
package skills

import (
	"embed"
	"encoding/json"
	"sort"
	"strings"
	"sync"
)

//go:embed builtin/*.json
var builtinFS embed.FS

// Skill is one harness skill (the P10 fields: name/description/content).
type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     string `json:"content"`
}

var (
	loadOnce sync.Once
	list     []Skill
	byName   map[string]Skill
)

// All returns the full harness set (sorted by name). A corrupt set is a
// build defect — TestEmbeddedSetValid pins it — and degrades to an empty
// set at runtime (the skills simply don't exist) rather than failing the
// binary.
func All() []Skill {
	loadOnce.Do(load)
	return list
}

// ByName returns the harness skill with this exact name, or nil when the
// build ships no skill by that name. The returned pointer aliases the
// memoized set — treat it as immutable (harness skills are read-only).
func ByName(name string) *Skill {
	loadOnce.Do(load)
	if s, ok := byName[name]; ok {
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
		list = append(list, s)
		if byName == nil {
			byName = make(map[string]Skill, len(entries))
		}
		byName[name] = s
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	if list == nil {
		list = []Skill{}
	}
}

// Names returns the harness skill names (sorted) — the listing helper for
// error messages ("the build ships: research").
func Names() []string {
	all := All()
	names := make([]string, 0, len(all))
	for _, s := range all {
		names = append(names, s.Name)
	}
	return names
}
