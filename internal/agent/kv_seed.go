package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/prompt"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// Prefix-seed pass: pre-emptively builds the shared system-prompt +
// tools KV-cache seed files on every enabled llama server, so a new
// conversation's first call restores a prefix instead of pre-filling
// it. The pass is a scheduler job per llama pool (never a free
// goroutine): it yields between seeds when work is queued, and a
// cancel drops it cleanly. Generated seeds are tracked in a
// per-server manifest under dataDir/seed-manifests/, which is what
// makes orphan deletion possible — the seed pass is the only writer
// of seed files, so the manifest is complete.

// seedSpec is one distinct rendered prefix to seed: a frozen system
// prompt plus the wire tool set for one conversation kind.
type seedSpec struct {
	Prompt string
	Tools  []provider.Tool
}

// seedManifestEntry is one tracked seed file on a server.
type seedManifestEntry struct {
	Hash     string `json:"hash"`
	Filename string `json:"filename"`
	BuiltAt  string `json:"built_at"`
}

// seedManifest is the per-server record of generated seed files.
type seedManifest struct {
	Version   int                 `json:"version"`
	BaseURL   string              `json:"base_url"`
	ModelID   string              `json:"model_id"`
	Seeds     []seedManifestEntry `json:"seeds"`
	UpdatedAt string              `json:"updated_at"`
}

// seedPassState tracks in-flight passes per pool so a new trigger can
// supersede (cancel) the old one instead of double-seeding.
type seedPassState struct {
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
}

// seedPassInterval is the periodic re-run cadence for the seed pass.
// Triggers (startup, Reload, persona changes) miss drift that has no
// hook — profile edits via set_profile, tool-surface changes from
// node pairing or aux config — so the periodic pass re-enumerates
// and rebuilds whatever drifted, and re-runs orphan cleanup.
var seedPassInterval = time.Hour

// startSeedPassLoop runs the seed pass periodically until ctx is
// canceled (the Agent's ingest lifecycle).
func (a *Agent) startSeedPassLoop(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(seedPassInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.RequestSeedPass()
			}
		}
	}()
}

// RequestSeedPass (re)starts the seed pass for every enabled llama
// model. Safe to call repeatedly: an in-flight pass for a pool is
// canceled and replaced, and completed seeds are restore-probed and
// skipped, so a superseding pass only does the remaining work.
func (a *Agent) RequestSeedPass() {
	a.cfgMu.Lock()
	models := make([]config.Model, len(a.cfg.Models))
	copy(models, a.cfg.Models)
	a.cfgMu.Unlock()
	for _, m := range models {
		if m.Provider != "llama" || !m.Enabled {
			continue
		}
		a.startSeedPass(m.ID)
	}
}

// seedCancel identifies one in-flight pass so its cleanup only
// removes its own entry (a superseding pass replaces the map value).
type seedCancel struct {
	fn context.CancelFunc
}

func (a *Agent) startSeedPass(modelID string) {
	// Skip a backend known to be down: queueing a pass for it only
	// burns a scheduler slot on guaranteed failures. Unknown health
	// (never probed) counts as available, as everywhere else.
	if m, ok := a.llamaModel(modelID); !ok || !a.modelHealthyNow(m) {
		return
	}
	a.seedMu.Lock()
	if a.seedCancels == nil {
		a.seedCancels = map[string]*seedCancel{}
	}
	if prev, ok := a.seedCancels[modelID]; ok {
		prev.fn()
	}
	ctx, cancel := context.WithCancel(a.ingestCtx)
	mine := &seedCancel{fn: cancel}
	a.seedCancels[modelID] = mine
	a.seedMu.Unlock()
	log.Printf("bevin: seed pass queued for %s", modelID)
	go func() {
		defer func() {
			a.seedMu.Lock()
			if a.seedCancels[modelID] == mine {
				delete(a.seedCancels, modelID)
			}
			a.seedMu.Unlock()
		}()
		_ = a.sched.Submit(ctx, JobInfo{ModelID: modelID}, func(jobCtx context.Context) error {
			a.runSeedPool(jobCtx, modelID)
			return nil
		})
	}()
}

// runSeedPool seeds one pool's server, yielding between seeds when
// other work is queued and rebinding if the re-grant lands on a
// satisfying pool. Orphans for a server are deleted only after every
// desired seed for that server was confirmed present.
func (a *Agent) runSeedPool(ctx context.Context, modelID string) {
	specs, err := a.desiredSeeds()
	if err != nil {
		log.Printf("bevin: seed pass (%s): desired set: %v", modelID, err)
		return
	}
	if len(specs) == 0 {
		log.Printf("bevin: seed pass (%s): no desired seeds", modelID)
		return
	}
	log.Printf("bevin: seed pass (%s): seeding %d prefixes", modelID, len(specs))
	current := modelID
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		m, ok := a.llamaModel(current)
		if !ok {
			log.Printf("bevin: seed pass (%s): no enabled llama model", current)
			return
		}
		// Re-check health when the job actually runs (and after a
		// yield re-grant): the backend may have gone down while the
		// job waited for a slot.
		if !a.modelHealthyNow(m) {
			log.Printf("bevin: seed pass (%s): skipping unhealthy backend", current)
			return
		}
		p, ok := a.providerFor(current)
		if !ok {
			return
		}
		ll, ok := p.(*provider.Llama)
		if !ok {
			return
		}
		confirmed := map[string]bool{}
		allOK := true
		moved := false
		for _, spec := range specs {
			if err := ctx.Err(); err != nil {
				return
			}
			hash, _, serr := ll.SeedCache(ctx, m.ModelID, spec.Prompt, spec.Tools)
			if serr != nil {
				log.Printf("bevin: seed pass (%s): seed: %v", current, serr)
				allOK = false
			} else {
				confirmed[hash] = true
				if rerr := a.recordSeed(m, hash); rerr != nil {
					log.Printf("bevin: seed pass (%s): record %s: %v", current, hash, rerr)
				}
			}
			if yield := YieldFromContext(ctx); yield != nil && a.sched.QueueLen(current) > 0 {
				granted, yerr := yield()
				if yerr != nil {
					return
				}
				if granted != "" && granted != current {
					current = granted
					moved = true
					break
				}
			}
		}
		if !moved {
			if allOK {
				a.deleteSeedOrphansConfirmed(m, confirmed)
				log.Printf("bevin: seed pass (%s): done (%d seeds confirmed: %s)", current, len(confirmed), seedHashList(confirmed))
			} else {
				log.Printf("bevin: seed pass (%s): done with failures (%d of %d seeds confirmed: %s)", current, len(confirmed), len(specs), seedHashList(confirmed))
			}
			return
		}
	}
}

// seedHashList renders a confirmed-hash set deterministically for
// the done log, so a later restore failure can be checked against
// what the pass actually confirmed.
func seedHashList(confirmed map[string]bool) string {
	hashes := make([]string, 0, len(confirmed))
	for h := range confirmed {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)
	return strings.Join(hashes, ", ")
}

func (a *Agent) llamaModel(id string) (config.Model, bool) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, m := range a.cfg.Models {
		if m.ID == id && m.Provider == "llama" && m.Enabled {
			return m, true
		}
	}
	return config.Model{}, false
}

// desiredSeeds enumerates every distinct rendered prefix across all
// users: core, restricted, and each user's named personas (rendered
// exactly as bakeFrozenPrompt renders them), crossed with the two
// reachable wire tool sets — normal human chat and task/job — and
// deduped by rendered prompt + tool-set encoding.
func (a *Agent) desiredSeeds() ([]seedSpec, error) {
	entries, err := os.ReadDir(filepath.Join(a.dataDir, "users"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	seen := map[string]bool{}
	var specs []seedSpec
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		us, err := a.userStore(e.Name())
		if err != nil {
			continue
		}
		snaps := []store.PersonaSnapshot{store.CoreSnapshot(), store.RestrictedSnapshot()}
		if personas, perr := us.ListPersonas(); perr == nil {
			for _, p := range personas {
				snaps = append(snaps, store.SnapshotFromPersona(p))
			}
		}
		for _, snap := range snaps {
			ptxt, err := us.ProfileTextForSnapshot(&snap)
			if err != nil {
				continue
			}
			rendered := prompt.SystemPromptWithPersona(ptxt, snap.Style, snap.Autonomy)
			if rendered == "" {
				continue
			}
			for _, tools := range [][]provider.Tool{
				a.wireTools(us, &store.Conversation{ID: "seed"}, e.Name()),
				a.wireTools(us, &store.Conversation{ID: "seed", OwnerTaskID: seedTaskID()}, e.Name()),
			} {
				enc, _ := json.Marshal(tools)
				key := rendered + "\x00" + string(enc)
				if seen[key] {
					continue
				}
				seen[key] = true
				specs = append(specs, seedSpec{Prompt: rendered, Tools: tools})
			}
		}
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].Prompt < specs[j].Prompt })
	return specs, nil
}

func seedTaskID() *string {
	s := "seed-task"
	return &s
}

// seedManifestKey identifies a server's manifest: its base URL plus
// the wire model ID (one llama-server serves one GGUF, but config may
// alias it under different model IDs — seeds are per wire model).
func seedManifestKey(baseURL, modelID string) string {
	sum := sha256.Sum256([]byte(baseURL + "\x00" + modelID))
	return hex.EncodeToString(sum[:])
}

func (a *Agent) seedManifestPath(baseURL, modelID string) string {
	return filepath.Join(a.dataDir, "seed-manifests", seedManifestKey(baseURL, modelID)+".json")
}

func loadSeedManifest(path string) (*seedManifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &seedManifest{Version: 1, Seeds: []seedManifestEntry{}}, nil
		}
		return nil, err
	}
	var m seedManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func saveSeedManifest(path string, m *seedManifest) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// recordSeed appends a built seed to the server's manifest, if not
// already recorded. Called only after SeedCache confirmed the file
// (built or restore-probed present).
func (a *Agent) recordSeed(m config.Model, hash string) error {
	path := a.seedManifestPath(m.BaseURL, m.ModelID)
	man, err := loadSeedManifest(path)
	if err != nil {
		return err
	}
	man.BaseURL = m.BaseURL
	man.ModelID = m.ModelID
	for _, s := range man.Seeds {
		if s.Hash == hash {
			return nil
		}
	}
	man.Seeds = append(man.Seeds, seedManifestEntry{
		Hash:     hash,
		Filename: "cache_seed_" + hash + ".bin",
		BuiltAt:  time.Now().UTC().Format(time.RFC3339),
	})
	man.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return saveSeedManifest(path, man)
}

// deleteSeedOrphansConfirmed removes manifest seeds no longer in the desired
// set for this server. An entry is dropped from the manifest only
// after its delete succeeds, so failures retry on the next pass.

func (a *Agent) deleteSeedOrphansConfirmed(m config.Model, confirmed map[string]bool) {
	path := a.seedManifestPath(m.BaseURL, m.ModelID)
	man, err := loadSeedManifest(path)
	if err != nil || len(man.Seeds) == 0 {
		return
	}
	kept := man.Seeds[:0]
	changed := false
	for _, s := range man.Seeds {
		if confirmed[s.Hash] {
			kept = append(kept, s)
			continue
		}
		if err := provider.DeleteSeedCache(context.Background(), m.BaseURL, m.APIKey, s.Hash); err != nil {
			log.Printf("bevin: seed pass (%s): delete orphan %s: %v", m.ID, s.Hash, err)
			kept = append(kept, s)
			continue
		}
		changed = true
	}
	if changed {
		man.Seeds = kept
		man.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := saveSeedManifest(path, man); err != nil {
			log.Printf("bevin: seed pass (%s): save manifest: %v", m.ID, err)
		}
	}
}
