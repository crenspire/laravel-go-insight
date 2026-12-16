package insight

import (
	"context"
	"flag"
	"time"

	"go.laravel.com/console"
	"go.laravel.com/date"
	"go.laravel.com/db"
)

// PruneCommand deletes old entries. It is insight:prune:
//
//	laravel insight:prune
//	laravel insight:prune --hours=48
type PruneCommand struct {
	insight *Insight
	hours   int
}

// Name returns insight:prune.
func (*PruneCommand) Name() string { return "insight:prune" }

// Description returns the command's summary.
func (*PruneCommand) Description() string {
	return "Delete Insight entries older than the retention period"
}

// Flags declares --hours.
func (c *PruneCommand) Flags(flags *flag.FlagSet) {
	flags.IntVar(&c.hours, "hours", c.insight.cfg.PruneHours, "Delete entries older than this many `hours` (INSIGHT_PRUNE_HOURS)")
}

// Run deletes the entries.
func (c *PruneCommand) Run(ctx context.Context, cmd *console.Console) error {
	if c.hours < 1 {
		return console.Usagef("`--hours` must be 1 or more, not %d", c.hours)
	}
	deleted, err := Prune(ctx, time.Duration(c.hours)*time.Hour)
	if err != nil {
		return err
	}
	cmd.Successf("Deleted %d Insight entries older than %d hours.", deleted, c.hours)

	return nil
}

// Prune deletes the entries recorded more than age ago and returns how many
// it deleted.
func Prune(ctx context.Context, age time.Duration) (int64, error) {
	cutoff := date.Now(ctx).UTC().Add(-age)

	return db.Table(Table).WhereLt("created_at", cutoff).Delete(WithoutRecording(ctx))
}
