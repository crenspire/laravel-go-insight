// Package migrations creates the insight_entries table.
package migrations

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

// All are the package's migrations, which insight registers.
var All = []db.Migration{
	{Name: "2026_12_15_000001_create_insight_entries_table", Run: createInsightEntriesTable},
}

func createInsightEntriesTable(ctx context.Context) error {
	return schema.Create(ctx, "insight_entries", func(table *schema.Blueprint) {
		table.ID()
		table.UUID("uuid").Unique()
		table.UUID("batch_id").Index()
		table.String("type").Length(32)
		table.String("family_hash").Length(64).Nullable().Index()
		table.LongText("content")
		table.Text("tags")
		table.Timestamp("created_at").Index()

		table.Index("type", "id")
	})
}
