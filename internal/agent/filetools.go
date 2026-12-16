package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/sandbox"
)

// edit_file (WS4): exact-match file edits anywhere in the USER'S CONTAINER
// (container STATE — the container is the shared medium between the user's
// parallel conversations). Paths are container-absolute. The match is
// verified against the file's CURRENT content at execution time, so an edit
// can never be applied to content that isn't there: if the file changed
// since the model last looked, it gets the closest current region back
// (the self-healing signal) — never a blind overwrite. Line endings are
// matched leniently (CRLF and LF are interchangeable — the model's
// old_string and the file may use different ones); the replacement is
// written in the matched region's own line-ending style, so an edit
// never mixes line-ending styles into a file. All failure modes
// are RESULTS back to the model, never a turn error — the same contract as
// web_search/web_browser.
//
// The harness tracks NO state between reads and writes: the exact-match
// anchor IS the change detector, against every writer (another conversation
// of the same user, the user's own editor, a script). Whole-file reads and
// writes are shell commands' job; edit_file is the surgical edit.

// editArgs is the raw argument shape (unknown fields are ignored, missing
// optional ones zero out).
type editArgs struct {
	Path       string `json:"path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

func registerEditTool(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name:        "edit_file",
		Description: "Replace an exact string in a text file anywhere in the user's container (absolute path; workspaces live under workspaces/<id>/ in the mapped data dir). The match is verified against the file's CURRENT content — if it changed since you last read it, you get the closest current region back instead of a silent overwrite. Line endings are matched leniently (CRLF/LF interchangeable). Preferred workflow: exec creates and removes files; edit_file sets content — for a new file, create it near-empty via exec, then fill it in place here.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "absolute path inside the user's container",
				},
				"old_string": map[string]any{
					"type":        "string",
					"description": "the exact text to find (including whitespace; CRLF and LF line endings are interchangeable)",
				},
				"new_string": map[string]any{
					"type":        "string",
					"description": "the replacement text (empty deletes the match)",
				},
				"replace_all": map[string]any{
					"type":        "boolean",
					"description": "replace every occurrence (default: the match must be unique)",
				},
			},
			"required": []string{"path", "old_string"},
		},
		Execute: a.execEditFile,
	})
}

// containerPath normalizes + validates a container-absolute path (the
// platform-native form inside the container). The error text is
// model-facing.
func containerPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("path is required")
	}
	if strings.ContainsRune(p, '\x00') {
		return "", errors.New("invalid path")
	}
	if runtime.GOOS == "windows" {
		if len(p) < 3 || !isASCIILetter(p[0]) || p[1] != ':' || (p[2] != '\\' && p[2] != '/') {
			return "", errors.New(`path must be absolute inside the container (e.g. C:\data\workspaces\<id>\app.go)`)
		}
		// A colon after the drive letter targets an NTFS alternate data
		// stream (content invisible to listings, retrievable by name).
		if strings.ContainsRune(p[3:], ':') {
			return "", errors.New("paths must not contain ':' after the drive letter (on Windows a colon is the NTFS data-stream separator)")
		}
		p = strings.ReplaceAll(p, "/", `\`)
		return filepath.Clean(p), nil
	}
	if !strings.HasPrefix(p, "/") {
		return "", errors.New("path must be absolute inside the container (e.g. /data/workspaces/<id>/app.go)")
	}
	return path.Clean(p), nil
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// userDirPath is the user's data directory on the SERVER side
// (<dataDir>/users/<handle>) — the place the container backend maps its
// data dir (ContainerDataDir) into.
func (a *Agent) userDirPath(handle string) string {
	return filepath.Join(a.dataDir, "users", handle)
}

// containerDataDir is the live backend's mapped data dir ("" when the
// platform has no container backend — no user-environment view exists,
// only the server-side paths).
func (a *Agent) containerDataDir() string {
	if bk := a.containerBackend(); bk != nil {
		return bk.ContainerDataDir()
	}
	return ""
}

// relativeUnder returns p with the base prefix stripped ("" and false
// when p is not strictly under base). Both sides compare in slash form,
// case-INSENSITIVELY on windows (the model may write c:\data for
// C:\data — the filesystem does not distinguish).
func relativeUnder(base, p string) (string, bool) {
	b := strings.TrimRight(strings.ReplaceAll(base, `\`, "/"), "/")
	s := strings.ReplaceAll(p, `\`, "/")
	if b == "" || len(s) <= len(b) {
		return "", false
	}
	ok := strings.HasPrefix(s, b)
	if runtime.GOOS == "windows" {
		ok = strings.EqualFold(s[:len(b)], b)
	}
	if !ok || s[len(b)] != '/' {
		return "", false
	}
	rest := strings.TrimLeft(s[len(b)+1:], "/")
	return rest, rest != ""
}

// userPathForServerPath reports a file that lives in the user dir in the
// form the USER'S ENVIRONMENT sees it: the server's <userDir>/<rel> is
// the container's <containerDataDir>/<rel> (C:\data\... on windows,
// /data/... on linux). Files outside the user dir — and platforms
// without a container backend — come back unchanged (only the
// server-side path is reachable there).
func (a *Agent) userPathForServerPath(handle, serverPath string) string {
	cdd := a.containerDataDir()
	if cdd == "" {
		return serverPath
	}
	rel, ok := relativeUnder(a.userDirPath(handle), serverPath)
	if !ok {
		return serverPath
	}
	return filepath.Join(cdd, rel)
}

// serverPathForUserPath is userPathForServerPath's inverse at READ time
// (send_agent_mail's attachments): a path under the container's data dir
// names a file in the user dir, which the server-side reader finds at
// <userDir>/<rest>. Other paths (server-local files) come back
// unchanged and are read where they are.
func (a *Agent) serverPathForUserPath(handle, p string) string {
	cdd := a.containerDataDir()
	if cdd == "" {
		return p
	}
	rel, ok := relativeUnder(cdd, p)
	if !ok {
		return p
	}
	return filepath.Join(a.userDirPath(handle), rel)
}

// UserPathForServerPath is userPathForServerPath's exported form: the
// server package reports files in the spelling the USER'S ENVIRONMENT
// sees them (the chat upload response's user_path — the name authority
// the transcript marker is composed from).
func (a *Agent) UserPathForServerPath(handle, serverPath string) string {
	return a.userPathForServerPath(handle, serverPath)
}

// ServerPathForUserPath is serverPathForUserPath's exported form: the
// server package RECEIVES user-environment paths (the message body's
// image attachments carry the upload response's user_path) and must
// address the file where the SERVER sees it.
func (a *Agent) ServerPathForUserPath(handle, userPath string) string {
	return a.serverPathForUserPath(handle, userPath)
}

// chatImagePathMeta reports a user-environment path's WORKSPACE
// addressing (the image-path standard's pointer halves): the workspace
// id + the workspace-relative slash path, for a file under the
// workspaces/ root (the layout every current workspace folder has:
// <user dir>/workspaces/<id>/...). ("", "") when the path is not one
// (a capture under a scratch dir, a stray file, a server-local path —
// those keep their bytes-copied rows).
func (a *Agent) chatImagePathMeta(handle, userPath string) (wsID, rel string) {
	serverPath := a.serverPathForUserPath(handle, userPath)
	rest, ok := relativeUnder(a.userDirPath(handle), serverPath)
	if !ok {
		return "", ""
	}
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) != 3 || parts[0] != "workspaces" || parts[1] == "" || parts[2] == "" {
		return "", ""
	}
	return parts[1], parts[2]
}

// ChatImageWorkspacePath is chatImagePathMeta's exported form: the
// server composes a workspace file's served URL from it (the queue
// strip's image grid — the queued row carries the user-environment path,
// which the browser cannot address; the URL it gets is
// /api/workspaces/<wsID>/files/raw?path=<rel>).
func (a *Agent) ChatImageWorkspacePath(handle, userPath string) (wsID, rel string) {
	return a.chatImagePathMeta(handle, userPath)
}

// refreshWorkspaceFileMeta updates the P12 metadata row when the edited
// path is a WORKSPACE file (the default layout: a workspace folder under
// the mapped data dir) so search/ingest sees the agent's edit. Non-
// workspace container files have no P12 rows. Best-effort — the file is on
// disk and listings walk from disk; a metadata failure is logged, never
// returned.
func (a *Agent) refreshWorkspaceFileMeta(handle, containerPath, dataDir string, content []byte) {
	// Compare in slash form (the data dir is C:\data on windows, /data on
	// linux).
	cp := strings.ReplaceAll(containerPath, `\`, "/")
	prefix := strings.TrimRight(strings.ReplaceAll(dataDir, `\`, "/"), "/") + "/"
	if !strings.HasPrefix(cp, prefix) {
		return
	}
	rel, _ := strings.CutPrefix(cp, prefix) // "workspaces/<id>/<rest>"
	rest, ok := strings.CutPrefix(rel, "workspaces/")
	if !ok {
		return
	}
	wsID, wsRel, cut := strings.Cut(rest, "/")
	if !cut || wsID == "" || wsRel == "" {
		return
	}
	us, err := a.userStore(handle)
	if err != nil {
		return
	}
	ws, err := us.GetWorkspace(wsID)
	if err != nil {
		return
	}
	if ws.FolderPath != "" {
		return // custom folder: not the mapped default layout
	}
	sum := sha256.Sum256(content)
	// The row's kind follows the type registry (an edited file whose
	// extension isn't on the allowlist is an asset row, not a doc).
	kind := ClassifyFileType(path.Base(wsRel)).RowKind()
	if err := us.UpsertWorkspaceFile(ws.ID, path.Base(wsRel), wsRel, int64(len(content)), hex.EncodeToString(sum[:]), "agent", kind, nowUTC()); err != nil {
		log.Printf("edit_file metadata: %v", err)
		return
	}
	// File content ingestion:
	// the agent's own write is the primary ingest point — chunk + embed +
	// upsert the points now so the nudge's file leg and the workspace
	// search see the change without waiting for the drift sweep.
	// Best-effort, like the metadata (a file that is on disk but not
	// indexed is a sweep miss, never a failed edit).
	a.ingestWorkspaceFileAfterWrite(handle, ws.ID, wsRel, content)
}

// nowUTC is the agent-side RFC3339 stamp for the P12 mtime (the store's
// own nowUTC is unexported; the format must match the store's — the
// curation windows parse it with time.RFC3339Nano).
func nowUTC() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// execEditFile — edit_file.
func (a *Agent) execEditFile(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ea editArgs
	if err := json.Unmarshal(args, &ea); err != nil {
		return fmt.Sprintf("invalid arguments: %v — \"path\" and \"old_string\" are required.", err), nil
	}
	if strings.TrimSpace(ea.OldString) == "" {
		return "edit_file needs a non-empty \"old_string\" (the exact text to replace).", nil
	}
	if ea.OldString == ea.NewString {
		return "old_string and new_string are identical — nothing to change.", nil
	}
	p, err := containerPath(ea.Path)
	if err != nil {
		return err.Error(), nil
	}
	bk := a.containerBackend()
	if bk == nil {
		return "file editing is unavailable on this platform (no container backend).", nil
	}
	if a.diskIsFrozen(handle) {
		return "the user is over their disk cap — file writes are paused. Ask them to free up disk space first.", nil
	}
	// Auto-ensure (the exec tool's pattern): a stopped container is
	// STARTED, not bounced back at the model — Ensure is idempotent (a
	// running container is just a reattach state query; storage is never
	// clobbered).
	if _, err := bk.Ensure(ctx, handle); err != nil {
		return "the user's environment could not be started: " + err.Error(), nil
	}
	data, err := bk.ReadFile(ctx, handle, p)
	if err != nil {
		switch {
		case errors.Is(err, sandbox.ErrNotRunning):
			return "the user's container isn't running — file editing needs it (start it in the container UI).", nil
		case errors.Is(err, sandbox.ErrFileNotFound):
			return fmt.Sprintf("no file at %s — create it first.", p), nil
		case errors.Is(err, sandbox.ErrIsDir):
			return fmt.Sprintf("%s is a directory, not a file.", p), nil
		default:
			return fmt.Sprintf("could not read %s: %v", p, err), nil
		}
	}
	updated, count, why := exactEdit(p, string(data), ea.OldString, ea.NewString, ea.ReplaceAll)
	if why != "" {
		return why, nil
	}
	if err := bk.WriteFileAtomic(ctx, handle, p, []byte(updated)); err != nil {
		return fmt.Sprintf("could not write %s: %v", p, err), nil
	}
	a.refreshWorkspaceFileMeta(handle, p, bk.ContainerDataDir(), []byte(updated))
	if ea.ReplaceAll {
		return fmt.Sprintf("replaced all %d occurrences in %s.", count, p), nil
	}
	return fmt.Sprintf("replaced the match in %s (%d bytes written).", p, len(updated)), nil
}

// exactEdit is the shared exact-match edit core of edit_file (container
// files) and skill_edit (skill content): given the CURRENT text, an anchor
// (old) and a replacement (repl), it returns the updated text, the number
// of occurrences replaced, and a model-facing error message ("" on success
// — updated is the input text then). subject names the thing being edited
// in the messages (a file path for edit_file, the skill for skill_edit).
//
// The anchor is verified against the CURRENT text at call time, so an edit
// can never be applied to text that isn't there: a miss returns the
// closest-region self-healing signal (editNearMiss), a multi-match without
// replace_all asks for more context — never a blind fuzzy apply. Line
// endings are matched leniently (CRLF ~= LF); the replacement is re-lined
// to the matched region's own style.
func exactEdit(subject, text, old, repl string, replaceAll bool) (updated string, count int, why string) {
	if strings.TrimSpace(old) == "" {
		return text, 0, `needs a non-empty "old_string" (the exact text to replace).`
	}
	if old == repl {
		return text, 0, "old_string and new_string are identical — nothing to change."
	}
	count = strings.Count(text, old)
	tolerant := false
	if count == 0 {
		// The byte-exact anchor missed: old uses the other line ending
		// (LF where the text is CRLF, or vice versa). Retry with the two
		// line endings treated as equivalent.
		if c := tolerantCount(text, old); c > 0 {
			count = c
			tolerant = true
		}
	}
	switch {
	case count == 0:
		return text, 0, "no exact match in " + subject + " — " + editNearMiss(text, old)
	case count > 1 && !replaceAll:
		return text, count, fmt.Sprintf("%d occurrences in %s — include more surrounding context to make the match unique, or set replace_all to replace them all.", count, subject)
	}
	if tolerant {
		return tolerantReplace(text, old, repl, replaceAll), count, ""
	}
	if replaceAll {
		return replaceExactAll(text, old, repl), count, ""
	}
	i := strings.Index(text, old)
	region := text[i : i+len(old)]
	return text[:i] + reline(repl, region, text) + text[i+len(old):], count, ""
}

// --- Line-ending-tolerant matching (the CRLF ~= LF retry) ---
//
// The byte-exact anchor runs first — it is the precise one. When it
// misses (the model's old_string uses the other line ending than the
// file), the match is retried with CRLF and LF treated as equivalent,
// and the replacement is re-lined to the matched region's own style,
// so an edit never mixes line-ending styles into a file.

// leNorm collapses CRLF to LF — the only line-ending normalization
// (a lone CR is left alone; whitespace significance is untouched).
func leNorm(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// tolerantCount counts old's occurrences in s with CRLF ~= LF.
func tolerantCount(s, old string) int {
	if old == "" {
		return 0
	}
	return strings.Count(leNorm(s), leNorm(old))
}

// tolerantReplace replaces old's occurrence(s) in s (all, or the single
// one) with repl, matching line endings leniently (CRLF ~= LF). Each
// match's span is located in the original bytes, and repl is re-lined
// to the matched region's line ending, so a CRLF file stays CRLF.
func tolerantReplace(s, old, repl string, all bool) string {
	norm := leNorm(s)
	nOld := leNorm(old)
	if nOld == "" {
		return s
	}
	// toOrig[k] = the index in s of norm's k-th byte (a CRLF pair maps
	// to its LF, the pair's surviving byte).
	toOrig := make([]int, 0, len(s))
	for i := 0; i < len(s); {
		if i+1 < len(s) && s[i] == '\r' && s[i+1] == '\n' {
			toOrig = append(toOrig, i+1)
			i += 2
		} else {
			toOrig = append(toOrig, i)
			i++
		}
	}
	var out strings.Builder
	out.Grow(len(s))
	prev, from := 0, 0
	for {
		i := strings.Index(norm[from:], nOld)
		if i < 0 {
			break
		}
		k := from + i
		start := toOrig[k]
		end := toOrig[k+len(nOld)-1] + 1
		out.WriteString(s[prev:start])
		out.WriteString(reline(repl, s[start:end], s))
		prev, from = end, k+len(nOld)
		if !all {
			break
		}
	}
	out.WriteString(s[prev:])
	return out.String()
}

// replaceExactAll replaces every byte-exact occurrence of old in s
// with repl, each re-lined to its matched region's line-ending style.
func replaceExactAll(s, old, repl string) string {
	var out strings.Builder
	out.Grow(len(s))
	prev, from := 0, 0
	for {
		i := strings.Index(s[from:], old)
		if i < 0 {
			break
		}
		k := from + i
		out.WriteString(s[prev:k])
		out.WriteString(reline(repl, s[k:k+len(old)], s))
		prev, from = k+len(old), k+len(old)
	}
	out.WriteString(s[prev:])
	return out.String()
}

// reline rewrites the replacement text's line endings to the matched
// region's line ending (the file's dominant one when the region has
// none) — a CRLF file stays CRLF, an LF file stays LF.
func reline(repl, region, file string) string {
	le := "\n"
	switch {
	case strings.Contains(region, "\r\n"):
		le = "\r\n"
	case !strings.Contains(region, "\n"):
		le = dominantLineEnding(file)
	}
	r := strings.ReplaceAll(repl, "\r\n", "\n")
	if le == "\r\n" {
		r = strings.ReplaceAll(r, "\n", "\r\n")
	}
	return r
}

// dominantLineEnding is CRLF when the file has more CRLF pairs than lone
// LFs, LF otherwise.
func dominantLineEnding(s string) string {
	crlf := strings.Count(s, "\r\n")
	if crlf > strings.Count(s, "\n")-crlf {
		return "\r\n"
	}
	return "\n"
}

// editNearMiss turns a 0-match edit into the model's self-healing signal:
// casing hints, the closest line region (±3 lines, numbered), and the
// widen-the-match advice. Never a silent fuzzy apply.
func editNearMiss(content, old string) string {
	// Line-ending tolerance (the same CRLF ~= LF as the match):
	// score and display on LF-normalized text so a CRLF file's
	// region reads clean.
	content = leNorm(content)
	old = leNorm(old)
	if countFold := foldCount(content, old); countFold == 1 {
		return "a case-insensitive match exists — fix the casing of old_string to match the file exactly"
	}
	oldLines := strings.Split(strings.TrimRight(old, "\n"), "\n")
	fileLines := strings.Split(content, "\n")
	best, bestScore := -1, 0
	for i, fl := range fileLines {
		score := 0
		for _, ol := range oldLines {
			score += lineOverlap(fl, ol)
		}
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	if best < 0 {
		return "nothing similar in the file — read the current content first, then edit what is actually there"
	}
	start := best - 3
	if start < 0 {
		start = 0
	}
	end := best + 4
	if end > len(fileLines) {
		end = len(fileLines)
	}
	var b strings.Builder
	for i := start; i < end; i++ {
		mark := " "
		if i == best {
			mark = ">"
		}
		fmt.Fprintf(&b, "%s%d|%s\n", mark, i+1, fileLines[i])
	}
	return "closest region (\" > \" marks the best-matching line):\n" + b.String() + "— include more surrounding context in old_string to make the match unique and exact"
}

// lineOverlap scores how much two lines share at their edges (prefix +
// suffix, capped at the shorter line) — enough to surface a near-miss
// region without a real edit-distance implementation.
func lineOverlap(a, b string) int {
	if a == "" || b == "" {
		return 0
	}
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	s := prefix + suffix
	if s > minLen {
		s = minLen
	}
	return s
}

// foldCount counts case-insensitive occurrences (strings.Count over the
// folded pair — old is short, content is bounded by a container text file).
func foldCount(content, old string) int {
	if old == "" {
		return 0
	}
	lc := strings.ToLower(content)
	lo := strings.ToLower(old)
	count := 0
	from := 0
	for {
		i := strings.Index(lc[from:], lo)
		if i < 0 {
			break
		}
		count++
		from += i + len(lo)
	}
	return count
}
