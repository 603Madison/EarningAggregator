package reconcile

import (
	"context"
	"errors"
	"time"

	"github.com/603madison/earningaggregator/internal/provider"
	"github.com/603madison/earningaggregator/internal/store"
)

// earningsEvery is how often providers are asked for earnings.
const earningsEvery = 5 * time.Minute

// refreshEarnings asks every provider whose account has accepted terms for
// its earnings, at most every earningsEvery. The result is the sum of
// TodayUSD, or nil when any provider cannot report earnings or none did.
// Any other error skips that provider for this round.
func (r *Reconciler) refreshEarnings(ctx context.Context, now time.Time, accts map[string]store.Account) {
	if !r.earnedAt.IsZero() && now.Sub(r.earnedAt) < earningsEvery {
		return
	}
	r.earnedAt = now
	var (
		sum         float64
		got         bool
		unsupported bool
	)
	for _, p := range r.d.Providers.All() {
		acct, ok := accts[p.ID()]
		if !ok || acct.TermsAcceptedAt == nil {
			continue
		}
		e, err := p.Earnings(ctx, acct)
		switch {
		case errors.Is(err, provider.ErrNotSupported):
			unsupported = true
		case err != nil:
			r.logf("earnings: %s: %s", p.ID(), r.redact(err.Error()))
		default:
			sum += e.TodayUSD
			got = true
		}
	}
	if unsupported || !got {
		r.earnings = nil
		return
	}
	r.earnings = &EarningsStatus{TodayUSD: sum}
}
