package agent

// EGRESS CAPTURE (the audit trail's agent-side seam — design log AUDIT,
// step 2): every lane's hook funnels into recordEgress, which appends one
// row to the per-user egress_events table. The rules:
//
//   - BEST-EFFORT: a capture failure must never fail or delay the action
//     being audited (the trail is observability, not a gate — the user's
//     standing instruction). Failures log to the operator surface only.
//   - NAMES/METADATA ONLY: nothing secret may reach a row. The declared
//     scan runs on the PRE-substitution command text (after vault
//     resolution the text holds secret VALUES); the vault lane records
//     entry NAMES and the target command's first word, never the command
//     body; the mail lane records the recipient + subject (the user's
//     own outbound intent — visible to the user, never to the model).
//   - OBSERVED vs DECLARED: observed = the harness saw the request (a CDP
//     event, a provider call, a send, a resolution); declared = hosts
//     parsed from command text (exec/pty cannot see the environment's
//     socket layer in v1 — the audit page labels the distinction).

import (
	"context"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"strings"

	"github.com/utopiafallen/bevin/internal/store"
)

// egressDetailCap bounds a row's detail (one command/query — enough to
// identify the action, small enough that a pathological argument list
// cannot bloat the trail).
const egressDetailCap = 500

// recordEgress appends one egress row (the single capture seam — the lane
// hooks above it build the row, this function owns the store). ctx carries
// the conversation (runTurn sets it); a hook outside a turn ("" conv) is
// fine — the row still carries the lane + host.
func (a *Agent) recordEgress(ctx context.Context, handle, lane, kind, host, detail string) {
	a.recordEgressConv(handle, conversationFromContext(ctx), lane, kind, host, detail)
}

// recordEgressConv is the store half, for hooks that already hold the
// conversation (the browser lane resolves it from the tab's ownership —
// the CDP event carries no turn context).
func (a *Agent) recordEgressConv(handle, convID, lane, kind, host, detail string) {
	if len(detail) > egressDetailCap {
		detail = detail[:egressDetailCap] + "…"
	}
	us, err := a.userStore(handle)
	if err != nil {
		slog.Warn("egress: no user store", "handle", handle, "lane", lane, "err", err)
		return
	}
	if err := us.AppendEgressEvent(store.EgressEvent{
		ConvID: convID,
		Lane:   lane,
		Kind:   kind,
		Host:   host,
		Detail: detail,
	}); err != nil {
		slog.Warn("egress: append failed", "handle", handle, "lane", lane, "err", err)
	}
}

// recordDeclaredEgress is the exec/pty lane's hook: scan the command text
// for hosts and append ONE declared row per host (the audit page groups
// them by conversation). It MUST be called with the PRE-substitution text
// (see the header) — the callers pass the command before vault
// resolution.
func (a *Agent) recordDeclaredEgress(ctx context.Context, handle, lane, command string) {
	a.recordDeclaredEgressConv(handle, conversationFromContext(ctx), lane, command)
}

// recordDeclaredEgressConv is the same scan for hooks that hold the
// conversation explicitly (the pty seam derives it from its own guard).
func (a *Agent) recordDeclaredEgressConv(handle, convID, lane, command string) {
	hosts := declaredHosts(command)
	if len(hosts) == 0 {
		return
	}
	detail := command
	if len(detail) > egressDetailCap {
		detail = detail[:egressDetailCap] + "…"
	}
	for _, h := range hosts {
		a.recordEgressConv(handle, convID, lane, store.KindDeclared, h, detail)
	}
}

// recordVaultEgress is the vault lane's hook (exec + pty seams): the
// entries just resolved into a command. One row, entry NAMES + the
// target's first word — never the command body (it held the references,
// and the row must not become a place to reconstruct what ran with which
// secret values' shape).
func (a *Agent) recordVaultEgress(ctx context.Context, handle, command string, entries []string) {
	a.recordVaultEgressConv(handle, conversationFromContext(ctx), command, entries)
}

// recordVaultEgressConv — the explicit-conversation form (the pty seam).
func (a *Agent) recordVaultEgressConv(handle, convID, command string, entries []string) {
	if len(entries) == 0 {
		return
	}
	host := ""
	if fields := strings.Fields(command); len(fields) > 0 {
		host = fields[0]
	}
	a.recordEgressConv(handle, convID, "vault", store.KindObserved, host, "resolved: "+strings.Join(entries, ", "))
}

// ---------------------------------------------------------------------------
// declared host scan (the exec/pty lanes' declared rows)
// ---------------------------------------------------------------------------

// urlLikeRE finds scheme-URLs in command text (the observed-grade
// certainty within a declared lane: the text literally names the target).
var urlLikeRE = regexp.MustCompile(`(?:https?|ftp)://[^\s"'` + "`" + `]+`)

// ipLikeRE finds IPv4 literals (optionally :port) — the no-TLD hosts.
var ipLikeRE = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`)

// domainLikeRE finds bare domains as standalone tokens (>= 2 labels;
// the context checks in declaredHosts decide whether the token is a
// host or a file/path fragment).
var domainLikeRE = regexp.MustCompile(`\b([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+)\b`)

// fileExtNoise are common FILE extensions that look like short-TLD
// domains in command text (notes.md, build.sh, config.yaml). A token is
// not a host when its last label is one of these.
var fileExtNoise = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "fish": true, "py": true,
	"pyc": true, "go": true, "mod": true, "sum": true, "rs": true,
	"ts": true, "tsx": true, "js": true, "jsx": true, "mjs": true,
	"cjs": true, "css": true, "scss": true, "html": true, "htm": true,
	"xml": true, "json": true, "jsonl": true, "yaml": true, "yml": true,
	"toml": true, "ini": true, "cfg": true, "conf": true, "env": true,
	"txt": true, "md": true, "markdown": true, "rst": true, "org": true,
	"log": true, "lock": true, "db": true, "sqlite": true, "sql": true,
	"csv": true, "tsv": true, "parquet": true, "gz": true, "zip": true,
	"tar": true, "bz2": true, "xz": true, "7z": true, "pdf": true,
	"png": true, "jpg": true, "jpeg": true, "gif": true, "svg": true,
	"webp": true, "ico": true, "wasm": true, "bin": true, "exe": true,
	"dll": true, "so": true, "dylib": true, "out": true, "class": true,
	"h": true, "hpp": true, "c": true, "cc": true, "cpp": true, "java": true,
	"kt": true, "rb": true, "pl": true, "lua": true, "php": true,
	"vim": true, "el": true, "clj": true, "scala": true, "swift": true,
	"m": true, "mm": true, "proto": true, "graphql": true, "gql": true,
	"diff": true, "patch": true, "sumdb": true, "editorconfig": true,
	// "server" is not a real TLD — python -m http.server must not read
	// as a destination.
	"server": true,
}

// declaredHosts scans command text for hosts: scheme-URLs (host extracted),
// IPv4 literals, and bare domains. It returns a deduped, first-seen-ordered
// list (the trail wants the action's hosts, not a bag). It is a
// DECLARATION reader — best effort, no false-precision: it must never
// return a path, a file, an email local-part, or a version string as a
// host (the table test pins the boundary).
func declaredHosts(command string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(h string) {
		h = strings.ToLower(strings.TrimRight(h, ".,;:))】'\""))
		if h == "" || seen[h] {
			return
		}
		seen[h] = true
		out = append(out, h)
	}
	for _, m := range urlLikeRE.FindAllString(command, -1) {
		if u, err := url.Parse(m); err == nil && u.Hostname() != "" {
			add(u.Hostname())
		}
	}
	for _, m := range ipLikeRE.FindAllString(command, -1) {
		// The regex tolerates a :port — the host is the address part.
		if i := strings.LastIndex(m, ":"); i >= 0 {
			m = m[:i]
		}
		add(m)
	}
	for _, m := range domainLikeRE.FindAllStringSubmatch(command, -1) {
		tok := m[1]
		// Context that disqualifies a token: a PATH element (prev / or
		// the Windows path backslash), or a longer dotted run it is a
		// tail of (prev .). An @ prefix does NOT disqualify — in
		// user@host.example and a@b.com the domain IS the host (the
		// local part never matches: the regex needs >= 2 labels and a
		// real TLD-ish tail).
		i := strings.Index(command, tok)
		if i > 0 {
			prev := command[i-1]
			if prev == '/' || prev == '\\' || prev == '.' {
				continue
			}
		}
		last := tok[strings.LastIndex(tok, ".")+1:]
		if fileExtNoise[last] {
			continue
		}
		// A single-label token can't be a domain here (the regex
		// requires >= 2 labels) — but a label that is ALL digits is an
		// ipLike candidate already handled; skip version-ish tokens like
		// 1.2.3 (three digit labels = an ip shape without 4 parts).
		if allDigitLabels(tok) {
			continue
		}
		add(tok)
	}
	return out
}

// allDigitLabels reports whether every dot-label is digits (1.2.3, 2.7.0 —
// version strings; 4-part digit shapes are IPs and ipLikeRE owns them).
func allDigitLabels(tok string) bool {
	parts := strings.Split(tok, ".")
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

// mailHostFor is the mail lane's host (the recipient's domain — the
// destination, not the relay; v1 has no observable relay layer). The
// angle-bracket form ("First Last <a@x.io>") is the display address; the
// domain is taken from inside the brackets.
func mailHostFor(to string) string {
	to = strings.TrimSpace(to)
	if lt, gt := strings.IndexByte(to, '<'), strings.LastIndexByte(to, '>'); lt >= 0 && gt > lt {
		to = strings.TrimSpace(to[lt+1 : gt])
	}
	if h, _, err := net.SplitHostPort(to); err == nil {
		return h
	}
	if i := strings.LastIndex(to, "@"); i >= 0 {
		return to[i+1:]
	}
	return to
}

// egressHostFor is the browser lane's host (from the observed request URL).
func egressHostFor(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil {
		return u.Hostname()
	}
	return rawURL
}
