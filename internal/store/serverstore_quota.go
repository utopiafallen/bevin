package store

import (
	"database/sql"
	"errors"
)

// S2 tool quota counter (the design log's GEO GROUNDING section,
// 2026-11-29): the persisted (provider, sku, period) call counts behind
// the fail-closed paid-tier boundary. The geo tools refuse the first
// call that would be BILLED (no API call, no bill), warn past 90% of
// the provider's free cap, and the counts live here — server.db, not
// any user's store — so a restart cannot reset the boundary.
//
// METADATA-ONLY: these rows hold call counts, never the provider's
// content (addresses, place data) — the Google ToS no-caching line stays
// legible: nothing Maps-shaped is persisted anywhere in bevin.

// serverMigrations is the ordered list of numbered steps for server.db
// (the flat v1 base DDL creates everything else).
var serverMigrations = []migration{
	{
		// v2 (2026-11-29): the S2 tool quota counter (above).
		// period is the calendar bucket (the provider's billing
		// period — "2026-11" for Google's monthly aggregation).
		version: 2,
		up: `
CREATE TABLE IF NOT EXISTS tool_quota (
	provider TEXT NOT NULL,
	sku      TEXT NOT NULL,
	period   TEXT NOT NULL,
	count    INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (provider, sku, period)
);
`,
	},
}

// QuotaCount returns the persisted call count for one
// (provider, sku, period) row (0 when the row does not exist yet).
func (s *ServerStore) QuotaCount(provider, sku, period string) (int, error) {
	var n int
	err := s.db.QueryRow(
		`SELECT count FROM tool_quota WHERE provider = ? AND sku = ? AND period = ?`,
		provider, sku, period).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return n, nil
}

// QuotaInc bumps the persisted call count by one (creating the row on
// first use).
func (s *ServerStore) QuotaInc(provider, sku, period string) error {
	_, err := s.db.Exec(
		`INSERT INTO tool_quota (provider, sku, period, count) VALUES (?, ?, ?, 1)
		 ON CONFLICT(provider, sku, period) DO UPDATE SET count = count + 1`,
		provider, sku, period)
	return err
}
