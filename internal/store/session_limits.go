package store

import (
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ServingLimits bounds what one request's connection can hold on to: a slow
// statement, a wait for a lock, or a transaction left open. It is for the
// serving pool only; migrations and the batch commands run longer than this.
//
// It reports false, changing nothing, for a Neon pooled host. PgBouncer
// refuses these as startup parameters, and a SET would leak into other
// clients' sessions, so there only the request deadline applies.
func ServingLimits(cfg *pgxpool.Config) bool {
	if strings.Contains(cfg.ConnConfig.Host, "-pooler.") {
		return false
	}
	p := cfg.ConnConfig.RuntimeParams
	p["statement_timeout"] = "15s"
	p["lock_timeout"] = "5s"
	p["idle_in_transaction_session_timeout"] = "30s"
	return true
}
