package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/skills"
	"github.com/utopiafallen/bevin/internal/store"
)

// ---- skill file layout (workspace tier) ----
//
// A workspace-local skill is one JSON file in the workspace's.SKILLS
// folder, mirroring the global (P10) row's fields: name, description,
// content, created_at, updated_at + the load telemetry (load_count /
// last_loaded_at; omitempty so
// files written before the fields exist parse clean). The file name is
// the slug of the name (a collision between two different names gets a
// numeric suffix).

type wsSkillFile struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	Content      string `json:"content"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
	LoadCount    int    `json:"load_count,omitempty"`
	LastLoadedAt string `json:"last_loaded_at,omitempty"`
}

func skillSlug(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			continue
		}
		b.WriteRune('-')
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "skill"
	}
	return s
}

// wsSkillFileFor returns the on-disk path for a workspace skill name,
// taking a collision suffix when another skill already holds the base slug.
func wsSkillFileFor(skillsDir, name string) string {
	base := skillSlug(name)
	cand := filepath.Join(skillsDir, base+".json")
	if wsSkillNameAt(cand) == name {
		return cand
	}
	if _, err := os.Stat(cand); err != nil {
		return cand
	}
	for i := 2; ; i++ {
		cand = filepath.Join(skillsDir, fmt.Sprintf("%s-%d.json", base, i))
		if wsSkillNameAt(cand) == name {
			return cand
		}
		if _, err := os.Stat(cand); err != nil {
			return cand
		}
	}
}

func wsSkillNameAt(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var f wsSkillFile
	if err := json.Unmarshal(data, &f); err != nil {
		return ""
	}
	return f.Name
}

// wsSkillsDir is a workspace's.SKILLS folder in the user's data dir.
func (a *Agent) wsSkillsDir(handle, workspaceID string) string {
	return filepath.Join(a.workspaceFolderRoot(handle), workspaceID, ".SKILLS")
}

// listWsSkills reads every skill file in a.SKILLS folder (corrupt or
// unreadable files are skipped — a bad file must not blind the healthy
// ones).
func listWsSkills(skillsDir string) []wsSkillFile {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return nil
	}
	var out []wsSkillFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(skillsDir, e.Name()))
		if err != nil {
			continue
		}
		var f wsSkillFile
		if err := json.Unmarshal(data, &f); err != nil || f.Name == "" {
			continue
		}
		out = append(out, f)
	}
	return out
}

func writeWsSkill(skillsDir string, f wsSkillFile) error {
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(wsSkillFileFor(skillsDir, f.Name), data, 0o600)
}

func wsSkillExists(skillsDir, name string) bool {
	for _, f := range listWsSkills(skillsDir) {
		if f.Name == name {
			return true
		}
	}
	return false
}

// ---- per-conversation active skill set (STORE-BACKED) ----
//
// A loaded skill joins the conversation's ACTIVE SET; its content is
// re-injected into every request
// until skill_unload drops it (or the conversation's workspace pointer
// changes, evicting that workspace's skills). The set is the conversation
// row's skill_set column (v11): IDENTIFIERS only — "global:<name>" or
// "ws:<workspaceID>:<name>". The request's block is rebuilt from the
// stored identifiers on every request (the content re-read from the store
// /.SKILLS file), so the loaded context survives a bevin restart: the
// set is state, not a runtime handle.

// activeSkillKeys is the conversation's stored active set (sorted).
func (a *Agent) activeSkillKeys(handle, convID string) []string {
	us, err := a.userStore(handle)
	if err != nil {
		return nil
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return nil
	}
	keys := store.ParseSkillSet(conv.SkillSet)
	sort.Strings(keys)
	return keys
}

// addLoadedSkill adds a key to the conversation's active set. fresh = it
// wasn't already loaded.
func (a *Agent) addLoadedSkill(us *store.UserStore, convID, key string) (bool, error) {
	conv, err := us.GetConversation(convID)
	if err != nil {
		return false, err
	}
	keys := store.ParseSkillSet(conv.SkillSet)
	for _, k := range keys {
		if k == key {
			return false, nil
		}
	}
	if err := us.SetConversationSkillSet(convID, append(keys, key)); err != nil {
		return false, err
	}
	return true, nil
}

// removeLoadedSkill drops a key from the conversation's active set.
// removed = it was there.
func (a *Agent) removeLoadedSkill(us *store.UserStore, convID, key string) (bool, error) {
	conv, err := us.GetConversation(convID)
	if err != nil {
		return false, err
	}
	keys := store.ParseSkillSet(conv.SkillSet)
	var kept []string
	removed := false
	for _, k := range keys {
		if k == key {
			removed = true
			continue
		}
		kept = append(kept, k)
	}
	if !removed {
		return false, nil
	}
	if err := us.SetConversationSkillSet(convID, kept); err != nil {
		return false, err
	}
	return true, nil
}

// evictWorkspaceSkills drops every skill loaded from one workspace (the
// WORKSPACE LOADING section's switch rule). Returns the evicted keys.
func (a *Agent) evictWorkspaceSkills(us *store.UserStore, convID, workspaceID string) ([]string, error) {
	conv, err := us.GetConversation(convID)
	if err != nil {
		return nil, err
	}
	prefix := "ws:" + workspaceID + ":"
	keys := store.ParseSkillSet(conv.SkillSet)
	var kept, evicted []string
	for _, k := range keys {
		if strings.HasPrefix(k, prefix) {
			evicted = append(evicted, k)
			continue
		}
		kept = append(kept, k)
	}
	if len(evicted) == 0 {
		return nil, nil
	}
	if err := us.SetConversationSkillSet(convID, kept); err != nil {
		return nil, err
	}
	sort.Strings(evicted)
	return evicted, nil
}

// skillContentByKey resolves a stored active-set key to the skill's
// CURRENT content (re-read, never cached) + its scope label. ok=false =
// unresolvable: the skill was deleted, the workspace is gone, or the
// key's workspace is no longer the one the conversation points at
// (availability).
func (a *Agent) skillContentByKey(us *store.UserStore, handle, loadedWS, key string) (wsSkillFile, string, bool) {
	switch {
	case strings.HasPrefix(key, "global:"):
		name := strings.TrimPrefix(key, "global:")
		sk, err := us.GetSkillByName(name)
		if err != nil {
			return wsSkillFile{}, "", false
		}
		return wsSkillFile{Name: sk.Name, Description: sk.Description, Content: sk.Content}, "global", true
	case strings.HasPrefix(key, "harness:"):
		// The HARNESS SKILLS section: the body is re-read from the BUILD
		// (the embedded set), never a store row — a skill the build no
		// longer ships is unresolvable and pruned like any stale key.
		if s := skills.ByName(strings.TrimPrefix(key, "harness:")); s != nil {
			return wsSkillFile{Name: s.Name, Description: s.Description, Content: s.Content}, "harness", true
		}
		return wsSkillFile{}, "", false
	default:
		rest := strings.TrimPrefix(key, "ws:")
		wsID, name, ok := strings.Cut(rest, ":")
		if !ok || wsID != loadedWS {
			return wsSkillFile{}, "", false
		}
		for _, f := range listWsSkills(a.wsSkillsDir(handle, wsID)) {
			if f.Name == name {
				return f, "workspace-local", true
			}
		}
		return wsSkillFile{}, "", false
	}
}

// activeSkillBlock returns the conversation's ACTIVE SKILL BLOCK — a
// STORED SNAPSHOT, not a
// live re-read: the re-render happens only at compaction
// (reRenderSkillBlock), and load/unload never re-render (a load's content
// rides its tool result; an unload's invalidation rides its tool result —
// the next compaction refreshes both). Serving the same stored bytes for
// the whole compaction interval keeps the block stable while the skill
// sources churn: a skill edit session spanning K turns no longer forces K
// prefix re-encodes.
//
// The block FLOATS at the head of the message list as a single ephemeral
// user message, injected right after the compaction message
// (buildRequest) — never the system prompt, whose head is the
// prefix-cached part of every request. Anchored to the top of the window,
// history grows below it and every request is an exact extension of the
// previous one, so the KV prefix cache survives all turns; only a
// compaction re-encodes.
//
// Pre-upgrade conversations carry the v19 migration's __MIGRATE__
// sentinel (their block was live-rendered under the old build and may
// already be the only copy of a skill's content after a prior
// compaction): they are backfilled ONCE, lazily, here — then they serve
// the snapshot like everything else.
func (a *Agent) activeSkillBlock(us *store.UserStore, handle, convID string) string {
	conv, err := us.GetConversation(convID)
	if err != nil {
		return ""
	}
	if conv.SkillBlock == nil {
		return "" // this build, not yet rendered — nothing until the first compaction
	}
	if *conv.SkillBlock != skillBlockMigrateSentinel {
		return *conv.SkillBlock
	}
	// One-time backfill: render from the live sources once, store it.
	// Best-effort — a failure serves "" (the loaded content is still in
	// the tool results) and the next render point retries.
	if err := a.reRenderSkillBlock(us, handle, convID); err != nil {
		return ""
	}
	if fresh, err := us.GetConversation(convID); err == nil && fresh.SkillBlock != nil && *fresh.SkillBlock != skillBlockMigrateSentinel {
		return *fresh.SkillBlock
	}
	return ""
}

// skillBlockMigrateSentinel marks conversations the v19 migration found
// with a non-empty skill_set: their block must be rendered once (lazily,
// at the first request under the new build) instead of served empty.
const skillBlockMigrateSentinel = "__MIGRATE__"

// renderSkillBlockFromSources LIVE-renders the conversation's skill block
// from the current sources (the render pass; the only reader of the skill
// files in the request path): one section per resolvable key in the
// stored set (sorted), plus — while the harness CODE skill is in the
// active set and the loaded workspace has the file — the workspace
// root's AGENTS.md appended at the tail of that skill's section, with
// the post-edit compaction guidance. Returns the rendered text ("" = nothing resolvable)
// + the AGENTS.md content hash at this render ("" = no append) + the
// resolvable keys (the pruned set — unresolvable keys drop here, the
// old serve-path self-heal moved to the render point).
func (a *Agent) renderSkillBlockFromSources(us *store.UserStore, handle string, conv *store.Conversation) (string, string, []string) {
	keys := store.ParseSkillSet(conv.SkillSet)
	if len(keys) == 0 {
		return "", "", nil
	}
	sort.Strings(keys)
	// The conversation's ACTIVE workspace (the explicit pointer, or the
	// default harness workspace — the always-active default).
	wsID := ActiveWorkspaceID(us, conv.WorkspaceID)
	kept := make([]string, 0, len(keys))
	var b strings.Builder
	b.WriteString("Loaded skills (this conversation):\n")
	wroteAny := false
	agentsHash := ""
	for _, key := range keys {
		f, scope, ok := a.skillContentByKey(us, handle, wsID, key)
		if !ok {
			continue // unresolvable — pruned (not appended to kept)
		}
		kept = append(kept, key)
		b.WriteString(fmt.Sprintf("\n### Skill: %s (%s)\n%s\n\n%s\n", f.Name, scope, f.Description, f.Content))
		if key == codeSkillKey {
			if content, hash, rel := a.workspaceAgentsMD(handle, wsID); content != "" {
				heading := "### Project conventions (AGENTS.md)"
				if rel != "" {
					heading = "### Project conventions (AGENTS.md — " + rel + ")"
				}
				b.WriteString("\n" + heading + "\n" + content + "\n" + agentsMDGuidance + "\n")
				agentsHash = hash
			}
		}
		wroteAny = true
	}
	if !wroteAny {
		return "", "", kept
	}
	return b.String(), agentsHash, kept
}

// reRenderSkillBlock is the RE-RENDER POINT — called from the
// compaction (summarize.compactIfNeeded) and once lazily for pre-upgrade
// conversations (activeSkillBlock's __MIGRATE__ backfill): it
// live-renders the active set (AGENTS.md append included), stores the
// text + the AGENTS.md hash as the conversation's snapshot, prunes
// unresolvable keys from the stored set, and mirrors the row in memory.
// The block's byte change then rides the compaction's own re-encode —
// free.
func (a *Agent) reRenderSkillBlock(us *store.UserStore, handle, convID string) error {
	conv, err := us.GetConversation(convID)
	if err != nil {
		return err
	}
	block, agentsHash, kept := a.renderSkillBlockFromSources(us, handle, conv)
	if err := us.SetSkillBlockSnapshot(convID, block, agentsHash); err != nil {
		return err
	}
	conv.SkillBlock = &block
	conv.SkillBlockAgentsHash = &agentsHash
	if len(kept) != len(store.ParseSkillSet(conv.SkillSet)) {
		if err := us.SetConversationSkillSet(convID, kept); err != nil {
			return err
		}
		conv.SkillSet = ""
		if len(kept) > 0 {
			if enc, e := json.Marshal(kept); e == nil {
				conv.SkillSet = string(enc)
			}
		}
	}
	return nil
}

// agentsMDName is the workspace-root project-conventions file the
// snapshot appends (the ecosystem convention — Claude Code, Codex, and
// the broader agent tooling all read AGENTS.md).
const agentsMDName = "AGENTS.md"

// codeSkillKey is the harness METHOD skill for coding work — the
// AGENTS.md section rides the tail of its block section (conventions
// ride with coding work, not every conversation).
const codeSkillKey = "harness:code"

// agentsMDGuidance is the model-facing line following the appended file:
// the post-edit trigger. compact_context re-renders the snapshot, so the
// new conventions ride the next request and the summary re-bakes under
// them — the harness can't tell edit N from the last edit, the model can.
const agentsMDGuidance = "When you finish editing this file, call compact_context so the context re-baselines under the new conventions."

// workspaceAgentsMD reads the loaded workspace's project conventions
// (AGENTS.md): the root file first, and when it is absent the
// SHALLOWEST AGENTS.md anywhere below the workspace (the
// workspace-layout convention — repos live under .dni/<repo>/ so code
// + vc artifacts never enter the index, and a repo's own AGENTS.md must
// still be found). The discovery is a shallowest-first, depth-capped
// walk: root (0) beats <repo>/ (1) beats .dni/<repo>/ (2) beats
// .dni/<repo>/<sub>/ (3); equal depth → the lexicographically smaller
// path; .git and node_modules are never walked. Returns the file's
// bytes ("" = absent, blank, or unreadable — best-effort, a permission
// hiccup never kills a render) + the sha256 hex of the bytes (the
// snapshot's hash, compared live by the server's staleness hint —
// content, not mtime: git checkouts and 9p-mounted drives lie about
// mtime) + the path relative to the workspace root ("" = the root
// itself).
func (a *Agent) workspaceAgentsMD(handle, workspaceID string) (string, string, string) {
	if workspaceID == "" {
		return "", "", ""
	}
	wsRoot := filepath.Join(a.workspaceFolderRoot(handle), workspaceID)
	readAt := func(p string) (string, string) {
		data, err := os.ReadFile(p)
		if err != nil || strings.TrimSpace(string(data)) == "" {
			return "", ""
		}
		sum := sha256.Sum256(data)
		return string(data), hex.EncodeToString(sum[:])
	}
	// 1) The root (the highest priority — the current behavior).
	if content, hash := readAt(filepath.Join(wsRoot, agentsMDName)); content != "" {
		return content, hash, ""
	}
	// 2) The shallowest below (the .dni/<repo>/ convention).
	var bestPath, bestContent, bestHash string
	bestDepth := -1
	_ = filepath.WalkDir(wsRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, rerr := filepath.Rel(wsRoot, p)
		if rerr != nil || rel == "." {
			return nil
		}
		depth := strings.Count(rel, string(os.PathSeparator))
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules":
				return filepath.SkipDir
			}
			if depth >= 3 {
				return filepath.SkipDir // a file in it would be deeper than the cap
			}
			return nil
		}
		if d.Name() != agentsMDName || depth > 3 {
			return nil
		}
		content, hash := readAt(p)
		if content == "" {
			return nil
		}
		if bestDepth == -1 || depth < bestDepth || (depth == bestDepth && p < bestPath) {
			bestPath, bestDepth, bestContent, bestHash = p, depth, content, hash
		}
		return nil
	})
	if bestPath == "" {
		return "", "", ""
	}
	rel, _ := filepath.Rel(wsRoot, bestPath)
	return bestContent, bestHash, filepath.ToSlash(rel)
}

// ---- tier resolution ----
//
// An omitted tier resolves against the conversation: a loaded workspace
// makes workspace-local the resolution (the Skills decision's "reflection
// prefers workspace-local over global"), else global.

type skillRef struct {
	name string
	tier string // "global" | "workspace" | "harness"
	wsID string // the workspace, when tier == "workspace"
}

func (r skillRef) key() string {
	switch r.tier {
	case "global":
		return "global:" + r.name
	case "harness":
		return "harness:" + r.name
	}
	return "ws:" + r.wsID + ":" + r.name
}

func skillTierLabel(ref skillRef) string {
	switch ref.tier {
	case "global":
		return "global"
	case "harness":
		return "harness (ships with bevin)"
	}
	return fmt.Sprintf("workspace %s", ref.wsID)
}

// loadedWorkspace is the workspace this conversation is ACTIVE in: the
// explicit pointer, or — when no pointer is set — the default harness
// workspace (the always-active default). "" when the context has no
// conversation, or the default cannot resolve.
func (a *Agent) loadedWorkspace(handle, convID string) string {
	if convID == "" {
		return ""
	}
	us, err := a.userStore(handle)
	if err != nil {
		return ""
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return ""
	}
	return ActiveWorkspaceID(us, conv.WorkspaceID)
}

// resolveSkillRef resolves (name, tier) into a concrete reference: the
// explicit tier as given, or the auto-resolution rules. A wsOverride names
// the workspace directly (edit/delete of a skill in a workspace this
// conversation isn't currently loaded into); "" falls back to the loaded
// workspace. ok=false carries a model-facing explanation.
func (a *Agent) resolveSkillRef(handle, convID, name, tier, wsOverride string) (skillRef, string, bool) {
	switch tier {
	case "":
		if loadedWS := a.loadedWorkspace(handle, convID); loadedWS != "" && wsSkillExists(a.wsSkillsDir(handle, loadedWS), name) {
			return skillRef{name: name, tier: "workspace", wsID: loadedWS}, "", true
		}
		if us, err := a.userStore(handle); err == nil {
			if _, err := us.GetSkillByName(name); err == nil {
				return skillRef{name: name, tier: "global"}, "", true
			}
		}
		// The harness tier is the auto-resolution floor (the design's
		// name-reservation makes it unambiguous: a harness name can't be
		// held by a user skill at create time).
		if skills.ByName(name) != nil {
			return skillRef{name: name, tier: "harness"}, "", true
		}
		return skillRef{name: name, tier: "global"}, "", true
	case "global":
		return skillRef{name: name, tier: "global"}, "", true
	case "harness":
		if skills.ByName(name) == nil {
			return skillRef{}, fmt.Sprintf("no harness skill named %q (skill_search lists them)", name), false
		}
		return skillRef{name: name, tier: "harness"}, "", true
	case "workspace":
		wsID := wsOverride
		if wsID == "" {
			wsID = a.loadedWorkspace(handle, convID)
		}
		if wsID != "" {
			return skillRef{name: name, tier: "workspace", wsID: wsID}, "", true
		}
		return skillRef{}, "no workspace is loaded in this conversation and none was named — set one first (set_workspace), pass the workspace id, or use tier=global", false
	default:
		return skillRef{}, `tier must be "global", "workspace", or "harness"`, false
	}
}

// skillContent resolves a concrete reference to its content.
func (a *Agent) skillContent(us *store.UserStore, handle string, ref skillRef) (wsSkillFile, bool) {
	if ref.tier == "global" {
		sk, err := us.GetSkillByName(ref.name)
		if err != nil {
			return wsSkillFile{}, false
		}
		return wsSkillFile{Name: sk.Name, Description: sk.Description, Content: sk.Content}, true
	}
	if ref.tier == "harness" {
		if s := skills.ByName(ref.name); s != nil {
			return wsSkillFile{Name: s.Name, Description: s.Description, Content: s.Content}, true
		}
		return wsSkillFile{}, false
	}
	for _, f := range listWsSkills(a.wsSkillsDir(handle, ref.wsID)) {
		if f.Name == ref.name {
			return f, true
		}
	}
	return wsSkillFile{}, false
}

// ---- tools ----

func registerSkillTools(r *ToolRegistry, a *Agent) error {
	// skill_search — the discovery path (there is no catalog in the system
	// prompt; this is how skills are found).
	if err := r.Register(Tool{
		Name:        "skill_search",
		Description: "Semantic search over the user's skills (query against each skill's name + description). An empty q (or \"*\") lists the whole catalog — the harness skills that ship with bevin, global skills, and a loaded workspace's skills. No skill list is injected — this is the way to find skills.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"q":     map[string]any{"type": "string", "description": "the search text (plain language is fine — it is embedded, not matched); empty or \"*\" lists everything"},
				"limit": map[string]any{"type": "integer", "description": "max results (default 10; list mode ignores it)"},
			},
			"required": []string{"q"},
		},
		Execute: a.execSkillSearch,
	}); err != nil {
		return err
	}
	if err := r.Register(Tool{
		Name:        "skill_load",
		Description: "Load a skill into this conversation: its content then joins your context on every turn until skill_unload. Returns the skill's full content.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "the skill name (from skill_search)"},
				"tier": map[string]any{"type": "string", "enum": []string{"global", "workspace", "harness"}, "description": "omit to auto-resolve (a loaded workspace's skill wins, then global, then the harness skills that ship with bevin)"},
			},
			"required": []string{"name"},
		},
		Execute: a.execSkillLoad,
	}); err != nil {
		return err
	}
	if err := r.Register(Tool{
		Name:        "skill_unload",
		Description: "Unload a skill from this conversation: its content stops being injected. A context-budget primitive — unload what the task no longer needs.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "the skill name"},
				"tier": map[string]any{"type": "string", "enum": []string{"global", "workspace", "harness"}, "description": "omit to auto-resolve (a loaded workspace's skill wins, then global, then the harness skills that ship with bevin)"},
			},
			"required": []string{"name"},
		},
		Execute: a.execSkillUnload,
	}); err != nil {
		return err
	}
	if err := r.Register(Tool{
		Name:        "skill_create",
		Description: "Create a skill (only you author skills — the user can view and delete, never write). Global = all of the user's conversations; workspace = one workspace's .SKILLS folder (available while it is loaded). Records environment capabilities, workflows, conventions. Load the skill-authoring skill first; content is procedure only (steps/commands), never history, dates, or incident narratives — facts go to workspace docs, user facts to memory.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":        map[string]any{"type": "string", "description": "a short unique name (<=120 chars)"},
				"description": map[string]any{"type": "string", "description": "one line: what it is + when to use it (<=500 chars)"},
				"content":     map[string]any{"type": "string", "description": "the full skill body (procedure only: steps/commands; no history, dates, or incident narratives)"},
				"tier":        map[string]any{"type": "string", "enum": []string{"global", "workspace"}, "description": "omit for the default: workspace-local while a workspace is loaded, else global"},
				"workspace":   map[string]any{"type": "string", "description": "the workspace id, for tier=workspace with none loaded (else the loaded workspace)"},
			},
			"required": []string{"name", "description", "content"},
		},
		Execute: a.execSkillCreate,
	}); err != nil {
		return err
	}
	if err := r.Register(Tool{
		Name:        "skill_edit",
		Description: "Edit a skill's content surgically, like edit_file: replace an exact string (verified against the CURRENT content — a miss returns the closest current region, never a silent overwrite; CRLF/LF interchangeable; replace_all for every occurrence). Located by name (tier/workspace disambiguate; harness skills are read-only). An optional description sets the one-line description outright.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":        map[string]any{"type": "string", "description": "the skill name"},
				"old_string":  map[string]any{"type": "string", "description": "the exact text to find in the skill's content (including whitespace; CRLF and LF line endings are interchangeable)"},
				"new_string":  map[string]any{"type": "string", "description": "the replacement text (empty deletes the match)"},
				"replace_all": map[string]any{"type": "boolean", "description": "replace every occurrence (default: the match must be unique)"},
				"description": map[string]any{"type": "string", "description": "new one-line description (set outright, not matched)"},
				"tier":        map[string]any{"type": "string", "enum": []string{"global", "workspace"}, "description": "omit to auto-resolve"},
				"workspace":   map[string]any{"type": "string", "description": "the workspace id, for tier=workspace with none loaded (else the loaded workspace)"},
			},
			"required": []string{"name"},
		},
		Execute: a.execSkillEdit,
	}); err != nil {
		return err
	}
	if err := r.Register(Tool{
		Name:        "skill_delete",
		Description: "Delete a skill (hard delete), typically at the user's request.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":      map[string]any{"type": "string", "description": "the skill name"},
				"tier":      map[string]any{"type": "string", "enum": []string{"global", "workspace"}, "description": "omit to auto-resolve"},
				"workspace": map[string]any{"type": "string", "description": "the workspace id, for tier=workspace with none loaded (else the loaded workspace)"},
			},
			"required": []string{"name"},
		},
		Execute: a.execSkillDelete,
	}); err != nil {
		return err
	}
	if err := r.Register(Tool{
		Name:        "set_workspace",
		Description: "Point this conversation at a workspace (load it) or clear the pointer. A loaded workspace makes its skills available and is the search tool's default file scope. Omit workspace_id to report the current pointer; an empty string clears it back to the default (the harness bevin workspace — always the active workspace when no other is pointed). Switching unloads the previous workspace's loaded skills. File placement rules: user_data_search \"workspace layout\" before placing files.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workspace_id": map[string]any{"type": "string", "description": "the workspace id to load, or empty to clear (omit to report)"},
			},
		},
		Execute: a.execSetWorkspace,
	}); err != nil {
		return err
	}
	return nil
}

// ---- executors ----

func (a *Agent) execSkillSearch(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ca struct {
		Q     string `json:"q"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(args, &ca); err != nil {
		return "invalid arguments: " + err.Error(), nil
	}
	q := strings.TrimSpace(ca.Q)
	// List mode: an empty q (or "*") skips the search and lists the
	// WHOLE catalog (tier + name + description, no limit — the corpus is
	// small enough to judge in full; this is the mode that makes semantic
	// search unnecessary — the model reads the descriptions and picks).
	listAll := q == "" || q == "*"
	limit := ca.Limit
	if limit <= 0 {
		limit = searchToolDefaultTop
	}
	if limit > searchToolMaxTop {
		limit = searchToolMaxTop
	}
	convID := conversationFromContext(ctx)
	loadedWS := a.loadedWorkspace(handle, convID)
	tierNote := ""
	if loadedWS == "" {
		tierNote = "(no workspace is loaded in this conversation — no workspace skills are available; the global + harness skills are)"
	}
	// The candidate set: the global skills + the loaded workspace's
	// skills + the harness tier (the build ships it; hidden per user =
	// not offered). One slice serves both modes: list mode renders it
	// whole; the search mode feeds it to the shared cosine search.
	var cands []skillCandidate
	if us, _ := a.userStoreOrResult(handle); us != nil {
		if skills, err := us.ListSkills(); err == nil {
			for _, sk := range skills {
				cands = append(cands, skillCandidate{name: sk.Name, desc: sk.Description, body: sk.Content})
			}
		}
	}
	if loadedWS != "" {
		for _, f := range listWsSkills(a.wsSkillsDir(handle, loadedWS)) {
			cands = append(cands, skillCandidate{name: f.Name, desc: f.Description, body: f.Content, wsID: loadedWS})
		}
	}
	// The harness tier: the skills the build ships — read-only, always
	// available, hide-able per user (hidden = not offered here; the flag
	// lives in user_state).
	hidden := a.hiddenHarnessNames(handle)
	for _, hs := range skills.All() {
		if hidden[hs.Name] {
			continue
		}
		cands = append(cands, skillCandidate{name: hs.Name, desc: hs.Description, body: hs.Content, harness: true})
	}
	if listAll {
		if len(cands) == 0 {
			return fmt.Sprintf("SKILLS\n(no skills yet — the catalog is empty) %s", tierNote), nil
		}
		var b strings.Builder
		b.WriteString("SKILLS\n")
		for _, s := range cands {
			switch {
			case s.wsID != "":
				fmt.Fprintf(&b, "- [workspace %s] %s: %s\n", s.wsID, s.name, s.desc)
			case s.harness:
				fmt.Fprintf(&b, "- [harness] %s: %s\n", s.name, s.desc)
			default:
				fmt.Fprintf(&b, "- [global] %s: %s\n", s.name, s.desc)
			}
		}
		if tierNote != "" {
			b.WriteString(tierNote + "\n")
		}
		b.WriteString("skill_load {name} for the full content (it then joins this conversation).")
		return b.String(), nil
	}
	// The SHARED cosine search (skill_search's configured floor — the
	// nudge's SKILLS leg calls the same function with its own).
	threshold := skillSearchThreshold(a.cfg)
	scored, err := a.searchSkills(ctx, q, cands, threshold)
	if err != nil {
		return "skill search: " + err.Error(), nil
	}
	if len(scored) == 0 {
		return fmt.Sprintf("SKILLS\n(no skill matches %q above the %.0f%% floor) %s", q, threshold*100, tierNote), nil
	}
	if len(scored) > limit {
		scored = scored[:limit]
	}
	var b strings.Builder
	b.WriteString("SKILLS\n")
	for _, s := range scored {
		switch {
		case s.wsID != "":
			fmt.Fprintf(&b, "- [workspace %s] %s (%.2f): %s\n", s.wsID, s.name, s.score, s.desc)
		case s.harness:
			fmt.Fprintf(&b, "- [harness] %s (%.2f): %s\n", s.name, s.score, s.desc)
		default:
			fmt.Fprintf(&b, "- [global] %s (%.2f): %s\n", s.name, s.score, s.desc)
		}
	}
	if tierNote != "" {
		b.WriteString(tierNote + "\n")
	}
	b.WriteString("skill_load {name} for the full content (it then joins this conversation).")
	return b.String(), nil
}

// skillSearchThreshold resolves the configured floor (the config's
// skills.search_threshold; 0/unset = the lenient default — an
// explicit search errs toward recall, unlike the nudge's interrupting
// floor).
func skillSearchThreshold(cfg *config.ServerConfig) float64 {
	if cfg != nil && cfg.Skills.SearchThreshold > 0 {
		return cfg.Skills.SearchThreshold
	}
	return defaultSkillSearchThreshold
}

func (a *Agent) execSkillLoad(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ca struct {
		Name string `json:"name"`
		Tier string `json:"tier"`
	}
	if err := json.Unmarshal(args, &ca); err != nil {
		return "invalid arguments: " + err.Error(), nil
	}
	name := strings.TrimSpace(ca.Name)
	if name == "" {
		return "name is required", nil
	}
	us, errMsg := a.userStoreOrResult(handle)
	if us == nil {
		return errMsg, nil
	}
	convID := conversationFromContext(ctx)
	ref, why, ok := a.resolveSkillRef(handle, convID, name, ca.Tier, "")
	if !ok {
		return why, nil
	}
	f, found := a.skillContent(us, handle, ref)
	if !found {
		switch ref.tier {
		case "global":
			return fmt.Sprintf("no global skill named %q — skill_search lists what exists", name), nil
		case "harness":
			return fmt.Sprintf("no harness skill named %q — skill_search lists what the build ships", name), nil
		}
		return fmt.Sprintf("no skill named %q in workspace %s — skill_search lists what exists", name, ref.wsID), nil
	}
	fresh, err := a.addLoadedSkill(us, convID, ref.key())
	if err != nil {
		return "could not record the load in this conversation: " + err.Error(), nil
	}
	a.recordSkillLoad(us, handle, ref)
	var head string
	if fresh {
		head = fmt.Sprintf("loaded skill %q (%s).", f.Name, skillTierLabel(ref))
	} else {
		head = fmt.Sprintf("skill %q (%s) was already loaded.", f.Name, skillTierLabel(ref))
	}
	return head + "\n\n" + f.Description + "\n\n" + f.Content, nil
}

// ---- load telemetry ----

// recordSkillLoad records one successful load against the skill's TIER:
// the P10 columns (global), the.SKILLS file's fields (workspace), the
// user_state harness_skill_loads map (harness — release-atomic, no store
// row). Best-effort: telemetry must not fail the load (the unused
// heuristic degrades gracefully on a missing stamp).
func (a *Agent) recordSkillLoad(us *store.UserStore, handle string, ref skillRef) {
	now := time.Now().UTC().Format(time.RFC3339)
	switch ref.tier {
	case "global":
		_ = us.RecordSkillLoad(ref.name)
	case "workspace":
		dir := a.wsSkillsDir(handle, ref.wsID)
		for _, f := range listWsSkills(dir) {
			if f.Name == ref.name {
				f.LoadCount++
				f.LastLoadedAt = now
				_ = writeWsSkill(dir, f)
				break
			}
		}
	case "harness":
		a.bumpHarnessSkillLoad(us, ref.name, now)
	}
}

// harnessSkillLoad is one harness skill's telemetry entry (the
// user_state harness_skill_loads map value).
type harnessSkillLoad struct {
	Count int    `json:"count"`
	Last  string `json:"last"`
}

// harnessSkillLoads reads the harness tier's load map (an empty map when
// unset or corrupt — telemetry, not truth).
func harnessSkillLoads(us *store.UserStore) map[string]harnessSkillLoad {
	loads := map[string]harnessSkillLoad{}
	v, ok, err := us.GetUserState(store.UserStateKeyHarnessSkillLoads)
	if err != nil || !ok {
		return loads
	}
	if json.Unmarshal([]byte(v), &loads) != nil {
		return map[string]harnessSkillLoad{}
	}
	return loads
}

// bumpHarnessSkillLoad bumps one harness skill's entry in the map. A
// lost update under concurrent loads is acceptable (approximate
// telemetry).
func (a *Agent) bumpHarnessSkillLoad(us *store.UserStore, name, now string) {
	loads := harnessSkillLoads(us)
	e := loads[name]
	e.Count++
	e.Last = now
	loads[name] = e
	b, err := json.Marshal(loads)
	if err != nil {
		return
	}
	_ = us.SetUserState(store.UserStateKeyHarnessSkillLoads, string(b))
}

func (a *Agent) execSkillUnload(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ca struct {
		Name string `json:"name"`
		Tier string `json:"tier"`
	}
	if err := json.Unmarshal(args, &ca); err != nil {
		return "invalid arguments: " + err.Error(), nil
	}
	name := strings.TrimSpace(ca.Name)
	if name == "" {
		return "name is required", nil
	}
	us, errMsg := a.userStoreOrResult(handle)
	if us == nil {
		return errMsg, nil
	}
	convID := conversationFromContext(ctx)
	loadedWS := a.loadedWorkspace(handle, convID)
	// Try both possible keys so the model never needs the tier when only
	// one tier holds the name.
	var tried []string
	if ca.Tier == "workspace" {
		if loadedWS != "" {
			tried = append(tried, skillRef{name: name, tier: "workspace", wsID: loadedWS}.key())
		}
	} else {
		if loadedWS != "" {
			tried = append(tried, skillRef{name: name, tier: "workspace", wsID: loadedWS}.key())
		}
		tried = append(tried, skillRef{name: name, tier: "global"}.key())
		tried = append(tried, skillRef{name: name, tier: "harness"}.key())
	}
	for _, key := range tried {
		removed, err := a.removeLoadedSkill(us, convID, key)
		if err != nil {
			return "could not update this conversation's loaded skills: " + err.Error(), nil
		}
		if removed {
			return fmt.Sprintf("unloaded skill %q (%s) from this conversation. The skill block keeps showing its section until the next compaction — stop referencing that skill's content from the block now.", name, keyTierLabel(key)), nil
		}
	}
	return fmt.Sprintf("skill %q is not loaded in this conversation (nothing to unload)", name), nil
}

func keyTierLabel(key string) string {
	if strings.HasPrefix(key, "global:") {
		return "global"
	}
	if strings.HasPrefix(key, "harness:") {
		return "harness"
	}
	rest := strings.TrimPrefix(key, "ws:")
	if wsID, _, ok := strings.Cut(rest, ":"); ok {
		return fmt.Sprintf("workspace %s", wsID)
	}
	return key
}

// hiddenHarnessNames returns the harness skill names this user hid on the
// Skills page: a per-user
// user_state row holding a JSON array of names. Hidden = not offered by
// skill_search; a skill already in the conversation's active set stays
// loaded (the body is in the binary regardless — hiding is an offering
// choice, not an erasure).
func (a *Agent) hiddenHarnessNames(handle string) map[string]bool {
	us, err := a.userStore(handle)
	if err != nil {
		return nil
	}
	v, ok, err := us.GetUserState(store.UserStateKeyHiddenHarnessSkills)
	if err != nil || !ok {
		return nil
	}
	var names []string
	if json.Unmarshal([]byte(v), &names) != nil {
		return nil
	}
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// ---- the create-time near-dup gate (advisory) ----

// skillCandidatesForCreate is the near-dup candidate set for a create
//: the target tier's existing
// skills + the harness names (same tier + the floor).
func (a *Agent) skillCandidatesForCreate(us *store.UserStore, handle, tier, wsID string) []wsSkillFile {
	var out []wsSkillFile
	if tier == "global" {
		if list, err := us.ListSkills(); err == nil {
			for _, sk := range list {
				out = append(out, wsSkillFile{Name: sk.Name, Description: sk.Description})
			}
		}
	} else if wsID != "" {
		for _, f := range listWsSkills(a.wsSkillsDir(handle, wsID)) {
			out = append(out, wsSkillFile{Name: f.Name, Description: f.Description})
		}
	}
	for _, hs := range skills.All() {
		out = append(out, wsSkillFile{Name: hs.Name, Description: hs.Description})
	}
	return out
}

// nearDupSkill reports the best candidate whose lowercased
// name+description tokens reach the Jaccard threshold against the new
// skill's (the advisory's match) — ("", 0) when none does.
func nearDupSkill(candidates []wsSkillFile, name, description string) (string, float64) {
	want := tokenSet(name + " " + description)
	best, bestScore := "", 0.0
	for _, c := range candidates {
		if c.Name == name {
			continue
		}
		if s := jaccard(tokenSet(c.Name+" "+c.Description), want); s > bestScore {
			best, bestScore = c.Name, s
		}
	}
	if bestScore >= skillNearDupJaccard {
		return best, bestScore
	}
	return "", 0
}

func tokenSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, t := range strings.Fields(strings.ToLower(s)) {
		m[t] = true
	}
	return m
}

// jaccard is |A∩B| / |A∪B| over token sets (0 when either is empty).
func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for t := range a {
		if b[t] {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

// skillCapError is the model-facing refusal for a skill body over the
// write cap — create and edit enforce the same cap (the edit checks the
// POST-EDIT body, since a replacement can grow it).
func skillCapError(n int) string {
	return fmt.Sprintf("content is too long (%d bytes; the cap is %d — trim it to the procedure, and move durable facts to memory (user facts) or a workspace doc (domain knowledge)", n, skillContentMaxBytes)
}

func (a *Agent) execSkillCreate(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ca struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Content     string `json:"content"`
		Tier        string `json:"tier"`
		Workspace   string `json:"workspace"`
	}
	if err := json.Unmarshal(args, &ca); err != nil {
		return "invalid arguments: " + err.Error(), nil
	}
	name := strings.TrimSpace(ca.Name)
	desc := strings.TrimSpace(ca.Description)
	content := strings.TrimSpace(ca.Content)
	if name == "" || len(name) > 120 {
		return "name is required (1-120 chars)", nil
	}
	if desc == "" || len(desc) > 500 {
		return "description is required (1-500 chars, one line: what it is + when to use it)", nil
	}
	if content == "" {
		return "content is required", nil
	}
	// The SIZE CAP.
	if len(content) > skillContentMaxBytes {
		return fmt.Sprintf("content is too long (%d bytes; the cap is %d — trim it to the procedure, and move durable facts to memory (user facts) or a workspace doc (domain knowledge)", len(content), skillContentMaxBytes), nil
	}
	// The design's name-reservation: a harness skill's name can't be taken
	// (the floor is read-only; the agent builds on it with a differently
	// named skill).
	if skills.ByName(name) != nil {
		return fmt.Sprintf("the name %q is taken by a harness skill (shipped with this build — read-only). Give your skill a different name; it can refine the harness one.", name), nil
	}
	if a.diskIsFrozen(handle) {
		return "the user is over their disk cap — creating skills is paused. Ask them to free up disk space first.", nil
	}
	us, errMsg := a.userStoreOrResult(handle)
	if us == nil {
		return errMsg, nil
	}
	convID := conversationFromContext(ctx)

	tier, wsID := ca.Tier, ca.Workspace
	if tier == "" {
		if wsID == "" {
			// The default: workspace-local while a workspace is POINTED,
			// else global (the Skills decision's reflection preference).
			// The always-active default is a read-side scope (search,
			// availability, the UI) — writes need the explicit pointer,
			// so an unscoped conversation's ad-hoc skill stays global,
			// never a skill of the reserved workspace.
			if conv, cerr := us.GetConversation(convID); cerr == nil && conv.WorkspaceID != "" {
				tier, wsID = "workspace", conv.WorkspaceID
			} else {
				tier = "global"
			}
		} else {
			tier = "workspace"
		}
	}
	// The NEAR-DUP gate:
	// ADVISORY only — surfaced in the create result, never a refusal
	// (the remember near-dup pattern; the curation pass performs the
	// actual merge).
	var dupNote string
	if dupName, _ := nearDupSkill(a.skillCandidatesForCreate(us, handle, tier, wsID), name, desc); dupName != "" {
		dupNote = fmt.Sprintf(" Note: it resembles the existing skill %q — skill_edit that one instead, or the curation pass will consolidate them.", dupName)
	}
	switch tier {
	case "global":
		if _, err := us.GetSkillByName(name); err == nil {
			return fmt.Sprintf("a global skill named %q already exists — skill_edit it instead", name), nil
		}
		if _, err := us.CreateSkill(name, desc, content, nil); err != nil {
			return "could not save the skill: " + err.Error(), nil
		}
		return fmt.Sprintf("created global skill %q — available to all of the user's conversations via skill_search%s", name, dupNote), nil
	case "workspace":
		if wsID == "" {
			if loaded := a.loadedWorkspace(handle, convID); loaded != "" {
				wsID = loaded
			} else {
				return "no workspace is loaded in this conversation and none was named — set the workspace first (set_workspace) or use tier=global", nil
			}
		}
		if _, err := us.GetWorkspace(wsID); err != nil {
			return fmt.Sprintf("workspace %s does not exist — name one of the user's workspaces (or omit the tier for the default)", wsID), nil
		}
		dir := a.wsSkillsDir(handle, wsID)
		if wsSkillExists(dir, name) {
			return fmt.Sprintf("a skill named %q already exists in workspace %s — skill_edit it instead", name, wsID), nil
		}
		now := time.Now().UTC().Format(time.RFC3339)
		if err := writeWsSkill(dir, wsSkillFile{Name: name, Description: desc, Content: content, CreatedAt: now, UpdatedAt: now}); err != nil {
			return "could not write the skill file: " + err.Error(), nil
		}
		return fmt.Sprintf("created skill %q in workspace %s — available while that workspace is loaded%s", name, wsID, dupNote), nil
	default:
		return `tier must be "global" or "workspace"`, nil
	}
}

func (a *Agent) execSkillEdit(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ca struct {
		Name        string `json:"name"`
		OldString   string `json:"old_string"`
		NewString   string `json:"new_string"`
		ReplaceAll  bool   `json:"replace_all"`
		Description string `json:"description"`
		Tier        string `json:"tier"`
		Workspace   string `json:"workspace"`
	}
	if err := json.Unmarshal(args, &ca); err != nil {
		return "invalid arguments: " + err.Error(), nil
	}
	name := strings.TrimSpace(ca.Name)
	if name == "" {
		return "name is required", nil
	}
	if ca.OldString == "" && ca.Description == "" {
		return "give an old_string/new_string edit of the content and/or a new description (at least one)", nil
	}
	if ca.Description != "" && len(ca.Description) > 500 {
		return "description is too long (<=500 chars)", nil
	}
	if a.diskIsFrozen(handle) {
		return "the user is over their disk cap — editing skills is paused. Ask them to free up disk space first.", nil
	}
	us, errMsg := a.userStoreOrResult(handle)
	if us == nil {
		return errMsg, nil
	}
	convID := conversationFromContext(ctx)
	ref, why, ok := a.resolveSkillRef(handle, convID, name, ca.Tier, ca.Workspace)
	if !ok {
		return why, nil
	}
	if ref.tier == "harness" {
		return fmt.Sprintf("harness skills are read-only — %q ships with this build. Create your own skill (a different name) to refine or replace it.", name), nil
	}
	if ref.tier == "workspace" && ca.Workspace != "" {
		if _, err := us.GetWorkspace(ca.Workspace); err != nil {
			return fmt.Sprintf("workspace %s does not exist — name one of the user's workspaces", ca.Workspace), nil
		}
	}
	// Locate the skill's storage and its CURRENT content: the global store
	// row, or the .SKILLS file. The edit runs on the DECODED content —
	// the file itself is JSON, so the match must never see raw bytes.
	var (
		current string
		global  *store.Skill
		f       wsSkillFile
		dir     string
	)
	if ref.tier == "global" {
		sk, err := us.GetSkillByName(name)
		if err != nil {
			return fmt.Sprintf("no global skill named %q — skill_create it first", name), nil
		}
		global, current = sk, sk.Content
	} else {
		dir = a.wsSkillsDir(handle, ref.wsID)
		found := false
		for _, g := range listWsSkills(dir) {
			if g.Name == name {
				f, found = g, true
				break
			}
		}
		if !found {
			return fmt.Sprintf("no skill named %q in workspace %s — skill_create it first", name, ref.wsID), nil
		}
		current = f.Content
	}
	// The shared edit_file core (exactEdit): an exact match against the
	// CURRENT content, CRLF-tolerant, the closest-region signal on a
	// miss — never a blind overwrite. The SIZE CAP is re-checked after
	// the edit (a replacement can only grow the body).
	if ca.OldString != "" {
		updated, _, editErr := exactEdit(fmt.Sprintf("skill %q", name), current, ca.OldString, ca.NewString, ca.ReplaceAll)
		if editErr != "" {
			return editErr, nil
		}
		if len(updated) > skillContentMaxBytes {
			return skillCapError(len(updated)), nil
		}
		current = updated
	}
	if global != nil {
		desc := global.Description
		if ca.Description != "" {
			desc = ca.Description
		}
		if err := us.UpdateSkill(name, desc, current); err != nil {
			return "could not save the skill: " + err.Error(), nil
		}
		return fmt.Sprintf("updated global skill %q", name), nil
	}
	f.Content = current
	if ca.Description != "" {
		f.Description = ca.Description
	}
	f.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := writeWsSkill(dir, f); err != nil {
		return "could not write the skill file: " + err.Error(), nil
	}
	return fmt.Sprintf("updated skill %q in workspace %s", name, ref.wsID), nil
}

func (a *Agent) execSkillDelete(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ca struct {
		Name      string `json:"name"`
		Tier      string `json:"tier"`
		Workspace string `json:"workspace"`
	}
	if err := json.Unmarshal(args, &ca); err != nil {
		return "invalid arguments: " + err.Error(), nil
	}
	name := strings.TrimSpace(ca.Name)
	if name == "" {
		return "name is required", nil
	}
	if ca.Tier == "harness" {
		return "harness skills are read-only — they ship with this build (the user can hide one on the Skills page)", nil
	}
	us, errMsg := a.userStoreOrResult(handle)
	if us == nil {
		return errMsg, nil
	}
	convID := conversationFromContext(ctx)
	wsID := ca.Workspace
	if wsID == "" {
		wsID = a.loadedWorkspace(handle, convID)
	}
	if wsID != "" {
		if _, err := us.GetWorkspace(wsID); err != nil {
			return fmt.Sprintf("workspace %s does not exist — name one of the user's workspaces", wsID), nil
		}
	}
	dir := func(id string) string { return a.wsSkillsDir(handle, id) }

	tryGlobal := ca.Tier == "global" || ca.Tier == ""
	tryWS := (ca.Tier == "workspace" && wsID != "") || (ca.Tier == "" && wsID != "")
	if tryWS && !wsSkillExists(dir(wsID), name) {
		tryWS = false
	}
	if tryGlobal && wsID != "" && wsSkillExists(dir(wsID), name) && ca.Tier == "" {
		// auto-resolution: the workspace skill wins (same rule as load).
		tryGlobal = false
	}
	if tryGlobal {
		err := us.DeleteSkill(name)
		if err == nil {
			_, _ = a.removeLoadedSkill(us, convID, skillRef{name: name, tier: "global"}.key())
			return fmt.Sprintf("deleted global skill %q", name), nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return "could not delete the skill: " + err.Error(), nil
		}
		if ca.Tier == "global" {
			return fmt.Sprintf("no global skill named %q", name), nil
		}
	}
	if tryWS {
		if err := os.Remove(wsSkillFileFor(dir(wsID), name)); err != nil {
			return fmt.Sprintf("no skill named %q in workspace %s", name, wsID), nil
		}
		_, _ = a.removeLoadedSkill(us, convID, skillRef{name: name, tier: "workspace", wsID: wsID}.key())
		return fmt.Sprintf("deleted skill %q from workspace %s", name, wsID), nil
	}
	// Nothing user-side under the name: if it is a harness skill, say that
	// (read-only) instead of the generic "no skill".
	if skills.ByName(name) != nil {
		return fmt.Sprintf("harness skills are read-only — %q ships with this build (the user can hide it on the Skills page); skill_delete only removes skills bevin wrote", name), nil
	}
	return fmt.Sprintf("no skill named %q to delete (no global skill by that name%s)", name, loadedWSTail(wsID)), nil
}

func loadedWSTail(wsID string) string {
	if wsID == "" {
		return ""
	}
	return fmt.Sprintf(" or in workspace %s", wsID)
}

func (a *Agent) execSetWorkspace(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ca struct {
		WorkspaceID *string `json:"workspace_id"`
	}
	if err := json.Unmarshal(args, &ca); err != nil {
		return "invalid arguments: " + err.Error(), nil
	}
	convID := conversationFromContext(ctx)
	if convID == "" {
		return "no conversation context for set_workspace", nil
	}
	us, errMsg := a.userStoreOrResult(handle)
	if us == nil {
		return errMsg, nil
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return "could not read this conversation: " + err.Error(), nil
	}
	wsTitle := func(id string) string {
		if ws, err := us.GetWorkspace(id); err == nil {
			return ws.Title
		}
		return id
	}

	defaultWS := ActiveWorkspaceID(us, "") // the always-active default

	if ca.WorkspaceID == nil { // report the current pointer
		if conv.WorkspaceID != "" {
			return fmt.Sprintf("this conversation works in workspace %s (\"%s\")", conv.WorkspaceID, wsTitle(conv.WorkspaceID)), nil
		}
		if defaultWS != "" {
			return fmt.Sprintf("this conversation has no explicit workspace pointer — it works in the default workspace %s (\"%s\")", defaultWS, wsTitle(defaultWS)), nil
		}
		return "no workspace is loaded in this conversation", nil
	}
	target := strings.TrimSpace(*ca.WorkspaceID)
	if target != "" {
		if _, err := us.GetWorkspace(target); err != nil {
			return fmt.Sprintf("workspace %s does not exist — name one of the user's workspaces", target), nil
		}
	}
	if target == conv.WorkspaceID {
		if target == "" {
			if defaultWS != "" {
				return fmt.Sprintf("this conversation already works in the default workspace %s (\"%s\") — no change", defaultWS, wsTitle(defaultWS)), nil
			}
			return "no workspace is loaded in this conversation (no change)", nil
		}
		return fmt.Sprintf("this conversation already works in workspace %s (\"%s\") — no change", target, wsTitle(target)), nil
	}
	if err := us.SetConversationWorkspace(convID, target); err != nil {
		return "could not update the conversation: " + err.Error(), nil
	}
	evicted := []string{}
	if conv.WorkspaceID != "" {
		var err error
		evicted, err = a.evictWorkspaceSkills(us, convID, conv.WorkspaceID)
		if err != nil {
			return "could not update this conversation's loaded skills: " + err.Error(), nil
		}
	}
	if target == "" {
		if defaultWS != "" {
			out := fmt.Sprintf("the pointer was cleared — this conversation now works in the default workspace %s (\"%s\")", defaultWS, wsTitle(defaultWS))
			if len(evicted) > 0 {
				out += fmt.Sprintf("; its previously loaded skills were unloaded (%s)", strings.Join(evicted, ", "))
			}
			return out + ".", nil
		}
		out := "the workspace was cleared — this conversation now has no workspace"
		if len(evicted) > 0 {
			out += fmt.Sprintf("; its previously loaded skills were unloaded (%s)", strings.Join(evicted, ", "))
		}
		return out + ".", nil
	}
	out := fmt.Sprintf("this conversation now works in workspace %s (\"%s\") — its skills are available (skill_search), and search's default file scope is now this workspace", target, wsTitle(target))
	if len(evicted) > 0 {
		out += fmt.Sprintf("; skills previously loaded from %s were unloaded (%s)", conv.WorkspaceID, strings.Join(evicted, ", "))
	}
	return out + ".", nil
}
