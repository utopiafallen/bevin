package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"

	"github.com/utopiafallen/bevin/internal/store"
)

// The hook runner (design log: CRON — the hook language: Starlark).
//
// A job's hook is a Starlark script — a strict subset of Python 3 — that
// defines main(state) and returns a dict:
//
//	{"fire": bool, "reason": str, "context": <value>}
//
// Why Starlark (over Rust/WASM, CEL/expr, Lua): it is maximally LLM-fluent
// (a Python dialect — the agent may read AND author hooks), it runs in a
// pure-Go interpreter (no standard runtime, no cgo, cross-compiles), and it
// is sandboxed BY CONSTRUCTION: the language has no I/O, no os, no
// subprocess, no threads, no reflection, no importable stdlib. The only
// callables are pure value builtins and the host-provided `bevin` module
// below — "the script can only call functions the runtime provides" is the
// default, not a filter to maintain. It is deterministic by design (no
// random, no clock, no concurrency unless the host provides them).
//
// The safety invariant: the hook OBSERVES AND DECIDES; it never acts. The
// only effect of returning fire=True is that the job's DECLARED action
// runs through the existing dispatch (task → the task system, notify →
// web push, log → a file). Nothing in the `bevin` module can spawn,
// execute, write, or mutate.

// hookResult is a hook's return value, decoded to Go types (context is
// ready for JSON — the audit row and the action's context binding).
type hookResult struct {
	Fire    bool
	Reason  string
	Context map[string]any
}

// hookEnv is the capability surface a hook can call (READ-ONLY — see the
// package doc). The Agent implements it per user (bound to their store +
// the data dir); tests use a stub.
type hookEnv interface {
	// now() — unix seconds; the ONLY time source a hook sees.
	Now() int64
	// Store reads (the user's own store).
	MaxMemoryID() (int64, error)
	CurationWatermark(title string) (int64, error)
	CurationActive(title string) (bool, error)
	TaskCount(state string) (int, error)
	// LastReviewTS — the security-review hook's gate: the newest
	// role=security_review report row as unix seconds (0 = no review
	// yet — due).
	LastReviewTS() (int64, error)
	// EgressSince — the security-review hook's audit material: the
	// egress trail at/after sinceUnix (0 = all), oldest first,
	// capped — JSON-shaped dicts {ts (RFC3339), lane, kind, host,
	// detail}; an empty list (not None) when there is nothing.
	EgressSince(sinceUnix, limit int64) ([]map[string]any, error)
	// MaxSkillUpdatedAt — the newest user-skill updated_at as unix
	// seconds (global rows + every workspace's .SKILLS files; the
	// harness tier is release-atomic, excluded — the skill-curation
	// hook's change trigger).
	MaxSkillUpdatedAt() (int64, error)
	// SkillCurationState — the skill-curation hook's state bundle:
	// {diff (null when no tool-surface change is pending), unused (the
	// heuristic's key list, all three tiers), tools (the current
	// harness tool names)}.
	SkillCurationState() (map[string]any, error)
	// MaxDocMtime — the newest mtime across the user's AGENT-created
	// docs as unix seconds (the doc-curation pass's mem_end anchor,
	// the same watermark shape as MaxSkillUpdatedAt). 0 = no agent doc.
	MaxDocMtime() (int64, error)
	// DocCurationWorkSet — the doc-curation hook's working set: the
	// agent-created docs past BOTH windows (mtime older than
	// graceDays; never curated or last_curated_at older than
	// recurateDays), newest first, capped. JSON-shaped dicts
	// {id, workspace_id, workspace_title, path, mtime (unix; 0 =
	// unstamped), last_curated_at (unix; 0 = never)}; an empty list
	// (not None) when nothing is due.
	DocCurationWorkSet(graceDays, recurateDays, limit int) ([]map[string]any, error)
	// Model pool load: busy slots + queued jobs for the model (0 = no pool
	// seen yet).
	ModelQueueLen(model string) int
	// Bounded external reads.
	HTTPGet(url string) (status int, body string, err error)
	HTTPJSON(url string) (any, error)
	// Bounded fs reads (within the data dir).
	FileRead(path string) (string, error)
	FileMtime(path string) (int64, error)
	DirList(path, pattern string) ([]string, error)
	// Filesystem headroom for the data dir's volume (0 = unknown).
	DiskFreePct() int
}

// int64Val / strVal: one-line Starlark value constructors shared by the
// capability builtins and the context converters.
func int64Val(n int64) starlark.Value { return starlark.MakeInt64(n) }
func strVal(s string) starlark.Value  { return starlark.String(s) }

// bevinModule builds the `bevin` Starlark module for an env: every
// capability as a dot-accessible function. Argument checking is per
// builtin (arity + types); every failure is an error the hook runner
// reports (a capability error = a hook error = the tick is an error row).
func bevinModule(env hookEnv) starlark.Value {
	// oneArg / zeroArg keep the arity boilerplate out of every builtin.
	// (Current starlark-go Builtin signature: the thread rides along for
	// interrupt awareness; args/kwargs are Tuples.)
	type builtinFn func(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error)
	zeroArg := func(name string, f func() (starlark.Value, error)) builtinFn {
		return func(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if len(args) != 0 || len(kwargs) != 0 {
				return nil, fmt.Errorf("%s takes no arguments", name)
			}
			return f()
		}
	}
	oneStr := func(name, arg string, f func(string) (starlark.Value, error)) builtinFn {
		return func(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if len(args) != 1 || len(kwargs) != 0 {
				return nil, fmt.Errorf("%s takes exactly one argument (%s)", name, arg)
			}
			s, ok := args[0].(starlark.String)
			if !ok {
				return nil, fmt.Errorf("%s: %s must be a string", name, arg)
			}
			return f(string(s))
		}
	}

	methods := map[string]starlark.Value{
		"now": starlark.NewBuiltin("bevin.now", zeroArg("bevin.now", func() (starlark.Value, error) {
			return int64Val(env.Now()), nil
		})),
		"max_memory_id": starlark.NewBuiltin("bevin.max_memory_id", zeroArg("bevin.max_memory_id", func() (starlark.Value, error) {
			n, err := env.MaxMemoryID()
			if err != nil {
				return nil, err
			}
			return int64Val(n), nil
		})),
		"max_skill_updated": starlark.NewBuiltin("bevin.max_skill_updated", zeroArg("bevin.max_skill_updated", func() (starlark.Value, error) {
			n, err := env.MaxSkillUpdatedAt()
			if err != nil {
				return nil, err
			}
			return int64Val(n), nil
		})),
		"max_doc_mtime": starlark.NewBuiltin("bevin.max_doc_mtime", zeroArg("bevin.max_doc_mtime", func() (starlark.Value, error) {
			n, err := env.MaxDocMtime()
			if err != nil {
				return nil, err
			}
			return int64Val(n), nil
		})),
		"doc_work_set": starlark.NewBuiltin("bevin.doc_work_set", func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			_ = thread
			_ = b
			if len(args) != 3 || len(kwargs) != 0 {
				return nil, errors.New("bevin.doc_work_set takes exactly three arguments (modified_older_than_days, curated_older_than_days, limit)")
			}
			vals := make([]int, 3)
			for i, a := range args {
				n, ok := a.(starlark.Int)
				if !ok {
					return nil, fmt.Errorf("bevin.doc_work_set: argument %d must be an int", i+1)
				}
				v, ok := n.Int64()
				if !ok || v <= 0 {
					return nil, fmt.Errorf("bevin.doc_work_set: argument %d must be a positive int", i+1)
				}
				vals[i] = int(v)
			}
			out, err := env.DocCurationWorkSet(vals[0], vals[1], vals[2])
			if err != nil {
				return nil, err
			}
			return goToStarlark(out)
		}),
		"skill_curation_state": starlark.NewBuiltin("bevin.skill_curation_state", zeroArg("bevin.skill_curation_state", func() (starlark.Value, error) {
			m, err := env.SkillCurationState()
			if err != nil {
				return nil, err
			}
			return goToStarlark(m)
		})),
		"curation_watermark": starlark.NewBuiltin("bevin.curation_watermark", oneStr("bevin.curation_watermark", "title", func(title string) (starlark.Value, error) {
			n, err := env.CurationWatermark(title)
			if err != nil {
				return nil, err
			}
			return int64Val(n), nil
		})),
		"curation_active": starlark.NewBuiltin("bevin.curation_active", oneStr("bevin.curation_active", "title", func(title string) (starlark.Value, error) {
			b, err := env.CurationActive(title)
			if err != nil {
				return nil, err
			}
			return starlark.Bool(b), nil
		})),
		"task_count": starlark.NewBuiltin("bevin.task_count", oneStr("bevin.task_count", "state", func(state string) (starlark.Value, error) {
			n, err := env.TaskCount(state)
			if err != nil {
				return nil, err
			}
			return int64Val(int64(n)), nil
		})),
		"last_review_ts": starlark.NewBuiltin("bevin.last_review_ts", zeroArg("bevin.last_review_ts", func() (starlark.Value, error) {
			n, err := env.LastReviewTS()
			if err != nil {
				return nil, err
			}
			return int64Val(n), nil
		})),
		"egress_since": starlark.NewBuiltin("bevin.egress_since", func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if len(args) != 2 || len(kwargs) != 0 {
				return nil, errors.New("bevin.egress_since takes exactly two arguments (since_unix, limit)")
			}
			var since, limit int64
			for i, a := range args {
				n, ok := a.(starlark.Int)
				if !ok {
					return nil, fmt.Errorf("bevin.egress_since: argument %d must be an int", i+1)
				}
				v, ok := n.Int64()
				if !ok || v < 0 {
					return nil, fmt.Errorf("bevin.egress_since: argument %d must be a non-negative int", i+1)
				}
				if i == 0 {
					since = v
				} else {
					limit = v
				}
			}
			rows, err := env.EgressSince(since, limit)
			if err != nil {
				return nil, err
			}
			return goToStarlark(rows)
		}),
		"model_queue_len": starlark.NewBuiltin("bevin.model_queue_len", oneStr("bevin.model_queue_len", "model", func(model string) (starlark.Value, error) {
			return int64Val(int64(env.ModelQueueLen(model))), nil
		})),
		"http_get": starlark.NewBuiltin("bevin.http_get", oneStr("bevin.http_get", "url", func(url string) (starlark.Value, error) {
			status, body, err := env.HTTPGet(url)
			if err != nil {
				return nil, err
			}
			return &starlarkstruct.Module{Name: "response", Members: starlark.StringDict{
				"status": int64Val(int64(status)),
				"body":   strVal(body),
			}}, nil
		})),
		"http_json": starlark.NewBuiltin("bevin.http_json", oneStr("bevin.http_json", "url", func(url string) (starlark.Value, error) {
			v, err := env.HTTPJSON(url)
			if err != nil {
				return nil, err
			}
			return goToStarlark(v)
		})),
		"file_read": starlark.NewBuiltin("bevin.file_read", oneStr("bevin.file_read", "path", func(path string) (starlark.Value, error) {
			b, err := env.FileRead(path)
			if err != nil {
				return nil, err
			}
			return strVal(b), nil
		})),
		"file_mtime": starlark.NewBuiltin("bevin.file_mtime", oneStr("bevin.file_mtime", "path", func(path string) (starlark.Value, error) {
			n, err := env.FileMtime(path)
			if err != nil {
				return nil, err
			}
			return int64Val(n), nil
		})),
		"dir_list": starlark.NewBuiltin("bevin.dir_list", func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			_ = thread
			_ = b
			if len(args) != 2 || len(kwargs) != 0 {
				return nil, errors.New("bevin.dir_list takes exactly two arguments (path, pattern)")
			}
			p, ok1 := args[0].(starlark.String)
			g, ok2 := args[1].(starlark.String)
			if !ok1 || !ok2 {
				return nil, errors.New("bevin.dir_list: path and pattern must be strings")
			}
			names, err := env.DirList(string(p), string(g))
			if err != nil {
				return nil, err
			}
			elems := make([]starlark.Value, 0, len(names))
			for _, n := range names {
				elems = append(elems, strVal(n))
			}
			return starlark.NewList(elems), nil
		}),
		"disk_free_pct": starlark.NewBuiltin("bevin.disk_free_pct", zeroArg("bevin.disk_free_pct", func() (starlark.Value, error) {
			return int64Val(int64(env.DiskFreePct())), nil
		})),
	}
	return &starlarkstruct.Module{Name: "bevin", Members: starlark.StringDict(methods)}
}

// goToStarlark converts a JSON-shaped Go value (from an HTTP JSON parse or
// a context binding) to a Starlark value: map/slice/string/float/bool/nil.
func goToStarlark(v any) (starlark.Value, error) {
	switch v := v.(type) {
	case nil:
		return starlark.None, nil
	case bool:
		return starlark.Bool(v), nil
	case int:
		return int64Val(int64(v)), nil
	case int64:
		return int64Val(v), nil
	case float64:
		return starlark.Float(v), nil
	case string:
		return starlark.String(v), nil
	case []any:
		elems := make([]starlark.Value, 0, len(v))
		for _, e := range v {
			sv, err := goToStarlark(e)
			if err != nil {
				return nil, err
			}
			elems = append(elems, sv)
		}
		return starlark.NewList(elems), nil
	case []string:
		elems := make([]starlark.Value, 0, len(v))
		for _, e := range v {
			elems = append(elems, strVal(e))
		}
		return starlark.NewList(elems), nil
	case []map[string]any:
		elems := make([]starlark.Value, 0, len(v))
		for _, e := range v {
			sv, err := goToStarlark(e)
			if err != nil {
				return nil, err
			}
			elems = append(elems, sv)
		}
		return starlark.NewList(elems), nil
	case map[string]any:
		d := starlark.NewDict(len(v))
		for k, e := range v {
			sv, err := goToStarlark(e)
			if err != nil {
				return nil, err
			}
			if err := d.SetKey(starlark.String(k), sv); err != nil {
				return nil, err
			}
		}
		return d, nil
	default:
		return nil, fmt.Errorf("cannot convert %T to a Starlark value", v)
	}
}

// starlarkToGo converts a hook's context value to Go types (JSON-ready).
// The hook's context is what rides to the task prompt and the audit row,
// so only JSON-shaped types are allowed — a stray builtin or module in a
// context is an error, not a silent "null".
func starlarkToGo(v starlark.Value) (any, error) {
	switch v := v.(type) {
	case starlark.NoneType:
		return nil, nil
	case starlark.Bool:
		return bool(v), nil
	case starlark.Int:
		n, ok := v.Int64()
		if !ok {
			return nil, fmt.Errorf("context int out of range: %s", v)
		}
		return n, nil
	case starlark.Float:
		return float64(v), nil
	case starlark.String:
		return string(v), nil
	case *starlark.Dict:
		out := make(map[string]any, v.Len())
		for _, kv := range v.Items() {
			key, ok := kv[0].(starlark.String)
			if !ok {
				return nil, fmt.Errorf("context dict keys must be strings (got %s)", kv[0].Type())
			}
			ev, err := starlarkToGo(kv[1])
			if err != nil {
				return nil, err
			}
			out[string(key)] = ev
		}
		return out, nil
	case *starlark.List:
		out := make([]any, v.Len())
		for i := 0; i < v.Len(); i++ {
			ev, err := starlarkToGo(v.Index(i))
			if err != nil {
				return nil, err
			}
			out[i] = ev
		}
		return out, nil
	default:
		return nil, fmt.Errorf("context value of unsupported type %s", v.Type())
	}
}

// errHookTimeout is the sentinel for a hook that hit its wall-clock
// timeout (the job's period — design log: a hook longer than the period
// would delay the next instance, so it is skipped rather than allowed).
var errHookTimeout = errors.New("hook timed out")

// hookFailure is a hook error tagged with the PHASE that failed, so the
// creation gate (CreateJob) can tell the two classes apart: a COMPILE
// failure (the file's top level — a syntax error, an undefined name) is
// a hook that will never run, so the gate refuses to arm it; a RUN
// failure (main's body — a capability hiccup, a bad data shape, a
// timeout) is armed WITH A WARNING instead (it may self-heal, and the
// tick's audit row shows it). The pinned starlark-go exposes no
// separate compile API (the one part that churns), so the phase is the
// ExecFile step (compile) vs the main call (run).
type hookFailure struct {
	phase string // "compile" | "run"
	err   error
}

func (f *hookFailure) Error() string   { return f.phase + " failure: " + f.err.Error() }
func (f *hookFailure) Unwrap() error   { return f.err }
func (f *hookFailure) IsCompile() bool { return f.phase == "compile" }

// evalHook runs a hook source with two bounds: a step budget (starlark-go's
// built-in metering — a busy loop dies in a fraction of a second) and the
// wall-clock timeout (the job's period — the design log's auto-scale rule).
// The script runs on its own goroutine with its own Starlark thread; on
// timeout the thread is CANCELED (starlark-go's Cancel is safe from any
// goroutine; a hook blocked in a host builtin is bounded by that
// builtin's own deadline, e.g. the http timeout). state is the job's
// clock state (job_id, last_fired_at, last_run_at, last_status).
//
// The source is parsed per evaluation: hooks are small and ticks are
// rare, so a compile cache is not worth the extra API surface (the
// compiled-program API is the one part of starlark-go that churns).
func evalHook(source string, env hookEnv, state map[string]any, timeout time.Duration) (*hookResult, error) {
	thread := &starlark.Thread{Name: "cron-hook"}
	thread.SetMaxExecutionSteps(hookMaxSteps)
	type outcome struct {
		v     starlark.Value
		phase string // the phase that failed ("compile" | "run"; "" = none)
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		var o outcome
		stateVal, err := goToStarlark(state)
		if err != nil {
			o.phase, o.err = "run", err
			done <- o
			return
		}
		globals, err := starlark.ExecFile(thread, "hook.star", source, starlark.StringDict{
			"bevin": bevinModule(env),
		})
		if err != nil {
			// The top-level phase: a syntax error or a top-level
			// resolution failure — the hook will never run (the gate's
			// refuse class).
			o.phase, o.err = "compile", err
		} else {
			main, ok := globals["main"]
			if !ok {
				o.phase, o.err = "compile", errors.New("hook must define main(state)")
			} else if fn, ok := main.(*starlark.Function); !ok {
				o.phase, o.err = "compile", errors.New("hook main must be a function")
			} else {
				o.phase = "run"
				o.v, o.err = starlark.Call(thread, fn, starlark.Tuple{stateVal}, nil)
			}
		}
		done <- o
	}()

	var o outcome
	select {
	case o = <-done:
	case <-time.After(timeout):
		thread.Cancel(fmt.Sprintf("hook timed out after %s", timeout))
		<-done // let the goroutine finish (its result is the cancel error)
		return nil, fmt.Errorf("%w after %s", errHookTimeout, timeout)
	}
	if o.err != nil {
		return nil, &hookFailure{phase: o.phase, err: o.err}
	}
	d, ok := o.v.(*starlark.Dict)
	if !ok {
		return nil, errors.New("hook main must return a dict {fire, reason, context}")
	}
	res := &hookResult{}
	if v, ok, err := d.Get(starlark.String("fire")); err != nil {
		return nil, err
	} else if ok {
		if b, ok := v.(starlark.Bool); !ok {
			return nil, errors.New("hook result: fire must be a bool")
		} else {
			res.Fire = bool(b)
		}
	}
	if v, ok, err := d.Get(starlark.String("reason")); err != nil {
		return nil, err
	} else if ok {
		if s, ok := v.(starlark.String); !ok {
			return nil, errors.New("hook result: reason must be a string")
		} else {
			res.Reason = string(s)
		}
	}
	if v, ok, err := d.Get(starlark.String("context")); err != nil {
		return nil, err
	} else if ok {
		cv, err := starlarkToGo(v)
		if err != nil {
			return nil, fmt.Errorf("hook result: context: %w", err)
		}
		if m, ok := cv.(map[string]any); ok {
			res.Context = m
		} else if cv != nil {
			return nil, errors.New("hook result: context must be a dict (or omitted)")
		}
	}
	return res, nil
}

// ---- the Agent's hookEnv implementation -------------------------------

// cronHookEnv binds the capability surface to one user (their store + the
// data dir). Read-only, bounded, best-effort: a capability error is a hook
// error (the tick is recorded and the job retries at its own cadence).
type cronHookEnv struct {
	a       *Agent
	handle  string
	dataDir string
}

// http bounds: the probe is a READ with a hard time + size cap (network in
// a per-minute loop must be bounded — design log: CRON).
const (
	hookHTTPTimeout = 30 * time.Second
	hookHTTPMaxBody = 1 << 20 // 1 MiB
	// hookMaxSteps: the thread's abstract-step budget (starlark-go's built-in
	// metering). Real hooks run in thousands to low millions of steps; the
	// budget is a generous ceiling that kills a true busy loop within
	// fractions of a second — the CPU bound a wall-clock timeout alone
	// can't give (a stuck script would otherwise leak its goroutine).
	hookMaxSteps = 50_000_000
)

func (a *Agent) newHookEnv(handle string) *cronHookEnv {
	return &cronHookEnv{a: a, handle: handle, dataDir: a.dataDir}
}

func (e *cronHookEnv) userStore() (*store.UserStore, error) {
	return e.a.userStore(e.handle)
}

func (e *cronHookEnv) Now() int64 { return time.Now().Unix() }

func (e *cronHookEnv) MaxMemoryID() (int64, error) {
	us, err := e.userStore()
	if err != nil {
		return 0, err
	}
	return us.MaxMemoryID()
}

func (e *cronHookEnv) CurationWatermark(title string) (int64, error) {
	us, err := e.userStore()
	if err != nil {
		return 0, err
	}
	return us.CurationWatermark(title)
}

func (e *cronHookEnv) CurationActive(title string) (bool, error) {
	us, err := e.userStore()
	if err != nil {
		return false, err
	}
	return us.HasActiveCuration(title)
}

// LastReviewTS (the security-review hook's daily gate): the newest
// report row's created_at as unix seconds (0 = no review yet).
func (e *cronHookEnv) LastReviewTS() (int64, error) {
	us, err := e.userStore()
	if err != nil {
		return 0, err
	}
	ts, err := us.LastSecurityReviewTS()
	if err != nil {
		return 0, err
	}
	if ts.IsZero() {
		return 0, nil
	}
	return ts.Unix(), nil
}

// EgressSince (the security-review hook's audit material): the trail
// rows at/after sinceUnix, oldest first (the trail reads like a
// journal — the store's list is newest-first), capped at limit.
func (e *cronHookEnv) EgressSince(sinceUnix, limit int64) ([]map[string]any, error) {
	us, err := e.userStore()
	if err != nil {
		return nil, err
	}
	var since time.Time
	if sinceUnix > 0 {
		since = time.Unix(sinceUnix, 0).UTC()
	}
	evs, err := us.ListEgressEventsFiltered(store.EgressFilter{Since: since, Limit: int(limit)})
	if err != nil {
		return nil, err
	}
	sort.Slice(evs, func(i, j int) bool { return evs[i].CreatedAt.Before(evs[j].CreatedAt) })
	out := make([]map[string]any, 0, len(evs))
	for _, ev := range evs {
		out = append(out, map[string]any{
			"ts":     ev.CreatedAt.UTC().Format(time.RFC3339),
			"lane":   ev.Lane,
			"kind":   ev.Kind,
			"host":   ev.Host,
			"detail": ev.Detail,
		})
	}
	return out, nil
}

func (e *cronHookEnv) TaskCount(state string) (int, error) {
	us, err := e.userStore()
	if err != nil {
		return 0, err
	}
	tasks, err := us.ListTasks()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, t := range tasks {
		if state == "" || t.State == state {
			n++
		}
	}
	return n, nil
}

// MaxSkillUpdatedAt (the skill-curation hook's change trigger): the
// newest updated_at across the GLOBAL rows + every workspace's .SKILLS
// files (the harness tier is release-atomic — excluded; build changes
// reach skills through the tool-surface diff). 0 = no user skill.
func (e *cronHookEnv) MaxSkillUpdatedAt() (int64, error) {
	us, err := e.userStore()
	if err != nil {
		return 0, err
	}
	max := int64(0)
	if n, err := us.MaxSkillUpdatedAt(); err != nil {
		return 0, err
	} else if n > max {
		max = n
	}
	wss, err := us.ListWorkspaces()
	if err != nil {
		return 0, err
	}
	for _, w := range wss {
		for _, f := range listWsSkills(e.a.wsSkillsDir(e.handle, w.ID)) {
			if f.UpdatedAt == "" {
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, f.UpdatedAt)
			if err != nil {
				continue // a corrupt stamp is skipped, not an error
			}
			if u := t.Unix(); u > max {
				max = u
			}
		}
	}
	return max, nil
}

// SkillCurationState assembles the skill-curation hook's state bundle
// (the design log's SKILL SYSTEM section): the pending tool-surface
// diff (null when none), the unused heuristic's key list (all three
// tiers), and the current tool names (the pass's repair surface).
func (e *cronHookEnv) SkillCurationState() (map[string]any, error) {
	us, err := e.userStore()
	if err != nil {
		return nil, err
	}
	var diff any
	if d := pendingToolSurfaceDiff(us); d != nil {
		diff = map[string]any{"removed": d.Removed, "added": d.Added, "at": d.At}
	}
	return map[string]any{
		"diff":   diff,
		"unused": e.unusedSkillKeys(us),
		"tools":  e.a.tools.Names(),
	}, nil
}

// unusedSkillKeys applies the unused heuristic (the tunable starting
// values in skillcuration.go) across the user's tiers, keyed like the
// conversation active set: "global:<name>", "ws:<wsID>:<name>". Harness
// skills are structurally EXCLUDED: they ship with the build, so the
// pass's scope is policy in the data, not an instruction the model has to
// follow (and an unused harness skill is a release-time question for the
// harness owner, not a per-user curation one).
func (e *cronHookEnv) unusedSkillKeys(us *store.UserStore) []string {
	now := time.Now()
	var out []string
	if list, err := us.ListSkills(); err == nil {
		for _, sk := range list {
			if skillUnused(sk.LoadCount, sk.LastLoadedAt, now) {
				out = append(out, "global:"+sk.Name)
			}
		}
	}
	if wss, err := us.ListWorkspaces(); err == nil {
		for _, w := range wss {
			for _, f := range listWsSkills(e.a.wsSkillsDir(e.handle, w.ID)) {
				if skillUnused(int64(f.LoadCount), f.LastLoadedAt, now) {
					out = append(out, "ws:"+w.ID+":"+f.Name)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func (e *cronHookEnv) ModelQueueLen(model string) int {
	l := e.a.sched.Load()
	p, ok := l[model]
	if !ok {
		return 0
	}
	return p.Busy + len(p.Waiting)
}

// MaxDocMtime (the doc-curation pass's mem_end anchor): the newest mtime
// across the user's agent-created docs (the store's MAX query; 0 = none).
func (e *cronHookEnv) MaxDocMtime() (int64, error) {
	us, err := e.userStore()
	if err != nil {
		return 0, err
	}
	return us.MaxDocMtime()
}

// DocCurationWorkSet (the doc-curation hook's working set): the store's
// both-windows query with the day windows converted to unix cutoffs
// (policy in the HOOK's arguments — the window values live in the
// script, like the memory-curation threshold). The workspace titles are
// resolved here (one ListWorkspaces; a handful of rows) so the hook can
// render the task's file list and the model can navigate.
func (e *cronHookEnv) DocCurationWorkSet(graceDays, recurateDays, limit int) ([]map[string]any, error) {
	us, err := e.userStore()
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	day := int64(24 * time.Hour / time.Second)
	// The cutoffs ride the query as RFC3339 strings (the columns' type —
	// see AgentDocsDueForCuration's note on the integer-cutoff trap).
	graceCut := time.Unix(now-int64(graceDays)*day, 0).UTC().Format(time.RFC3339Nano)
	recutCut := time.Unix(now-int64(recurateDays)*day, 0).UTC().Format(time.RFC3339Nano)
	files, err := us.AgentDocsDueForCuration(graceCut, recutCut, limit)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(files))
	if len(files) == 0 {
		return out, nil // an empty list, not None (the hook's `if not ws`)
	}
	titles := map[string]string{}
	if wss, err := us.ListWorkspaces(); err == nil {
		for _, w := range wss {
			titles[w.ID] = w.Title
		}
	}
	for _, f := range files {
		out = append(out, map[string]any{
			"id":              f.ID,
			"workspace_id":    f.WorkspaceID,
			"workspace_title": titles[f.WorkspaceID],
			"path":            f.RelativePath,
			"mtime":           stampUnix(f.Mtime),
			"last_curated_at": stampUnix(f.LastCuratedAt),
		})
	}
	return out, nil
}

// stampUnix renders an RFC3339 stamp as unix seconds for the hook (0
// when unset/unparseable — a corrupt stamp reads as "never", which is
// the safe direction: the file stays curatable).
func stampUnix(s *string) int64 {
	if s == nil || *s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, *s)
	if err != nil {
		return 0
	}
	return t.Unix()
}

func (e *cronHookEnv) httpDo(url string) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), hookHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, hookHTTPMaxBody+1))
	if err != nil {
		return 0, nil, err
	}
	if len(body) > hookHTTPMaxBody {
		return resp.StatusCode, nil, fmt.Errorf("response body exceeds the %d byte hook cap", hookHTTPMaxBody)
	}
	return resp.StatusCode, body, nil
}

func (e *cronHookEnv) HTTPGet(url string) (int, string, error) {
	status, body, err := e.httpDo(url)
	if err != nil {
		return status, "", err
	}
	return status, string(body), nil
}

func (e *cronHookEnv) HTTPJSON(url string) (any, error) {
	_, body, err := e.httpDo(url)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("response is not JSON: %w", err)
	}
	return v, nil
}

// dataFilePath confers the fs capability's root: paths must resolve inside
// the agent's data dir (a hook reading arbitrary host paths is not a
// read-only capability).
func (e *cronHookEnv) dataFilePath(p string) (string, error) {
	clean := filepath.Clean(filepath.Join(e.dataDir, p))
	root := filepath.Clean(e.dataDir)
	if clean != root && !strings.HasPrefix(clean, root+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q is outside the data dir", p)
	}
	return clean, nil
}

func (e *cronHookEnv) FileRead(p string) (string, error) {
	full, err := e.dataFilePath(p)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return "", err
	}
	if len(b) > hookHTTPMaxBody {
		return "", fmt.Errorf("file %q exceeds the %d byte hook cap", p, hookHTTPMaxBody)
	}
	return string(b), nil
}

func (e *cronHookEnv) FileMtime(p string) (int64, error) {
	full, err := e.dataFilePath(p)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(full)
	if err != nil {
		return 0, err
	}
	return st.ModTime().Unix(), nil
}

func (e *cronHookEnv) DirList(p, pattern string) ([]string, error) {
	full, err := e.dataFilePath(p)
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(filepath.Join(full, pattern))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, strings.TrimPrefix(m, full+string(filepath.Separator)))
	}
	return out, nil
}

// DiskFreePct: free space for the data dir's volume, 0 = unknown (a hook
// comparing it treats 0 as "not above any threshold" — a best-effort
// metric, not a contract). Platform-specific in disk_unix.go /
// disk_other.go (the syscall statfs surface differs per OS).
func (e *cronHookEnv) DiskFreePct() int { return diskFreePct(e.dataDir) }
