// Package serverlog owns the server's persistent log files: one file per
// process start, named with the UTC startup timestamp, under
// <dataDir>/logs. Open tees the standard logger to the new file AND
// stderr (the console stream keeps working exactly as before), and
// prunes older files, keeping the newest retentionCount. The admin log
// viewer reads through this package, so the file naming, the retention
// rule, and the line categorization live in one place.
//
// Log lines carry no category of their own (the codebase logs through
// the standard logger with free-form messages), so CategoryForLine
// derives a category from the line's shape at read time — the viewer
// filters on it. Structured performance lines (see Perf) are
// categorized "perf" and carry stable key=value fields for analytics.
package serverlog

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// retentionCount is how many startup log files survive a new start.
// Startup rotation: each process start opens a fresh timestamped file
// and drops the oldest beyond this count.
const retentionCount = 10

// maxTailBytes bounds how much of a log file Tail reads (the last
// maxTailBytes), so a long-lived file cannot blow up a viewer request.
const maxTailBytes = 4 << 20

// Handle is one open startup log file.
type Handle struct {
	Path    string
	Started time.Time
	file    *os.File
}

var (
	regMu   sync.Mutex
	current *Handle
	logsDir string
)

// Open creates <dataDir>/logs/bevin-<UTC startup timestamp>.log, tees
// the standard logger to it and stderr, prunes older files, and
// registers the handle as current. If the file cannot be opened it
// returns the error and leaves logging on stderr only — a log-file
// failure must never stop the server from starting.
func Open(dataDir string) (*Handle, error) {
	dir := filepath.Join(dataDir, "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	started := time.Now().UTC()
	name := "bevin-" + started.Format("20060102-150405Z") + ".log"
	for i := 1; ; i++ {
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			h := &Handle{Path: path, Started: started, file: f}
			// Prune before announcing: the new file is the newest by
			// name, so it always survives its own prune pass.
			prune(dir)
			log.SetFlags(log.LstdFlags | log.Lmicroseconds)
			log.SetOutput(io.MultiWriter(os.Stderr, f))
			regMu.Lock()
			current = h
			logsDir = dir
			regMu.Unlock()
			log.Printf("bevin: server log started %s (retention: newest %d startup files; console output unchanged)", path, retentionCount)
			return h, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		// Two starts in the same second: suffix until a free name.
		name = "bevin-" + started.Format("20060102-150405Z") + "-" + strconv.Itoa(i) + ".log"
	}
}

// Close restores stderr-only logging and deregisters the handle when it
// is still current. Safe to call once; a second call is a no-op.
func (h *Handle) Close() error {
	if h == nil || h.file == nil {
		return nil
	}
	err := h.file.Close()
	h.file = nil
	regMu.Lock()
	if current == h {
		current = nil
	}
	regMu.Unlock()
	log.SetOutput(os.Stderr)
	return err
}

// Current returns the open startup log, if any (nil when the server
// was built by hand, e.g. in tests, without Open).
func Current() *Handle {
	regMu.Lock()
	defer regMu.Unlock()
	return current
}

// Entry is one retained log file, newest first.
type Entry struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

// List returns the retained log files, newest first. Empty when no log
// directory has been opened yet.
func List() []Entry {
	regMu.Lock()
	dir := logsDir
	regMu.Unlock()
	if dir == "" {
		return nil
	}
	names, err := logFileNames(dir)
	if err != nil {
		return nil
	}
	out := make([]Entry, 0, len(names))
	for _, name := range names {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		out = append(out, Entry{Name: name, Size: fi.Size(), ModTime: fi.ModTime()})
	}
	return out
}

// Line is one log line with its derived category and parsed timestamp
// (zero when the line does not start with the standard logger's
// date/time prefix).
type Line struct {
	TS       time.Time `json:"ts"`
	Category string    `json:"category"`
	Text     string    `json:"line"`
}

// Tail returns the last n lines of the named log file as categorized
// entries. The name must be a bare bevin-*.log file name inside the
// log directory — anything else (paths, traversal, other files) is an
// error, never a read. n is clamped to 1..2000 (0 = 200).
func Tail(name string, n int) ([]Line, error) {
	if !validLogName(name) {
		return nil, fmt.Errorf("invalid log file name %q", name)
	}
	regMu.Lock()
	dir := logsDir
	regMu.Unlock()
	if dir == "" {
		return nil, fmt.Errorf("no server log directory is open")
	}
	if n <= 0 {
		n = 200
	}
	if n > 2000 {
		n = 2000
	}
	path := filepath.Join(dir, name)
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var data []byte
	if fi.Size() > maxTailBytes {
		// Read only the tail window; a partial first line is dropped
		// by the split below (it is the line straddling the window).
		if _, err := f.Seek(-maxTailBytes, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	data, err = io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	raw := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	// Drop the trailing empty fragment of a final newline.
	for len(raw) > 0 && raw[len(raw)-1] == "" {
		raw = raw[:len(raw)-1]
	}
	if len(raw) > n {
		raw = raw[len(raw)-n:]
	}
	out := make([]Line, 0, len(raw))
	for _, text := range raw {
		ts, msg := splitLogPrefix(text)
		out = append(out, Line{TS: ts, Category: CategoryForLine(msg), Text: text})
	}
	return out, nil
}

// validLogName accepts only a bare "bevin-*.log" file name.
func validLogName(name string) bool {
	if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
		return false
	}
	return strings.HasPrefix(name, "bevin-") && strings.HasSuffix(name, ".log")
}

func logFileNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && validLogName(e.Name()) {
			names = append(names, e.Name())
		}
	}
	// Timestamped names sort chronologically; newest first.
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	return names, nil
}

// prune deletes all but the newest retentionCount log files in dir.
func prune(dir string) {
	names, err := logFileNames(dir)
	if err != nil {
		return
	}
	if len(names) > retentionCount {
		for _, name := range names[retentionCount:] {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// splitLogPrefix parses the standard logger's "2006/01/02 15:04:05.000"
// prefix (LstdFlags|Lmicroseconds). Returns the zero time and the whole
// line when the prefix does not parse.
func splitLogPrefix(line string) (time.Time, string) {
	// "2027/01/01 18:17:20.123456 message" (with microseconds) or
	// "2027/01/01 18:17:20 message" (plain LstdFlags, e.g. lines
	// written before Open set the flags).
	if len(line) >= 27 {
		if ts, err := time.Parse("2006/01/02 15:04:05.000000", line[:26]); err == nil {
			return ts, strings.TrimPrefix(line[27:], " ")
		}
	}
	if len(line) >= 20 {
		if ts, err := time.Parse("2006/01/02 15:04:05", line[:19]); err == nil {
			return ts, strings.TrimPrefix(line[20:], " ")
		}
	}
	return time.Time{}, line
}

// CategoryForLine classifies a log message (the part after the
// timestamp prefix) for the admin viewer's filter. Structured perf
// lines are "perf"; error-looking lines are "error"; the rest fall
// back to the message's own prefix. The order matters: perf first
// (a perf line with status=error stays filterable as perf), error
// next (a health or turn error reads as an error, not its subsystem).
func CategoryForLine(msg string) string {
	lower := strings.ToLower(msg)
	if strings.HasPrefix(msg, "perf ") {
		return "perf"
	}
	if strings.Contains(lower, "error") || strings.Contains(lower, "failed") || strings.Contains(lower, "panic") {
		return "error"
	}
	switch {
	case strings.Contains(msg, "bevin: turn") || strings.Contains(msg, "turn ") || strings.Contains(msg, "failover"):
		return "turn"
	case strings.HasPrefix(msg, "health:"):
		return "health"
	case strings.Contains(msg, "queue"):
		return "queue"
	case strings.HasPrefix(msg, "login:") || strings.Contains(msg, "oauth:"):
		return "auth"
	case strings.Contains(msg, "admin"):
		return "admin"
	case strings.HasPrefix(msg, "node:"):
		return "node"
	case strings.Contains(msg, "compact"):
		return "compact"
	case strings.Contains(msg, "seed pass"):
		return "seed"
	case strings.HasPrefix(msg, "bevin:") || strings.HasPrefix(msg, "config:"):
		return "server"
	default:
		return "other"
	}
}

// Perf writes one structured performance line through the standard
// logger: `perf event=<event> key=value ...`. Durations are passed as
// integer milliseconds by the callers (stable, sortable, unit-explicit);
// string values containing a space, '=' or '"' are quoted. The field
// order is the caller's order — keep it stable per event so the log
// reads as a schema, not a bag. Perf lines go to the same file (and
// stderr) as every other log line; the viewer categorizes them "perf".
func Perf(event string, kv ...any) {
	if len(kv)%2 != 0 {
		return // malformed call: drop rather than emit a half-schema line
	}
	var b strings.Builder
	b.WriteString("perf event=")
	b.WriteString(quoteValue(event))
	for i := 0; i < len(kv); i += 2 {
		key, ok := kv[i].(string)
		if !ok {
			return
		}
		b.WriteByte(' ')
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(quoteValue(kv[i+1]))
	}
	log.Print(b.String())
}

func quoteValue(v any) string {
	switch t := v.(type) {
	case string:
		if t == "" || strings.ContainsAny(t, " =\t\"") {
			return strconv.Quote(t)
		}
		return t
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case bool:
		return strconv.FormatBool(t)
	case time.Duration:
		return strconv.FormatInt(t.Milliseconds(), 10)
	default:
		s := fmt.Sprintf("%v", v)
		if strings.ContainsAny(s, " =\t\"") {
			return strconv.Quote(s)
		}
		return s
	}
}
