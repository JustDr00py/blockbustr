package resolve

import (
	"context"
	"time"

	"github.com/sysadmin/blockbustr/internal/provider"
	"github.com/sysadmin/blockbustr/internal/store/pg/db"
)

// Outcomes of a lookup on a debrid account, for the Debrid page's
// provider usage. A lookup answered from the link cache reaches no account
// and isn't counted.
const (
	UsageServed          = "served"           // the account gave a link to the file
	UsageNotCached       = "not_cached"       // the torrent is on the account but still downloading
	UsageCachedElsewhere = "cached_elsewhere" // passed over: a later account had the torrent cached
	UsageRefused         = "refused"          // the account wouldn't take the torrent (full queue, bad key, outage)
	UsageFailed          = "failed"           // the torrent failed, had no video, or the link didn't work
)

// UsageRecorder counts lookup outcomes per account.
type UsageRecorder interface {
	Record(ctx context.Context, p provider.Name, outcome string) error
}

// PGUsage is the UsageRecorder in Postgres (debrid_usage_hourly).
type PGUsage struct{ Q *db.Queries }

// Record implements UsageRecorder.
func (u PGUsage) Record(ctx context.Context, p provider.Name, outcome string) error {
	return u.Q.AddDebridUsage(ctx, db.AddDebridUsageParams{
		Provider: string(p), Hour: time.Now().UTC().Truncate(time.Hour), Outcome: outcome,
	})
}

// record counts an outcome, even when the player has hung up already.
func (r *Resolver) record(ctx context.Context, p provider.Name, outcome string) {
	if r.Usage == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.Usage.Record(ctx, p, outcome); err != nil {
		r.warn(ctx, "counting debrid usage failed", "provider", p, "err", err)
	}
}
