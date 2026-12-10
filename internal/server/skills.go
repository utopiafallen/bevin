package server

// The user side of the SKILL SYSTEM: the AGENT authors skills; the user REVIEWs and DELETEs them —
// never creates or edits. Global skills are store rows; workspace-local
// skills are.SKILLS/ files in the workspace folder (the disk is the
// source of truth, exactly like the workspace files — the listing reads
// the files, the delete removes one).

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/utopiafallen/bevin/internal/agentmail"
	"github.com/utopiafallen/bevin/internal/skills"
	"github.com/utopiafallen/bevin/internal/store"
)

// skillWire is the user-facing form of a skill — the full body, this is a
// review surface (the workspace page renders it for reading). ContentHTML is
// the body rendered by the approved static renderer (agentmail.RenderHTML —
// goldmark, raw HTML omitted, unsafe URLs sanitized): the skill view modal
// inserts it. BevinMD — the chat streaming subset — is for chat, not for
// static documents.
type skillWire struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     string `json:"content"`
	ContentHTML string `json:"content_html"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// GET /api/skills — the user's global skills.
func (a *App) listSkills(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	sks, err := us.ListSkills()
	if err != nil {
		log.Printf("list skills: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	out := make([]skillWire, 0, len(sks))
	for _, s := range sks {
		out = append(out, skillWire{Name: s.Name, Description: s.Description, Content: s.Content, ContentHTML: agentmail.RenderHTML(s.Content), CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt})
	}
	// The harness skills this build ships: read-only, listed with each user's hidden flag — the hide
	// state the Skills page toggles (POST /api/skills/harness).
	harness := make([]harnessWire, 0, len(skills.All()))
	hidden := a.hiddenHarnessNames(us)
	for _, s := range skills.All() {
		harness = append(harness, harnessWire{Name: s.Name, Description: s.Description, Content: s.Content, ContentHTML: agentmail.RenderHTML(s.Content), Hidden: hidden[s.Name]})
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": out, "harness": harness})
}

// harnessWire is the user-facing form of a harness skill — the full body
// (the view modal renders it) plus the per-user hidden flag. No
// timestamps: the build is the changelog (the design's build-version
// decision).
type harnessWire struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     string `json:"content"`
	ContentHTML string `json:"content_html"`
	Hidden      bool   `json:"hidden"`
}

// hiddenHarnessNames reads the user's hidden harness skill names (the
// user_state row the Skills page writes) as a set.
func (a *App) hiddenHarnessNames(us *store.UserStore) map[string]bool {
	hidden := map[string]bool{}
	v, ok, err := us.GetUserState(store.UserStateKeyHiddenHarnessSkills)
	if err != nil || !ok {
		return hidden
	}
	var names []string
	_ = json.Unmarshal([]byte(v), &names)
	for _, n := range names {
		hidden[n] = true
	}
	return hidden
}

// POST /api/skills/harness {name, hidden} — hide (or un-hide) a harness
// skill for this user: the per-user flag that keeps skill_search from
// offering it. The skill itself stays in the build (read-only); hiding
// is an offering choice, not an erasure.
func (a *App) setHarnessSkillHidden(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	var b struct {
		Name   string `json:"name"`
		Hidden bool   `json:"hidden"`
	}
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return
	}
	name := strings.TrimSpace(b.Name)
	if skills.ByName(name) == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no harness skill named " + name + " in this build"})
		return
	}
	hidden := a.hiddenHarnessNames(us)
	if b.Hidden {
		hidden[name] = true
	} else {
		delete(hidden, name)
	}
	names := make([]string, 0, len(hidden))
	for n := range hidden {
		names = append(names, n)
	}
	sort.Strings(names)
	val := "[]"
	if len(names) > 0 {
		enc, _ := json.Marshal(names)
		val = string(enc)
	}
	if err := us.SetUserState(store.UserStateKeyHiddenHarnessSkills, val); err != nil {
		log.Printf("set harness skill hidden %q: %v", name, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// DELETE /api/skills?name=... — hard-delete a global skill (the user's
// only write on skills; the agent re-creates what it needs in a later
// conversation — the deferred zombie-skill guard).
func (a *App) deleteSkill(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	if err := us.DeleteSkill(name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			if skills.ByName(name) != nil {
				// The design's name-reservation: a harness skill is not a
				// store row to delete — the read-only floor is hide-able
				// (POST /api/skills/harness), not deletable.
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "harness skills are read-only — hide them on the Skills page instead"})
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no global skill named " + name})
			return
		}
		log.Printf("delete skill %q: %v", name, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// wsSkillFileWire is the on-disk.SKILLS/ file shape — the P10 fields
// (name/description/content/created_at/updated_at), one file per skill.
type wsSkillFileWire struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     string `json:"content"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// listWsSkillFiles reads a workspace's.SKILLS/ folder from disk (sorted;
// unreadable or malformed files are skipped, mirroring the agent's reader).
func listWsSkillFiles(folder string) []wsSkillFileWire {
	matches, _ := filepath.Glob(filepath.Join(folder, ".SKILLS", "*.json"))
	sort.Strings(matches)
	var out []wsSkillFileWire
	for _, p := range matches {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var f wsSkillFileWire
		if err := json.Unmarshal(data, &f); err != nil || f.Name == "" {
			continue
		}
		out = append(out, f)
	}
	return out
}

// wsSkillEntry is one workspace-local skill in the aggregate listing —
// the.SKILLS/ file's fields plus the WORKSPACE it belongs to (the skills
// page's second list carries a workspace column).
type wsSkillEntry struct {
	WorkspaceID    string `json:"workspace_id"`
	WorkspaceTitle string `json:"workspace_title"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	Content        string `json:"content"`
	ContentHTML    string `json:"content_html"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

// GET /api/workspaces/skills — EVERY workspace's local skills with
// attribution (the skills page's "workspace-local" list — one row per
// skill, the workspace column showing whose it is).
func (a *App) allWorkspaceSkills(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	wss, err := us.ListWorkspaces()
	if err != nil {
		log.Printf("list workspaces: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	var out []wsSkillEntry
	for _, ws := range wss {
		for _, f := range listWsSkillFiles(ws.FolderPath) {
			out = append(out, wsSkillEntry{WorkspaceID: ws.ID, WorkspaceTitle: ws.Title, Name: f.Name, Description: f.Description, Content: f.Content, ContentHTML: agentmail.RenderHTML(f.Content), CreatedAt: f.CreatedAt, UpdatedAt: f.UpdatedAt})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].WorkspaceTitle != out[j].WorkspaceTitle {
			return out[i].WorkspaceTitle < out[j].WorkspaceTitle
		}
		return out[i].Name < out[j].Name
	})
	if out == nil {
		out = []wsSkillEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": out})
}

// DELETE /api/workspaces/{id}/skills?name=... — remove one.SKILLS/ file
// (matched by the skill's NAME field, not the slug — the file name is an
// implementation detail the user never sees).
func (a *App) deleteWorkspaceSkill(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	dir := filepath.Join(ws.FolderPath, ".SKILLS")
	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, p := range matches {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var f wsSkillFileWire
		if err := json.Unmarshal(data, &f); err != nil || f.Name != name {
			continue
		}
		if err := os.Remove(p); err != nil {
			log.Printf("delete workspace skill %q: %v", name, err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "no skill named " + name + " in this workspace"})
}
