package agent

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"time"
)

// The deferred archive KV-cache purge (the KV-CACHE HYGIENE rule, on a
// grace period): archiving used to delete the conversation's llama KV
// cache synchronously inside the PATCH — up to 30s per llama server
// while one was busy generating. Archiving now only stamps
// archived_at, and this sweep deletes the cache once the conversation
// has stayed archived past archiveKVCacheGrace (a restore inside the
// grace period keeps the warm cache). kv_cache_purged_at marks the
// period already purged; a failed delete (llama down) is not marked
// and retries on the next tick.
const archiveKVCacheSweepInterval = 24 * time.Hour

// A var (not a const) so tests can shrink the grace window and drive
// the sweep directly.
var archiveKVCacheGrace = 14 * 24 * time.Hour

// startArchiveKVCacheSweep launches the periodic archive-purge sweep
// (the Agent's background loops — the same shape as the ingest sweep).
func (a *Agent) startArchiveKVCacheSweep(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(archiveKVCacheSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.sweepArchivedKVCache(context.WithoutCancel(ctx))
			}
		}
	}()
}

// sweepArchivedKVCache purges the KV caches of conversations archived
// past the grace period, across every user's store (the sweep pattern:
// read the users dir, open each store).
func (a *Agent) sweepArchivedKVCache(ctx context.Context) {
	entries, err := os.ReadDir(filepath.Join(a.dataDir, "users"))
	if err != nil {
		return // no users dir yet (a fresh install)
	}
	cutoff := time.Now().UTC().Add(-archiveKVCacheGrace).Format(time.RFC3339Nano)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		us, err := a.userStore(e.Name())
		if err != nil {
			continue
		}
		due, err := us.ArchivedPastGrace(cutoff)
		if err != nil {
			log.Printf("bevin: archive KV-cache sweep (%s): %v", e.Name(), err)
			continue
		}
		for _, c := range due {
			if err := a.deleteLlamaConversationCache(ctx, c.ID); err != nil {
				log.Printf("bevin: archive KV-cache purge (%s, %s): %v — retrying next tick", e.Name(), c.ID, err)
				continue
			}
			// The file it pointed at is gone — clear the holder tracking
			// (otherwise model resolution keeps preferring a backend
			// with no cache left).
			if cerr := us.SetConversationKVBackend(c.ID, ""); cerr != nil {
				log.Printf("bevin: clearing kv-cache backend tracking for purged conversation %s: %v", c.ID, cerr)
			}
			purgedFor := ""
			if c.ArchivedAt != nil {
				purgedFor = *c.ArchivedAt
			}
			if err := us.MarkKVCachePurged(c.ID, purgedFor); err != nil {
				log.Printf("bevin: marking KV-cache purge for %s: %v", c.ID, err)
			}
		}
	}
}
