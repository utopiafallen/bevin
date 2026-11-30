package server

import (
	"github.com/utopiafallen/bevin/internal/geo"
	"github.com/utopiafallen/bevin/internal/store"
)

// geoQuotaCounter adapts the server store's S2 rows (the persisted tool
// quota counter, internal/store) to the geo.QuotaCounter seam the geo
// provider implements behind. The row is qualified with the COUNTING
// provider's name — v1: "google" (the only v1 provider with a monthly
// paid tier; nominatim's 1 rps rate is in-memory and never touches the
// ledger). A future second counting provider (maptiler…) gets its own
// row space under its own name — no migration.
type geoQuotaCounter struct {
	srv *store.ServerStore
}

var _ geo.QuotaCounter = (*geoQuotaCounter)(nil)

func (q *geoQuotaCounter) Count(sku, period string) (int, error) {
	return q.srv.QuotaCount("google", sku, period)
}

func (q *geoQuotaCounter) Inc(sku, period string) error {
	return q.srv.QuotaInc("google", sku, period)
}
