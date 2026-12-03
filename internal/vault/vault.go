// Package vault is bevin's credential vault for the API/token class (the
// design log's CREDENTIAL VAULT section — the BROWSER FLOW open item):
// user-supplied programmatic secrets (a git PAT, an API key, a deploy
// key), stored encrypted at rest and usable by the agent ONLY through
// harness-driven substitution at exec time. The model names the secret;
// it never sees the value.
//
// The two invariants the whole package is shaped around:
//
//  1. THE VALUE NEVER BECOMES AGENT TEXT. No list, result, error, or log
//     line in this package may carry a secret value: errors name the
//     ENTRY (name + binding), never the value; the substitution rewrites
//     the command before it runs and the resolved value rides the
//     process environment, not any returned string.
//  2. BINDING IS AN ALLOWLIST. Every entry is bound to a domain, a
//     service, or a binary. A substitution is refused unless the command
//     that carries the reference actually INVOLVES the bound target — and
//     for a binary binding the binary must be the EXECUTION TARGET of
//     that command (its first token, not an argument somewhere). A
//     manipulated model can therefore not take the user's GitHub PAT and
//     curl it to another host: the harness refuses the substitution.
//
// Crypto: AES-256-GCM under a server key file (32 random bytes, 0o600,
// created at first use). No OS keychain (the design log's rationale:
// bevin's run modes — WSL, an elevated .bat, a service — do not survive
// an OS keychain uniformly, and the sandbox is cgo-free).
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

// ErrNoKey is the vault's unavailable state: the key file is missing or
// unreadable. The vault must fail with THIS error — never fall back to
// plaintext, never re-key (a silent re-key orphans every stored value
// into undecryptable blobs).
var ErrNoKey = errors.New("the vault key is unavailable (missing or unreadable) — no secret was read or written")

// MaxValueBytes caps one secret's size (a token, not a data channel).
const MaxValueBytes = 16 * 1024

// Key is the server's vault key (the file's bytes, held in memory).
type Key struct {
	bits [32]byte
}

// LoadOrCreateKey loads the vault key from path, creating it (32 random
// bytes, 0o600) when absent. A present-but-wrong-sized file is an error
// (corruption — refuse, never guess).
func LoadOrCreateKey(path string) (*Key, error) {
	k := &Key{}
	if data, err := os.ReadFile(path); err == nil {
		if len(data) != 32 {
			return nil, fmt.Errorf("the vault key file is %d bytes, want 32 — refusing to use it (never re-key over a wrong-sized file)", len(data))
		}
		copy(k.bits[:], data)
		return k, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoKey
	}
	if _, err := rand.Read(k.bits[:]); err != nil {
		return nil, err // crypto/rand read failures are not recoverable
	}
	if err := os.WriteFile(path, k.bits[:], 0o600); err != nil {
		// The key exists in memory; a failed persist means the vault
		// works for this process but is lost on restart — that is
		// worse than refusing, so fail as UNAVAILABLE (the details
		// ride the message, errors.Is still matches ErrNoKey).
		return nil, fmt.Errorf("%w: %v", ErrNoKey, err)
	}
	return k, nil
}

// Encrypt returns nonce(96 bits) || ciphertext || tag for plaintext.
func (k *Key) Encrypt(plaintext string) ([]byte, error) {
	if len(plaintext) > MaxValueBytes {
		return nil, fmt.Errorf("secret values are capped at %d bytes (a token, not a data channel)", MaxValueBytes)
	}
	block, err := aes.NewCipher(k.bits[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, []byte(plaintext), nil), nil
}

// Decrypt inverts Encrypt.
func (k *Key) Decrypt(blob []byte) (string, error) {
	block, err := aes.NewCipher(k.bits[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(blob) < gcm.NonceSize() {
		return "", errors.New("stored secret is malformed (shorter than a nonce)")
	}
	plain, err := gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("the stored secret could not be decrypted (key mismatch or corruption)")
	}
	return string(plain), nil
}

// ---- bindings (the allowlist) ----

// The binding kinds. A binary binding's target must be the EXECUTION
// TARGET of the referencing command; a domain binding's target must be
// the network host the referencing command talks to; a service binding
// names a logical service and carries its SURFACE (targets — the hosts
// and binaries the service is reached through) — any one of them
// passing satisfies it.
const (
	KindBinary  = "binary"
	KindDomain  = "domain"
	KindService = "service"
)

// Binding is one entry's allowlist.
type Binding struct {
	Kind    string   `json:"kind"`
	Target  string   `json:"target"`
	Targets []string `json:"targets,omitempty"` // service kind only: the surface
}

func (b Binding) Validate() error {
	switch b.Kind {
	case KindBinary:
		if b.Target == "" {
			return errors.New("a binary binding needs its target (the program name)")
		}
		if !binaryRe.MatchString(b.Target) {
			return fmt.Errorf("binary binding target %q is not a program name", b.Target)
		}
	case KindDomain:
		if !domainRe.MatchString(b.Target) {
			return fmt.Errorf("domain binding target %q is not a host name", b.Target)
		}
	case KindService:
		if b.Target == "" {
			return errors.New("a service binding needs its target (the service name)")
		}
		if len(b.Targets) == 0 {
			return errors.New("a service binding needs its surface (the hosts and binaries the service is reached through)")
		}
	default:
		return fmt.Errorf("binding kind %q is not one of binary|domain|service", b.Kind)
	}
	return nil
}

var (
	// Name: env-var-safe — the entry name doubles as the process
	// environment variable the substitution expands to.
	nameRe = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	// Binary: a program name or path (POSIX or windows) — the check
	// compares BASENAMES.
	binaryRe = regexp.MustCompile(`^[\w./\\:-]+$`)
	// Domain: a dotted host name.
	domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
)

// ValidName reports whether name is a vault entry name.
func ValidName(name string) bool { return nameRe.MatchString(name) }

// Entry is a vault row WITHOUT its value (the model-facing shape —
// vault_list returns these; the value lives only in the store's
// ciphertext + the resolution path).
type Entry struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	// Bindings is the entry's ALLOWLIST (the multi-entry design, v3.1):
	// one or more targets the secret may reach. Use requires ANY ONE of
	// them to be satisfied by the command (OR semantics — a key bound to
	// the gh binary AND the api.github.com host is usable from a command
	// that satisfies either).
	Bindings []Binding `json:"bindings"`
	// Legacy (frozen since server store v7 — pre-v3.1 rows' single
	// binding, kept for the card/history JSON's lenient readers; new
	// entries carry Bindings only).
	Kind       string   `json:"kind,omitempty"`
	Target     string   `json:"target,omitempty"`
	Targets    []string `json:"targets,omitempty"`
	CreatedAt  string   `json:"created_at,omitempty"`
	UpdatedAt  string   `json:"updated_at,omitempty"`
	UsedCount  int      `json:"used_count,omitempty"`
	LastUsedAt string   `json:"last_used_at,omitempty"`
}

// BindingList returns the entry's allowlist — Bindings when set, the
// legacy single binding when not (the lenient read: pre-v3.1 card
// payloads and card rows carry the old flat shape).
func (e Entry) BindingList() []Binding {
	if len(e.Bindings) > 0 {
		return e.Bindings
	}
	if e.Kind != "" {
		return []Binding{{Kind: e.Kind, Target: e.Target, Targets: e.Targets}}
	}
	return nil
}

// Masked returns the identification prefix shown in the UI (first 4
// chars — enough to recognize a "ghp_…" token, never enough to be
// useful).
func Masked(value string) string {
	if len(value) <= 4 {
		return strings.Repeat("•", len(value))
	}
	return value[:4] + "…" + strings.Repeat("•", 8)
}

// ---- command analysis (the binding check's tokenizer) ----
//
// The check is STRING-based and DELIBERATELY PESSIMISTIC: it is an
// allowlist gate, not a shell parser. What it cannot prove (a variable
// indirection, a command substitution, an alias) is REFUSED, not
// guessed through. Operators inside QUOTES are not operators (a URL's
// "?a=1&&b=2" does not split the command) — the split is quote-aware
// for the quotes both container shells share (' and ").

type segment struct {
	start int // offset in the original command
	end   int
	text  string
}

// splitSegments splits a command line at the UNQUOTED operators both
// container shells separate commands with: ; & | ( || and && are the
// same separator for this purpose) and newlines. Subshell parens also
// split — the inside is checked as its own simple-command text.
func splitSegments(line string) []segment {
	var out []segment
	start := 0
	var inSingle, inDouble bool
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			}
		case inDouble:
			if c == '"' {
				inDouble = false
			}
		default:
			switch c {
			case '\'':
				inSingle = true
			case '"':
				inDouble = true
			case ';', '&', '|', '\n', '(', ')':
				// A `&` after a `>` or `<` is a REDIRECTION
				// (2>&1), not a separator.
				if c == '&' && i > 0 && (line[i-1] == '>' || line[i-1] == '<') {
					break
				}
				if strings.TrimSpace(line[start:i]) != "" {
					out = append(out, segment{start: start, end: i, text: line[start:i]})
				}
				start = i + 1
			}
		}
	}
	if strings.TrimSpace(line[start:]) != "" {
		out = append(out, segment{start: start, end: len(line), text: line[start:]})
	}
	return out
}

// The wrappers a model legitimately fronts the target with — the
// execution target is skipped past them (the wrapper's next
// non-assignment token is the target).
var execWrappers = map[string]bool{
	"sudo":  true,
	"env":   true,
	"nohup": true,
	"time":  true,
}

// tokens returns the segment's whitespace-split tokens (the raw text —
// quotes preserved; the target check only needs the first positions).
func (s segment) tokens() []string { return strings.Fields(s.text) }

// isEnvAssign: K=V with an env-var-safe K (a leading assignment).
func isEnvAssign(tok string) bool {
	if tok == "" || strings.HasPrefix(tok, "-") {
		return false
	}
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	return nameRe.MatchString(tok[:eq])
}

func basename(p string) string {
	if i := strings.LastIndexAny(p, "/\\"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// executionTarget returns the segment's target program: the first token
// that is not an environment assignment (K=V) and not a wrapper (past a
// wrapper, the next non-assignment token is the target). Basename only
// (/usr/bin/gh → gh; C:\git\cmd\git.exe → git.exe).
func (s segment) executionTarget() string {
	toks := s.tokens()
	for i, tok := range toks {
		if isEnvAssign(tok) {
			continue
		}
		if execWrappers[strings.ToLower(basename(tok))] {
			for _, nxt := range toks[i+1:] {
				if isEnvAssign(nxt) {
					continue
				}
				return basename(nxt)
			}
			return ""
		}
		return basename(tok)
	}
	return ""
}

func isHostChar(c byte) bool {
	return c == '.' || c == '-' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z')
}

// hostIn reports whether domain (or a subdomain of it) occurs as a host
// in text — after "://", or bare and bounded (a --host flag, an scp-
// style host arg) so "evil.github.com.attacker" does NOT match a
// binding of "github.com", and "github.com.attacker" does not either.
func hostIn(text, domain string) bool {
	domain = strings.ToLower(domain)
	text = strings.ToLower(text)
	for off := 0; ; {
		i := strings.Index(text[off:], "://")
		if i < 0 {
			break
		}
		abs := off + i
		rest := text[abs+3:]
		j := 0
		for j < len(rest) && rest[j] != '/' && rest[j] != ' ' && rest[j] != '"' && rest[j] != '\'' && rest[j] != '?' && rest[j] != '#' {
			j++
		}
		host := rest[:j]
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
		off = abs + 3
	}
	// Bare occurrences (a --host flag, an scp-style host arg): bounded
	// by non-host chars, or a dot before (a subdomain of the bound
	// host) — and NOT in a path position (a "/" before = a URL path
	// segment, where the bound name is data, not a host).
	for off := 0; ; {
		i := strings.Index(text[off:], domain)
		if i < 0 {
			return false
		}
		abs := off + i
		before := byte(' ')
		if abs > 0 {
			before = text[abs-1]
		}
		after := byte(' ')
		if abs+len(domain) < len(text) {
			after = text[abs+len(domain)]
		}
		if before == '/' {
			off = abs + 1
			continue
		}
		if !isHostChar(after) && (before == '.' || !isHostChar(before)) {
			return true
		}
		off = abs + 1
	}
}

// CheckFor verifies that the segment sc (the one carrying the
// @vault:NAME reference) satisfies the binding. entryName names the
// entry in refusals (the binding alone doesn't carry it).
func (b Binding) CheckFor(entryName string, sc segment) error {
	switch b.Kind {
	case KindBinary:
		want := strings.ToLower(strings.TrimSuffix(b.Target, ".exe"))
		got := strings.ToLower(strings.TrimSuffix(sc.executionTarget(), ".exe"))
		if got != want {
			return fmt.Errorf("entry %q is bound to the binary %q, but the command carrying the reference runs %s — a bound secret may only be used by its bound binary as the EXECUTION TARGET (not as an argument, and not behind another program)",
				entryName, b.Target, segmentTargetLabel(sc))
		}
		return nil
	case KindDomain:
		if !hostIn(sc.text, b.Target) {
			return fmt.Errorf("entry %q is bound to the host %q, but the command carrying the reference does not reach that host — a domain-bound secret may only be used by a command that talks to its bound host", entryName, b.Target)
		}
		return nil
	case KindService:
		for _, t := range b.Targets {
			tb := Binding{Kind: KindBinary, Target: t}
			if strings.Contains(t, ".") {
				tb = Binding{Kind: KindDomain, Target: t}
			}
			if err := tb.CheckFor(entryName, sc); err == nil {
				return nil
			}
		}
		return fmt.Errorf("entry %q is bound to the service %q (surface: %s), but the command carrying the reference reaches none of it",
			entryName, b.Target, strings.Join(b.Targets, ", "))
	}
	return fmt.Errorf("entry %q has an unknown binding kind %q", entryName, b.Kind)
}

func segmentTargetLabel(sc segment) string {
	if t := sc.executionTarget(); t != "" {
		return t
	}
	return "(no program — a bare expression)"
}

// ExecutionTarget returns the first segment's target program (the
// program that is neither an env assignment nor a wrapper, basename —
// /usr/bin/gh → gh): the public form of the binding check's internal
// per-segment analysis (the PTY SEAM uses it to classify a session —
// the program that owns the terminal: a shell or an application).
func ExecutionTarget(command string) string {
	segments := splitSegments(command)
	if len(segments) == 0 {
		return ""
	}
	return segments[0].executionTarget()
}

// requirement is a binding's COMPACT description of what it requires
// (the multi-binding refusal names every binding's requirement without
// repeating the full rule text per binding).
func (b Binding) requirement() string {
	switch b.Kind {
	case KindBinary:
		return "binary " + b.Target + " (must be the execution target)"
	case KindDomain:
		return "host " + b.Target + " (must be reached)"
	case KindService:
		return "service " + b.Target + " (surface: " + strings.Join(b.Targets, ", ") + ")"
	}
	return b.Kind + " " + b.Target
}

// AnyFor enforces the entry's allowlist against the one segment sc
// (the segment carrying the reference): SATISFIED when ANY ONE of the
// entry's bindings passes (the multi-entry allowlist — OR semantics,
// the v3.1 design: a key may list several targets, and use requires
// only one of them). All bindings failing → an error naming the entry
// and each binding's requirement (never a value).
func AnyFor(name string, bindings []Binding, sc segment) error {
	if len(bindings) == 0 {
		return fmt.Errorf("vault entry %q has no allowlist binding — refusing a substitution the harness cannot verify against its binding", name)
	}
	if len(bindings) == 1 {
		return bindings[0].CheckFor(name, sc) // the common path: the full rule text
	}
	var reqs []string
	for _, b := range bindings {
		if b.CheckFor(name, sc) == nil {
			return nil
		}
		reqs = append(reqs, b.requirement())
	}
	return fmt.Errorf("none of vault entry %q's %d allowlist bindings are satisfied (%s) — a bound secret may only be used where at least one of them is",
		name, len(bindings), strings.Join(reqs, " · "))
}

// AnyForCommand is the allowlist check against a WHOLE command, for the
// case where the reference is NOT in the text (the PTY SEAM's input
// path — the CREDENTIAL VAULT — PTY SEAM design): the binding must be
// satisfied by the context that owns the data (the session's launch
// command), any binding satisfied by ANY segment passing.
func AnyForCommand(name string, bindings []Binding, command string) error {
	segments := splitSegments(command)
	for _, b := range bindings {
		for _, sc := range segments {
			if b.CheckFor(name, sc) == nil {
				return nil
			}
		}
	}
	if len(bindings) == 0 {
		return fmt.Errorf("vault entry %q has no allowlist binding — refusing a substitution the harness cannot verify against its binding", name)
	}
	var reqs []string
	for _, b := range bindings {
		reqs = append(reqs, b.requirement())
	}
	return fmt.Errorf("the session (launched with a command that satisfies none of vault entry %q's %d allowlist bindings: %s) may not receive that secret on its input — a bound secret may only reach the program it is bound to",
		name, len(bindings), strings.Join(reqs, " · "))
}

// ---- substitution (the harness's read path) ----

// refRe matches @vault:NAME — NAME is a full env-var-safe name, so the
// match is unambiguous (a ref ends where the name does). RefToken is the
// single source of the reference syntax (the harness's substitution
// seam and the tool descriptions use it too).
var refRe = regexp.MustCompile(RefToken + `([A-Z_][A-Z0-9_]*)`)

// RefToken is the reference prefix in command text (@vault:NAME — the
// harness-driven substitution's input, the CREDENTIAL VAULT design).
const RefToken = "@vault:"

// ---- redaction (the harness's result guard) ----

// RedactMinValueLen: values shorter than this are NOT redacted — a
// short value ("1234", "abc") would match ordinary text everywhere
// (a false positive is a lie about what was redacted, and it destroys
// output the model needs). A credential shorter than 8 chars is a
// credential the user chose to be weak; the vault stores it, the
// substitution injects it, and the redaction guard simply cannot
// identify it in output reliably.
const RedactMinValueLen = 8

// RedactPair is one entry's public name + its value (the redaction
// scan's input — the value rides in memory only, never rendered).
type RedactPair struct {
	Name  string
	Value string
}

// RedactText replaces every occurrence of a known value in text with
// the entry's key-name marker "[REDACTED:NAME]" (the design log's
// CREDENTIAL VAULT: the model knows the NAMES from vault_list, it
// must not see the VALUES — a redaction that names the entry is
// actionable, a bare [redacted] is not). The scan is exact-substring
// and case-sensitive (a token is not a word — no tokenization).
// Longest values are replaced first (a shorter value that is a
// substring of a longer one must not claim the match). changed is
// true when anything was replaced.
func RedactText(text string, pairs []RedactPair) (string, bool) {
	if text == "" || len(pairs) == 0 {
		return text, false
	}
	sorted := make([]RedactPair, len(pairs))
	copy(sorted, pairs)
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i].Value) > len(sorted[j].Value) })
	changed := false
	for _, p := range sorted {
		if len(p.Value) < RedactMinValueLen {
			continue
		}
		if strings.Contains(text, p.Value) {
			text = strings.ReplaceAll(text, p.Value, "[REDACTED:"+p.Name+"]")
			changed = true
		}
	}
	return text, changed
}

// safeTokenRe matches a value the shell passes through as a single bare
// word without quoting: alnum runs plus the characters a secret is
// commonly made of. Anything else (whitespace, a shell metacharacter, an
// empty value) must be quoted when substituted into an UNQUOTED
// position — otherwise the value's own characters would re-parse the
// command (a secret with a space splits the command in two).
var safeTokenRe = regexp.MustCompile(`^[A-Za-z0-9_./:@-]+$`)

// quoteStateAt reports the quoting context at offset i — the same state
// machine as splitSegments (' and " are the only quotes; an operator
// inside quotes is not an operator).
func quoteStateAt(line string, i int) (inSingle, inDouble bool) {
	for j := 0; j < i && j < len(line); j++ {
		switch {
		case inSingle:
			if line[j] == '\'' {
				inSingle = false
			}
		case inDouble:
			if line[j] == '"' {
				inDouble = false
			}
		default:
			switch line[j] {
			case '\'':
				inSingle = true
			case '"':
				inDouble = true
			}
		}
	}
	return inSingle, inDouble
}

// Substitute scans command for @vault:NAME references and substitutes
// each RESOLVED one with the secret's LITERAL VALUE, in place — the
// harness-driven substitution (the CREDENTIAL VAULT design): the command
// runs as if the value had been typed there, and the secret reaches an
// environment variable only if the command ITSELF assigns one (FOO=
// @vault:NAME cmd — the shell does that, not the harness).
//
// Quoting: a reference inside quotes is substituted verbatim (the model
// chose that context; the value is taken as-is). An UNQUOTED reference
// whose value is not a safe bare token is substituted quoted ('value'
// on POSIX, "value" on cmd.exe) so the value's own characters cannot
// re-parse the command.
//
// resolve returns the entry + value for a name (ok=false leaves the text
// as-is: an unknown name is the model's own literal, not a reference the
// harness claims). Each resolved entry's binding is enforced against the
// SEGMENT that carries the reference BEFORE any substitution happens. It
// returns the substituted command + the resolved names (the audit line —
// the values never render anywhere). Any binding refusal is an error
// naming the entry and the rule — never the value.
func Substitute(command string, resolve func(name string) (Entry, string, bool), posix bool) (string, []string, error) {
	refs := refRe.FindAllStringSubmatchIndex(command, -1)
	if len(refs) == 0 {
		return command, nil, nil
	}
	segments := splitSegments(command)
	// segmentFor: the segment containing offset i. PESSIMISM: a
	// reference outside every segment (an unbalanced-quote edge) is
	// refused, not guessed.
	segmentFor := func(i int) (segment, bool) {
		for _, s := range segments {
			if i >= s.start && i < s.end {
				return s, true
			}
		}
		return segment{}, false
	}

	type edit struct {
		start, end int
		to         string
	}
	var edits []edit
	var used []string
	for _, ref := range refs {
		name := command[ref[2]:ref[3]]
		entry, value, ok := resolve(name)
		if !ok {
			continue // not a vault reference as far as the harness knows
		}
		sc, found := segmentFor(ref[0])
		if !found {
			return command, nil, fmt.Errorf("could not locate the command carrying the %q reference — refusing a substitution the harness cannot verify against its binding", name)
		}
		binding := entry.BindingList()
		if err := AnyFor(name, binding, sc); err != nil {
			return command, nil, fmt.Errorf("vault substitution refused: %v", err)
		}
		to := value
		inSingle, inDouble := quoteStateAt(command, ref[0])
		if !inSingle && !inDouble && !safeTokenRe.MatchString(value) {
			if posix {
				to = "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
			} else {
				to = `"` + value + `"`
			}
		}
		edits = append(edits, edit{start: ref[0], end: ref[1], to: to})
		used = append(used, name)
	}
	if len(edits) == 0 {
		return command, nil, nil
	}
	// Apply left-to-right (the edits are disjoint, in offset order).
	var b strings.Builder
	pos := 0
	for _, e := range edits {
		b.WriteString(command[pos:e.start])
		b.WriteString(e.to)
		pos = e.end
	}
	b.WriteString(command[pos:])
	return b.String(), used, nil
}

// SubstituteData is the PTY SEAM's input path (the CREDENTIAL VAULT —
// PTY SEAM design): it substitutes the references in text — the pty's
// INPUT, the bytes that go to the session's stdin (a prompt answer, not
// a command line) — and enforces each entry's allowlist against
// checkText, the session's LAUNCH COMMAND: the program that owns the
// terminal is what the binding must cover (the check runs where the
// reference is NOT, unlike Substitute, which checks the segment the
// reference sits in).
//
// Unlike Substitute there is NO quoting logic: the text is data the
// program reads, not command text the shell parses — the value is
// inserted RAW (a secret containing a space is a space to the program;
// quoting it would type literal quote characters into the prompt).
// Refusal = an error — the caller sends the input NOTHING (the
// reference stays literal in the result). No refs = text unchanged
// (the common path — plain keystrokes never touch the vault).
func SubstituteData(text, checkText string, resolve func(name string) (Entry, string, bool)) (string, []string, error) {
	if !strings.Contains(text, RefToken) {
		return text, nil, nil
	}
	var used []string
	var refusal error
	out := refRe.ReplaceAllStringFunc(text, func(ref string) string {
		name := ref[len(RefToken):]
		entry, value, ok := resolve(name)
		if !ok {
			return ref // unresolved: literal passthrough (the exec rule)
		}
		if err := AnyForCommand(name, entry.BindingList(), checkText); err != nil {
			if refusal == nil {
				refusal = err
			}
			return ref
		}
		used = append(used, name)
		return value
	})
	if refusal != nil {
		return text, nil, fmt.Errorf("vault substitution refused: %v", refusal)
	}
	return out, used, nil
}
