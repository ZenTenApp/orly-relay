package app

import (
	"context"
	"time"

	"git.smesh.lol/orly/pkg/database"
	"git.smesh.lol/orly/pkg/lol/log"
)

const retentionSweepInterval = 10 * time.Minute

// startRetentionSweep purges events past their policy.json "retention" window.
// It runs separately from the NIP-40 expiration sweep, re-reading the policy
// every cycle so hot-reloaded retention values apply at the next sweep.
func (l *Server) startRetentionSweep(ctx context.Context, db database.Database) {
	if l.policyManager == nil || !l.policyManager.IsEnabled() {
		log.W.F("retention: policy disabled (ORLY_POLICY_ENABLED), event retention sweep inactive")
		return
	}
	bdb, ok := db.(*database.D)
	if !ok {
		if l.policyManager.RetentionSnapshot() != nil {
			log.W.F("retention: configured in policy but not supported by this database backend")
		}
		return
	}
	go func() {
		t := time.NewTicker(retentionSweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			r := l.policyManager.RetentionSnapshot()
			if r == nil {
				continue
			}
			now := time.Now().Unix()
			st := bdb.DeleteOlderThan(ctx, func(kind uint16) int64 {
				return r.Cutoff(kind, now)
			}, time.Now().Add(retentionSweepInterval-time.Minute))
			if st.Deleted > 0 || st.Failed > 0 || st.Remaining > 0 {
				log.I.F("retention: deleted %d, failed %d, %d remaining deferred, took %v",
					st.Deleted, st.Failed, st.Remaining, st.Elapsed.Round(time.Millisecond))
			}
		}
	}()
}
