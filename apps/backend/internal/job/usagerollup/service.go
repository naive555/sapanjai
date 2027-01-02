// Package usagerollup folds usage_events into monthly usage_rollups,
// cross-checks the count against audit_logs, and prunes old events.
//
// A rollup is recomputed from raw events and overwrites the stored row, so
// recomputing a month the prune has already touched would replace a complete
// count with a partial one. Run therefore rolls up before it prunes, and only
// recomputes months that began at or after the prune cutoff (rollupSince).
//
// Months are UTC, matching the max_tool_calls_per_month window. See
// docs/12-billing-and-metering.md.
package usagerollup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sapanjai/backend/internal/infra/database"
	"github.com/sapanjai/backend/internal/infra/database/db"
	"github.com/sapanjai/backend/internal/worker"
)

var (
	_ rollupStore = (*database.Store)(nil)
	_ worker.Job  = (*Job)(nil)
)

// rollupLookbackMonths is how many calendar months, current one included, a
// run recomputes at most. More than one lets a run catch up after an outage.
// It is not a safety bound against the prune; rollupSince's clamp is.
const rollupLookbackMonths = 3

// maxPruneBatches caps one run's prune so a large backlog cannot hold the job
// lock indefinitely; the remainder drains on later runs.
const maxPruneBatches = 100

// rollupStore is the subset of *database.Store this job needs, narrowed so
// unit tests can hand-mock it.
type rollupStore interface {
	RollupUsageEvents(ctx context.Context, since time.Time) (int64, error)
	CountUsageEventsSince(ctx context.Context, since time.Time) (int64, error)
	CountAuditLogsToolCalledSince(ctx context.Context, since time.Time) (int64, error)
	PruneUsageEvents(ctx context.Context, arg db.PruneUsageEventsParams) (int64, error)
}

// Job is the usage-rollup worker job.
type Job struct {
	store     rollupStore
	log       *slog.Logger
	interval  time.Duration
	retention time.Duration
	batchSize int32

	// now is the clock, swapped in tests.
	now func() time.Time
}

// New builds the usage-rollup job.
func New(store rollupStore, log *slog.Logger, interval, retention time.Duration, batchSize int) *Job {
	return &Job{
		store:     store,
		log:       log,
		interval:  interval,
		retention: retention,
		batchSize: int32(batchSize),
		now:       time.Now,
	}
}

func (j *Job) Name() string            { return "usage-rollup" }
func (j *Job) Interval() time.Duration { return j.interval }

// Run rolls up, cross-checks, then prunes. The order matters: see the package
// doc.
func (j *Job) Run(ctx context.Context) (worker.Result, error) {
	if err := ctx.Err(); err != nil {
		return worker.Result{}, err
	}

	since := rollupSince(j.now(), j.retention)

	rolledUp, err := j.store.RollupUsageEvents(ctx, since)
	if err != nil {
		return worker.Result{}, fmt.Errorf("rollup usage events: %w", err)
	}

	attrs := []any{"rolled_up", rolledUp, "since", since}
	attrs = append(attrs, j.checkDrift(ctx, since)...)

	pruned, batches, drained, err := j.prune(ctx)
	attrs = append(attrs, "pruned", pruned, "prune_batches", batches, "prune_drained", drained)
	if err != nil {
		// The rollup already committed, so still report its count.
		return worker.Result{Affected: rolledUp, Attrs: attrs}, err
	}

	return worker.Result{Affected: rolledUp, Attrs: attrs}, nil
}

// checkDrift compares the usage_events count with audit_logs' mcp.tool.called
// count since the given time. The two are written independently and either can
// drop a write, so small drift is expected: warn, not error. A failed count is
// logged and swallowed, because a diagnostic must not stop the prune.
func (j *Job) checkDrift(ctx context.Context, since time.Time) []any {
	usageCount, usageErr := j.store.CountUsageEventsSince(ctx, since)
	auditCount, auditErr := j.store.CountAuditLogsToolCalledSince(ctx, since)
	if usageErr != nil || auditErr != nil {
		j.log.WarnContext(ctx, "usage rollup: drift cross-check unavailable",
			"error", errors.Join(usageErr, auditErr))
		return []any{"drift_error", true}
	}

	drift := auditCount - usageCount
	if drift != 0 {
		j.log.WarnContext(ctx, "usage rollup: usage_events/audit_logs drift detected",
			"usage_count", usageCount, "audit_count", auditCount, "drift", drift, "since", since)
	} else {
		j.log.InfoContext(ctx, "usage rollup: no drift between usage_events and audit_logs",
			"usage_count", usageCount, "audit_count", auditCount, "since", since)
	}

	return []any{"usage_count", usageCount, "audit_count", auditCount, "drift", drift}
}

// prune deletes usage_events rows older than retention in batches, so an
// aborted sweep keeps whatever it already deleted.
func (j *Job) prune(ctx context.Context) (total int64, batches int, drained bool, err error) {
	params := db.PruneUsageEventsParams{
		RetentionSeconds: int32(j.retention.Seconds()),
		BatchSize:        j.batchSize,
	}

	for batches < maxPruneBatches {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return total, batches, false, ctxErr
		}

		deleted, err := j.store.PruneUsageEvents(ctx, params)
		if err != nil {
			return total, batches, false, fmt.Errorf("prune usage events: %w", err)
		}

		total += deleted
		batches++

		if deleted < int64(j.batchSize) {
			return total, batches, true, nil
		}
	}

	j.log.WarnContext(ctx, "usage rollup: prune hit batch cap, remainder deferred to next run",
		"deleted", total, "batches", batches)
	return total, batches, false, nil
}

// rollupSince returns the UTC month start Run recomputes from:
// rollupLookbackMonths back, clamped to the first month that began at or
// after the prune cutoff. Without the clamp, a 3-month lookback (up to 92
// days) overshoots even the default 90-day retention and overwrites complete
// rollups with partial ones.
func rollupSince(now time.Time, retention time.Duration) time.Time {
	now = now.UTC()
	currentMonthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	lookback := currentMonthStart.AddDate(0, -(rollupLookbackMonths - 1), 0)

	// Everything before now-retention may be pruned, so a cutoff landing
	// mid-month means that month is already partial: start at the next one.
	cutoff := now.Add(-retention)
	cutoffMonthStart := time.Date(cutoff.Year(), cutoff.Month(), 1, 0, 0, 0, 0, time.UTC)
	floor := cutoffMonthStart
	if cutoff.After(cutoffMonthStart) {
		floor = cutoffMonthStart.AddDate(0, 1, 0)
	}

	if lookback.Before(floor) {
		return floor
	}
	return lookback
}
