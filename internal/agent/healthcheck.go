// Provider health checks + the fallback selection for a request whose
// provider is down (the PROVIDER HEALTH section, agent.go docs).
//
// The health monitor is a periodic background pass (the same lifecycle as
// the ingestion sweeps): every healthProbeInterval it probes each
// admin-enabled model with a Models() call — the cheapest request a backend
// can serve, enough to verify endpoint liveness, auth, and (where the
// backend lists its models) that the configured model still exists there.
// A probe failure marks the model UNHEALTHY; a success marks it HEALTHY and
// (from the backend's model list) records the model's input modalities —
// the "can serve this request" fact the fallback selection needs.
//
// A LISTING backend that stops naming the model is the original
// auto-disable signal, proactively: the model is AutoDisabled (new work
// stops routing to it) the moment the probe says so, and re-enabled when a
// probe lists it again. An ENDPOINT failure (unreachable, timeout) only
// marks unhealthy — routing and the turn-loop fallback react to it; the
// model-level AutoDisabled state is untouched (the model may be fine, its
// server just down).
//
// Live turns are the passive half: a successful model call marks its model
// healthy (the state between probes follows real traffic), and a
// provider-level call failure marks it unhealthy immediately (the next
// probe confirms or clears).
package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/provider"
)

// healthProbeInterval is how often the health monitor probes the configured
// models (a Models() call each — negligible at this cadence).
const healthProbeInterval = 30 * time.Second

// healthProbeTimeout bounds one probe (a dead endpoint must not wedge the
// pass — the rest of the models still get probed).
const healthProbeTimeout = 10 * time.Second

// modelHealth is one model's health-check state (the health map's value).
type modelHealth struct {
	checked     bool      // probed at least once (false = unknown — treated as available: selection must not wait on the monitor)
	healthy     bool      // the last probe reached the endpoint and the model is servable there
	lastCheck   time.Time // when the last probe ran
	lastErr     string    // the last probe's failure ("" when healthy)
	modalities  []string  // the backend's input modalities for the model (empty = unreported — treated as text-only)
	modelListed bool      // the backend's (non-empty) model list names the model
}

// startHealthProbe starts the provider health monitor (the periodic pass +
// an immediate first sweep, so the state is fresh right after boot). It
// shares the agent's background-sweep lifecycle (the ingest ctx — Close's
// cancel stops it, like the other periodic passes).
func (a *Agent) startHealthProbe(ctx context.Context) {
	go func() {
		a.healthProbeOnce()
		t := time.NewTicker(healthProbeInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				a.healthProbeOnce()
			}
		}
	}()
}

// healthProbeOnce runs one pass over the live config's admin-enabled models.
func (a *Agent) healthProbeOnce() {
	a.cfgMu.Lock()
	models := make([]config.Model, len(a.cfg.Models))
	copy(models, a.cfg.Models)
	a.cfgMu.Unlock()
	for _, m := range models {
		if !m.Enabled {
			continue
		}
		a.probeModel(m)
	}
}

// probeModel probes one model's backend (a Models() call, bounded) and folds
// the outcome into the health state.
func (a *Agent) probeModel(m config.Model) {
	p, ok := a.providerFor(m.ID)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), healthProbeTimeout)
	defer cancel()
	list, err := p.Models(ctx)
	a.recordProbe(m, list, err)
}

// recordProbe folds one probe outcome into the health state (logging
// transitions, not every probe) and applies the model-level AutoDisabled
// coupling: a LISTING backend that no longer names the model auto-disables
// it (the original signal — the provider reports the model unavailable,
// e.g. deleted/renamed upstream), and a probe that lists it again re-enables
// it. An endpoint failure marks unhealthy without touching AutoDisabled.
func (a *Agent) recordProbe(m config.Model, list []provider.ModelInfo, err error) {
	old, oldModalities := a.healthStateOrEmpty(m.ID)
	h := &modelHealth{checked: true, lastCheck: time.Now()}
	if err == nil {
		h.healthy = true
		h.modelListed = len(list) == 0 // a non-listing backend: the reachability IS the health
		for _, mi := range list {
			if mi.ID == m.ModelID {
				h.modelListed = true
				h.modalities = mi.InputModalities
				break
			}
		}
	} else {
		h.healthy = false
		h.lastErr = err.Error()
		h.modalities = oldModalities // keep the last known modalities (a dead endpoint reports none)
	}
	a.setHealthState(m.ID, h)
	if !h.healthy {
		a.cancelInflightCalls(m.ID) // the probe proved the death: kill in-flight calls now
	}
	// Log TRANSITIONS only (the first probe establishes the baseline —
	// quiet boot, no "is back" for a model nobody saw down). A flip
	// re-dispatches the pool either way: recovery re-allows its queued
	// re-routed jobs; a down pool's queued jobs are marked routed at the
	// dispatch (they skip the dead slot) and its free slot absorbs no
	// neighbor's job (migrateInto's route guard).
	if old.checked && old.healthy != h.healthy {
		if h.healthy {
			log.Printf("health: model %s is back (probe ok)", m.ID)
		} else {
			log.Printf("health: model %s is down: %v", m.ID, err)
		}
		a.sched.Poke(m.ID)
	}
	// The model-level coupling — only a probe that actually LISTED the
	// backend's models says anything about the model's existence.
	if err != nil || len(list) == 0 {
		return
	}
	switch {
	case h.modelListed && m.AutoDisabled:
		// The backend lists the model again: the unavailability cleared.
		log.Printf("health: model %s is listed by its backend again — re-enabled", m.ID)
		a.SetModelAutoDisabled(m.ID, false)
	case !h.modelListed && !m.AutoDisabled:
		// The backend no longer names the model (deleted/renamed upstream).
		log.Printf("health: model %s is no longer listed by its backend — auto-disabled", m.ID)
		a.SetModelAutoDisabled(m.ID, true)
	}
}

// healthState returns the model's health state (nil = never probed).
func (a *Agent) healthState(modelID string) *modelHealth {
	a.healthMu.Lock()
	defer a.healthMu.Unlock()
	return a.health[modelID]
}

// healthStateOrEmpty returns the model's health state as a value (a zero
// modelHealth when it was never probed) plus the last known modalities —
// the probe path and the passive hooks read both without a nil check.
func (a *Agent) healthStateOrEmpty(modelID string) (modelHealth, []string) {
	a.healthMu.Lock()
	defer a.healthMu.Unlock()
	if p := a.health[modelID]; p != nil {
		return *p, p.modalities
	}
	return modelHealth{}, nil
}

// setHealthState stores the model's health state.
func (a *Agent) setHealthState(modelID string, h *modelHealth) {
	a.healthMu.Lock()
	defer a.healthMu.Unlock()
	if a.health == nil {
		a.health = map[string]*modelHealth{}
	}
	a.health[modelID] = h
}

// modelHealthyNow reports whether a model is usable RIGHT NOW for selection
// or fallback: admin-enabled + not auto-disabled (Available) AND not
// known-unhealthy. Unknown health (never probed — e.g. a model added moments
// ago) counts as available: routing must not wait on the monitor.
func (a *Agent) modelHealthyNow(m config.Model) bool {
	if !m.Available() {
		return false
	}
	h := a.healthState(m.ID)
	return h == nil || !h.checked || h.healthy
}

// markModelHealthy is the passive half of the health check: a SUCCESSFUL
// model call proves the endpoint + model (the state follows real traffic
// between probes).
func (a *Agent) markModelHealthy(modelID string) {
	old, oldModalities := a.healthStateOrEmpty(modelID)
	h := &modelHealth{
		checked:     true,
		healthy:     true,
		lastCheck:   time.Now(),
		modalities:  oldModalities,
		modelListed: old.modelListed,
	}
	a.setHealthState(modelID, h)
	if old.healthy {
		return
	}
	log.Printf("health: model %s confirmed up by a live call", modelID)
	// The pool is routable again: re-dispatch it — its queued re-routed
	// jobs are re-allowed (startNextLocked) and a free slot is offered to
	// a neighbor's longest-waited job (migrateInto).
	a.sched.Poke(modelID)
}

// markModelUnhealthy is the passive half: a PROVIDER-LEVEL call failure
// (endpoint down, a mid-stream break) marks the model unhealthy immediately
// — the next probe confirms or clears.
func (a *Agent) markModelUnhealthy(modelID string, err error) {
	old, oldModalities := a.healthStateOrEmpty(modelID)
	h := &modelHealth{
		checked:     true,
		healthy:     false,
		lastCheck:   time.Now(),
		lastErr:     err.Error(),
		modalities:  oldModalities,
		modelListed: old.modelListed,
	}
	a.setHealthState(modelID, h)
	a.cancelInflightCalls(modelID) // a live call died on this model: kill its siblings now
	if old.healthy {
		log.Printf("health: model %s went down mid-call: %v", modelID, err)
		// The pool is not routable: re-dispatch it — its queued jobs are
		// marked routed at the dispatch (they skip the dead slot and are
		// pulled to a satisfying pool the moment one frees) and its free
		// slot absorbs no neighbor's job (migrateInto's route guard).
		a.sched.Poke(modelID)
	}
}

// inflightCall is a model call the health monitor can cancel: the
// endpoint's death is proven by the PROBE'S OWN connection (a fresh
// Models() call — independent of the dead one), so a turn blocked on a
// connection nothing on the call side can see is canceled at the flip
// instead of waiting out a client timeout or a silence window it might
// false-positive on (a long prefill is legitimately silent).
type inflightCall struct {
	cancel context.CancelFunc
	// harnessKilled distinguishes "the health flip canceled this call"
	// (a provider failure — the turn fails over) from "the user's own
	// context canceled it" (an aborted turn — no failover, even if the
	// model happens to be marked unhealthy).
	harnessKilled atomic.Bool
}

// registerInflightCall records a model call under the model it runs on
// (callCancel is the cancellation seam — see cancelInflightCalls).
func (a *Agent) registerInflightCall(modelID string, callCancel context.CancelFunc) *inflightCall {
	c := &inflightCall{cancel: callCancel}
	a.callsMu.Lock()
	a.calls[modelID] = append(a.calls[modelID], c)
	a.callsMu.Unlock()
	return c
}

func (a *Agent) deregisterInflightCall(modelID string, c *inflightCall) {
	a.callsMu.Lock()
	defer a.callsMu.Unlock()
	list := a.calls[modelID]
	for i, x := range list {
		if x == c {
			a.calls[modelID] = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(a.calls[modelID]) == 0 {
		delete(a.calls, modelID)
	}
}

// cancelInflightCalls is the probe-driven cancel: the model just went
// unhealthy (its probe failed, or a live call on it died), so every
// in-flight call on it is canceled NOW — the turn gets the provider
// failure immediately and fails over to a live provider. Idempotent (an
// empty registry is a no-op).
func (a *Agent) cancelInflightCalls(modelID string) {
	a.callsMu.Lock()
	list := a.calls[modelID]
	delete(a.calls, modelID)
	a.callsMu.Unlock()
	for _, c := range list {
		c.harnessKilled.Store(true)
		c.cancel()
	}
}

// reexpressHealthCancel re-expresses a harness-canceled call as the
// provider failure that caused the flip: the call's own error is the
// (synthetic) cancellation — the classifier would read it as an aborted
// turn — while the endpoint's real error (the probe's, in the health
// state) is what the failover should see (its status decides the
// endpoint-ness: a refused connection narrows to a different URL, a 429
// does not).
func (a *Agent) reexpressHealthCancel(err error, modelID string, c *inflightCall) error {
	if err != nil && errors.Is(err, context.Canceled) && c.harnessKilled.Load() {
		if h := a.healthState(modelID); h != nil && h.lastErr != "" {
			return fmt.Errorf("provider went unhealthy mid-turn: %s", oneLine(h.lastErr))
		}
		return errors.New("provider went unhealthy mid-turn")
	}
	return err
}

// isProviderDown reports whether err is a PROVIDER-LEVEL failure — the
// endpoint (or its catalog entry), not the request's payload, is the
// problem, so the call deserves a retry against a healthy provider (the
// turn-loop failover). The classification:
//
//   - a failure with NO HTTP status (the providers' shared error shape
//     puts the status on the first line when one was received — a
//     connection failure, a timeout, or a mid-stream break never gets
//     one) — the provider is down, except a CANCELED context or a missed
//     deadline (the turn itself was aborted — no retry can help);
//   - 429 (rate-limited / quota — the entry is unavailable for this
//     request), 401/403 (an entry-level AUTH failure — another key may
//     serve the same model), 502/503/504 (the gateway's upstream is down
//     — the endpoint, not the payload);
//   - any other 5xx — only when the health state marks the endpoint
//     unhealthy: a 500 from a healthy endpoint is the broken-payload 5xx
//     (the provider cannot encode the request), which the isServerError
//     drop-retry path owns;
//   - the model-unavailability phrases (the model itself is gone
//     upstream — isModelUnavailable).
//
// The rest of the 4xx (400, 404 for a bad payload, 422 …) is
// request-level — the same payload fails on every endpoint, and the
// error surfaces as-is.
func (a *Agent) isProviderDown(err error, usedModelID string) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isModelUnavailable(err) {
		return true
	}
	if m := providerStatusRe.FindStringSubmatch(err.Error()); m != nil {
		code, _ := strconv.Atoi(m[1])
		switch {
		case code == 401 || code == 403 || code == 429:
			return true
		case code == 502 || code == 503 || code == 504:
			return true
		case code >= 500 && code < 600:
			return a.endpointUnhealthy(usedModelID)
		}
		return false
	}
	// No status line: the request never got an HTTP answer.
	return true
}

// endpointUnhealthy reports whether the health state marks the model's
// endpoint down (a probe or a live call saw it fail). Unknown (never
// probed) counts as NOT unhealthy: a fresh model's first 500 keeps the
// broken-payload semantics until the monitor says otherwise.
func (a *Agent) endpointUnhealthy(modelID string) bool {
	h := a.healthState(modelID)
	return h != nil && h.checked && !h.healthy
}

// endpointDownError reports whether a provider-down error is
// ENDPOINT-LEVEL — the server itself is down, so EVERY model and key on
// its URL is down together (the failover must not pick another catalog
// entry on the same URL). Connection-level failures (no status — the
// server never answered) and gateway/5xx failures are endpoint-level; an
// entry-level failure (401/403/429 — this entry's credentials or quota)
// is not: a different key on the same URL may still serve.
func endpointDownError(err error, unhealthy bool) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isModelUnavailable(err) {
		return true // the model is gone from this backend — its URL is the suspect
	}
	if m := providerStatusRe.FindStringSubmatch(err.Error()); m != nil {
		code, _ := strconv.Atoi(m[1])
		switch {
		case code == 401 || code == 403 || code == 429:
			return false
		case code >= 500 && code < 600:
			// A 500 blames the endpoint only when the health state says
			// so (the broken-payload 500 keeps its own path); the
			// gateway codes are the upstream itself.
			return unhealthy || code == 502 || code == 503 || code == 504
		}
		return false
	}
	return true // no status: the server never answered
}

// pickFallbackModel picks the model a failed call retries on (the
// turn-loop failover — the call's current model, usedModelID, just died
// on a provider-level failure): TIER 1 — the same upstream model
// (provider + wire model id) on a different endpoint (a different base
// URL, or the same URL under a different key — the health state is per
// entry, so a dead key is not a dead server): same behavior, no
// capability risk. TIER 2 — any other healthy, available main model
// whose max context can carry the turn's prompt (0 = unknown — the
// backend's own limit decides; the overflow backstop still stands).
// Catalog order within a tier. "" = nothing healthy can serve the call.
//
// endpointDown (the failure was the server itself, not this entry's
// credentials) narrows both tiers to a DIFFERENT base URL: another entry
// on the same URL — same model or not — hits the same dead server.
//
// The main model's request is TEXT-only (the user's images ride the aux
// perception model — the image_analyze tool), so no input-modality
// filter applies at this tier; the aux-endpoint fallback (the perception
// model's own failover) is a documented follow-up.
func (a *Agent) pickFallbackModel(usedModelID string, promptTokens int, endpointDown bool) string {
	a.cfgMu.Lock()
	models := make([]config.Model, len(a.cfg.Models))
	copy(models, a.cfg.Models)
	a.cfgMu.Unlock()
	var cur *config.Model
	for i := range models {
		if models[i].ID == usedModelID {
			cur = &models[i]
			break
		}
	}
	if cur == nil {
		return ""
	}
	// Each tier prefers a candidate whose POOL has a free slot (the
	// scheduler's live load): the failed-over call runs on the candidate's
	// endpoint WITHOUT taking a slot there (the job keeps its home pool's
	// slot), so a candidate whose pool is full would run beside its
	// running job, unaccounted — a single-slot llama endpoint thrashes
	// (two conversations' prefills alternating on one slot) while a free
	// sibling endpoint sits idle. Catalog order breaks ties; when no
	// candidate's pool is free, the first healthy candidate stands (a
	// failover is better than a failed turn).
	// Tier 1: the same upstream model on a different endpoint.
	for _, free := range []bool{true, false} {
		for _, m := range models {
			if m.ID == usedModelID || !a.modelHealthyNow(m) {
				continue
			}
			if m.Provider != cur.Provider || m.ModelID != cur.ModelID {
				continue
			}
			if endpointDown && m.BaseURL == cur.BaseURL {
				continue // a different key hits the same dead server
			}
			if m.BaseURL == cur.BaseURL && m.APIKey == cur.APIKey {
				continue // the same endpoint — never a fallback for itself
			}
			if free != a.poolHasFreeSlot(m.ID) {
				continue
			}
			return m.ID
		}
	}
	// Tier 2: any other healthy main model with room for the prompt.
	for _, free := range []bool{true, false} {
		for _, m := range models {
			if m.ID == usedModelID || !a.modelHealthyNow(m) {
				continue
			}
			if m.BaseURL == cur.BaseURL && m.APIKey == cur.APIKey {
				continue // the same endpoint — never a fallback for itself
			}
			if endpointDown && m.BaseURL == cur.BaseURL {
				continue // the server is down — its other models are down too
			}
			if m.MaxContext > 0 && m.MaxContext < promptTokens {
				continue
			}
			if free != a.poolHasFreeSlot(m.ID) {
				continue
			}
			return m.ID
		}
	}
	return ""
}

// poolHasFreeSlot reports whether the model's pool currently has a free
// scheduler slot (the failover's occupancy preference). A pool that has
// never seen work is free; a pool whose busy count reached its slot count
// is not. It reads the scheduler's live load (never blocking) and the
// catalog's slot count — the two locks are taken in the documented order
// and never nested.
func (a *Agent) poolHasFreeSlot(modelID string) bool {
	load := a.sched.Load()
	pl, ok := load[modelID]
	if !ok {
		return true
	}
	return pl.Busy < a.modelSlots(modelID)
}

// firstNonEmpty returns the first non-empty string of ss ("" when all are
// empty) — the failover notice's fallback to the raw model ID when the
// display name is gone from the config.
func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// oneLine collapses s to a single line (the harness notice is one line —
// the provider's error bodies run multi-line).
func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// healthSummary is one model's health for the admin wire (the Pools rows).
type healthSummary struct {
	Health    string    `json:"health"` // "unknown" | "healthy" | "unavailable"
	Note      string    `json:"health_note,omitempty"`
	LastCheck time.Time `json:"last_check"`
}

// healthSummaryFor builds the admin wire state for a model (unknown = never
// probed — the monitor may not have run yet, or the model is new).
func (a *Agent) healthSummaryFor(modelID string) healthSummary {
	h := a.healthState(modelID)
	if h == nil || !h.checked {
		return healthSummary{Health: "unknown"}
	}
	hs := healthSummary{Health: "healthy", LastCheck: h.lastCheck}
	if !h.healthy {
		hs.Health = "unavailable"
		hs.Note = h.lastErr
	}
	return hs
}
