package insight_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/schema"
	"go.laravel.com/web"

	"github.com/crenspire/laravel-go-insight"
)

// testConfig writes each batch before the response returns, and lets every
// visitor open the dashboard.
func testConfig(cfg *insight.Config) {
	cfg.Async = false
	cfg.Gate = func(context.Context) error { return nil }
}

func newApp(t testing.TB, with ...laraveltest.Option) *laraveltest.Client {
	t.Helper()

	return newAppWith(t, testConfig, with...)
}

// newAppWith builds the test application with Insight configured by
// configure.
func newAppWith(t testing.TB, configure func(cfg *insight.Config), with ...laraveltest.Option) *laraveltest.Client {
	t.Helper()

	with = append([]laraveltest.Option{
		laraveltest.Env(map[string]string{
			"DATABASE_URL":    "sqlite::memory:",
			"INSIGHT_ENABLED": "true",
		}),
		laraveltest.RefreshDatabase,
	}, with...)

	// laraveltest opens the test database with Options.Logger, which Laravel
	// doesn't wrap with package log handlers, so Insight observes it here.
	ins := insight.New(configure)

	return laraveltest.New(t, laravel.Options{
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{ins},
		Logger:   slog.New(ins.LogHandler(web.LogHandler(slog.NewTextHandler(t.Output(), nil)))),
		Migrations: []db.Migration{
			{Name: "0001_01_01_000000_create_test_tables", Run: createTables},
		},
		Routes:   laravel.Routes{API: apiRoutes},
		Commands: []laravel.Command{reportCommand{}},
	}, with...)
}

func createTables(ctx context.Context) error {
	return schema.Create(ctx, "products", func(table *schema.Blueprint) {
		table.ID()
		table.String("name")
	})
}

// apiRoutes are the test application's routes, under /api.
func apiRoutes(route *routing.Router, _ *config.Config) {
	route.Post("/orders", func(r *web.Request) *web.Response {
		slog.InfoContext(r, "Order placed.", "order", 7)

		return web.Created(map[string]any{"id": 7})
	})
	route.Get("/products", func(r *web.Request) *web.Response {
		for range 6 {
			if _, err := db.Table("products").WhereEq("id", 1).Get[map[string]any](r); err != nil {
				return web.Fail(err)
			}
		}

		return web.JSON([]string{})
	})
	route.Get("/boom", func(r *web.Request) *web.Response {
		return web.Fail(errors.New("the payment gateway timed out"))
	})
}

func entries(t testing.TB, ctx context.Context, filter insight.Filter) []insight.Entry {
	t.Helper()

	found, err := insight.Entries(ctx, filter)
	must(t, err)

	return found
}

func must(t testing.TB, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func equal[T comparable](t testing.TB, what string, got, want T) {
	t.Helper()

	if got != want {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

// reportCommand is the test application's orders:report command.
type reportCommand struct{}

func (reportCommand) Name() string        { return "orders:report" }
func (reportCommand) Description() string { return "Build the orders report" }

func (reportCommand) Run(ctx context.Context, _ *console.Console) error {
	slog.InfoContext(ctx, "Report built.", "orders", 3)

	return nil
}
