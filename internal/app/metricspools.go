package app

import (
	"context"
	"database/sql"

	"github.com/junioryono/billet/internal/metrics"
	"github.com/junioryono/billet/internal/state"
)

// The ledger's connection pools, read from database/sql at every scrape.
const (
	familyPoolWaits  = "billet_ledger_pool_wait_count"
	familyPoolWaited = "billet_ledger_pool_wait_seconds"
	familyPoolInUse  = "billet_ledger_pool_in_use"
	familyPoolOpen   = "billet_ledger_pool_open"
	poolLabelReader  = "reader"
	poolLabelWriter  = "writer"
)

var ledgerPoolFamilies = []metrics.Family{
	{Name: familyPoolWaits, Labels: []string{"pool"},
		Help: "How many times something asking the ledger had to wait for a connection of the pool, since the " +
			"process started: the reader pool every read goes through, or the writer's one connection. A count " +
			"that climbs in a burst of jobs is reads queueing for the reader pool."},
	{Name: familyPoolWaited, Labels: []string{"pool"},
		Help: "How long those waits for a connection of the pool took in all, in seconds, since the process " +
			"started."},
	{Name: familyPoolInUse, Labels: []string{"pool"},
		Help: "The pool's connections lent out at the scrape."},
	{Name: familyPoolOpen, Labels: []string{"pool"},
		Help: "The pool's connections open at the scrape, lent out or idle."},
}

// ledgerPoolStats is what the ledger's pools say of themselves.
type ledgerPoolStats interface {
	PoolStats() state.Pools
}

// LedgerPoolMetrics is how the control plane's ledger lends its connections: a source of
// its own, which reads no ledger and so answers while the ledger's own gauges cannot be
// read, which is when a reader pool that queues is the question (#1772).
func (cp *ControlPlane) LedgerPoolMetrics() MetricsSource {
	return ledgerPoolSource(cp.db)
}

func ledgerPoolSource(pools ledgerPoolStats) MetricsSource {
	return MetricsSource{
		name:     "ledger_pools",
		families: ledgerPoolFamilies,
		read: func(context.Context) (metrics.Snapshot, error) {
			stats := pools.PoolStats()
			snap := metrics.Snapshot{}

			for _, p := range []struct {
				label string
				stats sql.DBStats
			}{{poolLabelReader, stats.Reader}, {poolLabelWriter, stats.Writer}} {
				for family, value := range map[string]float64{
					familyPoolWaits:  float64(p.stats.WaitCount),
					familyPoolWaited: p.stats.WaitDuration.Seconds(),
					familyPoolInUse:  float64(p.stats.InUse),
					familyPoolOpen:   float64(p.stats.OpenConnections),
				} {
					snap[family] = append(snap[family], metrics.Sample{Labels: []string{p.label}, Value: value})
				}
			}

			return snap, nil
		},
	}
}
