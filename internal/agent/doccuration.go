// The recurring doc-curation task (the design log's KNOWLEDGE CLASSES
// section) — cron BUILT-IN #3, mirroring the memory-curation (#1) and
// skill-curation (#2) built-ins: a 1-minute schedule whose hook
// re-checks the working set (policy in the script), and whose task
// action hands the pass its file list.
//
// Documentation is the third knowledge class (memories = user facts,
// skills = repeatable procedures, docs = domain knowledge as plain
// markdown in workspaces). The maintenance pass is deliberately NARROW —
// it never re-investigates or re-verifies a doc's claims against the
// world (that would cost a re-read of every fact per pass); it does the
// three things a growing corpus needs between active sessions:
// near-duplicate elimination, cross-reference consistency, trimming.
//
// Working set (the per-file windows, policy in the hook's arguments):
// AGENT-created docs only (source='agent' — provenance is frozen for the
// file's lifetime; user docs never enter the pass), modified more than
// 2 weeks ago (a doc being actively worked on gets a fresh window), and
// never curated or curated more than 4 weeks ago. Newest first, capped
// at 20 — the cap bounds a pass even over an accumulated corpus; the
// rest rolls forward pass by pass (each DONE settle stamps the pass's
// files, so the working set shrinks).
//
// Settlement: on fire the engine stashes the fire-time working set in
// user_state (the audit context is size-capped; the stash is not); when
// the pass settles DONE the task runner stamps every listed file
// last_curated_at and consumes the stash (tasks.go's
// settleDocCuration). A blocked/canceled pass leaves the stash — the
// next fire overwrites it with the fresh working set (the retry).
package agent

import (
	"encoding/json"
	"errors"

	"github.com/utopiafallen/bevin/internal/store"
)

// DocCurationTaskTitle: the doc-curation task's title (the owned
// conversation is "task: " + this; the curation_active guard and the
// settle are title/job-scoped on it, like the other two built-ins).
const DocCurationTaskTitle = "doc curation"

const docCurationCronJobID = "doc-curation"

// docCurationHook: the working-set re-check (policy in the script — the
// two window lengths + the per-pass cap are the hook's literals, the
// same "policy in the script" shape as the memory-curation threshold).
var docCurationHook = `def main(state):
    if bevin.curation_active("doc curation"):
        return {"fire": False, "reason": "doc curation already queued or running"}
    ws = bevin.doc_work_set(14, 28, 20)
    if not ws:
        return {"fire": False, "reason": "no agent docs due (2-week grace / 4-week window)"}
    lines = []
    for d in ws:
        lines.append("- " + d["workspace_id"] + " / " + d["path"] + "  (workspace \"" + d["workspace_title"] + "\")")
    return {"fire": True,
            "context": {"mem_end": bevin.max_doc_mtime(),
                        "files": ws,
                        "file_list": "\n".join(lines)},
            "reason": "curating " + str(len(ws)) + " agent docs"}
`

// docCurationDescriptionTemplate is the pass's work framing (the v1
// rule: no per-task prompt override — the framing lives in the task
// description). The file list rides the cron hook's context
// ({{context.file_list}} — the engine's context binding, design log:
// CRON). The curator works with the normal tool surface (read/edit_file/
// shell) — the files are container paths under the data dir.
const docCurationDescriptionTemplate = "You are curating bevin's workspace documentation — a maintenance pass over the agent-created docs listed below, and NOTHING else (user docs never enter this list; a file not listed is off-limits).\n\n" +
	"Files (workspaces live under the container's data dir at workspaces/<workspace_id>/):\n" +
	"{{context.file_list}}\n\n" +
	"Read each file, then apply the THREE maintenance scopes — and only these. Do NOT re-investigate or re-verify any claim against the world: the docs' facts are taken as given (a full staleness update is explicitly out of scope).\n" +
	"1. NEAR-DUPLICATE ELIMINATION: across the listed files, find docs that carry the same knowledge (same subject, largely overlapping content). Keep the better-organized one, fold the other's unique content into it, and delete the redundant file.\n" +
	"2. CROSS-REFERENCE CONSISTENCY: where listed docs refer to each other (file paths, workspace names, section references) and a reference is broken or stale — by this pass's merges and deletes or before — fix it to point at the current target.\n" +
	"3. TRIMMING: condense redundancy WITHIN a doc — repeated paragraphs, verbose restatements, dead ends — without losing information.\n\n" +
	"If nothing needs doing in a file, leave it exactly as is. As your FINAL step, call advance_task to report done (or blocked, with a note), and make your final reply a concise summary: what you merged, deleted, re-referenced, and trimmed — or 'no changes needed'."

// docCurationWorkSetEntry is the settle's stamp target (the user_state
// stash's element — the minimal pair MarkDocCurated keys on).
type docCurationWorkSetEntry struct {
	WorkspaceID string `json:"workspace_id"`
	Path        string `json:"path"`
}

// stashDocCurationWorkSet persists the fire-time working set (the hook
// context's files list, reduced to the settle's key pair) in user_state
// — the SETTLE's stamp list. Why not the audit context: the audit row's
// context payload is size-capped (a 20-file list can outgrow it, and a
// truncated JSON is unparseable), while the user_state value is not
// capped. The stash is exact (what the hook actually handed the task),
// and it overwrites on every fire (a blocked/canceled pass's stale list
// is replaced by the retry's fresh working set).
func stashDocCurationWorkSet(us *store.UserStore, ctx map[string]any) error {
	raw, _ := ctx["files"].([]any)
	entries := make([]docCurationWorkSetEntry, 0, len(raw))
	for _, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		ws, _ := m["workspace_id"].(string)
		p, _ := m["path"].(string)
		if ws == "" || p == "" {
			continue
		}
		entries = append(entries, docCurationWorkSetEntry{WorkspaceID: ws, Path: p})
	}
	if len(entries) == 0 {
		return errors.New("doc curation: the hook's context carried no usable file list")
	}
	b, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	return us.SetUserState(store.UserStateKeyDocCurationWorkSet, string(b))
}

// settleDocCuration is the DONE pass's settlement (called from the task
// runner's settle path): stamp every file in the fire-time working set
// (the user_state stash) last_curated_at and consume the stash. A DONE
// pass inspected every listed file — edited ones and judged-fine ones
// alike — so the stamp re-arms the 4-week window for the whole set.
// Blocked/canceled passes never reach here (the stash stays; the next
// fire overwrites it with the fresh working set). A corrupt stash must
// not wedge the settle (the files simply wait out their mtime window).
func (a *Agent) settleDocCuration(handle string, us *store.UserStore) {
	v, ok, err := us.GetUserState(store.UserStateKeyDocCurationWorkSet)
	if err != nil || !ok {
		return
	}
	var entries []docCurationWorkSetEntry
	if err := json.Unmarshal([]byte(v), &entries); err != nil {
		return
	}
	now := nowUTC()
	for _, e := range entries {
		_ = us.MarkDocCurated(e.WorkspaceID, e.Path, now)
	}
	_ = us.DeleteUserState(store.UserStateKeyDocCurationWorkSet)
}

// docCurationCronJobDef builds the built-in's row definition (the clock
// fields are zero on first insert — the job is due on the first tick —
// and SURVIVE re-syncs: UpsertCronJob only overwrites a system row's
// definition fields). The 1-minute schedule mirrors the other two
// built-ins: the cadence control is the per-file windows (the hook
// fires exactly when a working set exists, and a DONE pass re-arms it
// 4 weeks out for the files it touched).
func docCurationCronJobDef() store.CronJob {
	cfg, _ := json.Marshal(map[string]any{
		"title":       DocCurationTaskTitle,
		"description": docCurationDescriptionTemplate,
		"mem_start":   0,
		"mem_end":     "context.mem_end",
	})
	return store.CronJob{
		ID:            docCurationCronJobID,
		Name:          DocCurationTaskTitle,
		Owner:         "system",
		Enabled:       true,
		ScheduleKind:  "interval",
		ScheduleValue: "1m",
		HookSource:    docCurationHook,
		ActionKind:    "task",
		ActionConfig:  string(cfg),
		NextDueAt:     0,
	}
}
