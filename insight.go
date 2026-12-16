// Package insight is a lightweight debug dashboard for Laravel Go
// applications. It records what each request, queued job, console command,
// and scheduled task did (its queries, log lines, reported errors, cache
// reads, emails, and outgoing HTTP requests) into the insight_entries table,
// and serves pages under /insight that list the entries and show each
// request's timeline.
//
// Install it by listing it in laravel.Options.Packages:
//
//	Packages: []laravel.Package{
//		insight.New(func(cfg *insight.Config) {
//			cfg.Gate = insight.Ability(abilities.ViewInsight)
//		}),
//	},
//
// Insight is on when INSIGHT_ENABLED is true, which it is by default only
// while APP_ENV is local.
package insight

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/schedule"

	"github.com/crenspire/laravel-go-insight/migrations"
)

//go:embed views
var views embed.FS

//go:embed public
var public embed.FS

// Table is the table Insight stores its entries in.
const Table = "insight_entries"

// Watchers turns each kind of entry on or off. Every watcher is on unless its
// variable is set to false.
type Watchers struct {
	// Requests records each incoming HTTP request. INSIGHT_REQUEST_WATCHER.
	Requests bool
	// Queries records each database query. INSIGHT_QUERY_WATCHER.
	Queries bool
	// Exceptions records each reported error. INSIGHT_EXCEPTION_WATCHER.
	Exceptions bool
	// Logs records log lines at or above Config.LogLevel. INSIGHT_LOG_WATCHER.
	Logs bool
	// Jobs records each processed queued job attempt. INSIGHT_JOB_WATCHER.
	Jobs bool
	// Mail records each email a mailer sent. INSIGHT_MAIL_WATCHER.
	Mail bool
	// Notifications records each SMS sent and Slack message posted.
	// INSIGHT_NOTIFICATION_WATCHER.
	Notifications bool
	// ClientRequests records each outgoing HTTP request made with the
	// framework's HTTP client. INSIGHT_CLIENT_REQUEST_WATCHER.
	ClientRequests bool
	// Cache records each cache hit, miss, write, and removal.
	// INSIGHT_CACHE_WATCHER.
	Cache bool
	// Schedule records each scheduled task run. INSIGHT_SCHEDULE_WATCHER.
	Schedule bool
	// Commands records each console command. INSIGHT_COMMAND_WATCHER.
	Commands bool
}

// Config is the package's settings.
type Config struct {
	// Enabled turns recording and the dashboard on. INSIGHT_ENABLED sets it,
	// and it is on unless set only while APP_ENV is local.
	Enabled bool
	// Path is where the dashboard is served. INSIGHT_PATH sets it, and it is
	// /insight unless set. Requests under it are never recorded.
	Path string
	// SampleRate is the share of requests, jobs, commands, and tasks that are
	// recorded, from 0 to 1. INSIGHT_SAMPLE_RATE sets it, and it is 1 unless
	// set.
	SampleRate float64
	// SlowQueryMS marks queries that take at least this many milliseconds as
	// slow. INSIGHT_SLOW_QUERY_MS sets it, and it is 100 unless set.
	SlowQueryMS int
	// NPlusOneThreshold flags a select that runs at least this many times in
	// one batch as a likely N+1 query. INSIGHT_N_PLUS_ONE_THRESHOLD sets it,
	// and it is 5 unless set. 0 turns the hint off.
	NPlusOneThreshold int
	// LogLevel is the lowest level of the log lines that the log watcher
	// records: debug, info, warning, or error. INSIGHT_LOG_LEVEL sets it, and
	// it is debug unless set.
	LogLevel slog.Level
	// PruneHours is how many hours of entries insight:prune keeps when it
	// runs without --hours. INSIGHT_PRUNE_HOURS sets it, and it is 24 unless
	// set.
	PruneHours int
	// SchedulePrune runs insight:prune every hour on the application's
	// scheduler. INSIGHT_SCHEDULE_PRUNE sets it, and it is off unless set.
	SchedulePrune bool
	// Async writes each batch after the response is sent, in the background,
	// rather than before. INSIGHT_ASYNC sets it, and it is on unless set.
	// Turn it off in tests, so a request's entries exist when it returns.
	Async bool
	// Watchers turns each kind of entry on or off.
	Watchers Watchers
	// IgnorePaths are request paths that aren't recorded, besides Path and
	// Insight's assets. A path ending in * matches every path it starts.
	// INSIGHT_IGNORE_PATHS sets them, separated by commas.
	IgnorePaths []string
	// IgnoreCommands are console commands, and scheduled tasks, that aren't
	// recorded. A name ending in * matches every name it starts. Insight's
	// own commands are never recorded. INSIGHT_IGNORE_COMMANDS sets them,
	// separated by commas, and they are the scheduler's and queue's own
	// commands, migrate*, and list unless set.
	IgnoreCommands []string
	// HiddenRequestHeaders are headers whose values are replaced by
	// ******** in recorded requests and responses, matched without regard to
	// case. Set them in code.
	HiddenRequestHeaders []string
	// HiddenRequestParameters are payload and query string fields whose
	// values are replaced by ********. Any field whose name contains
	// password, token, or secret is hidden too. Set them in code.
	HiddenRequestParameters []string
	// MaxPayloadBytes is how much of a request's body is read to record its
	// payload. Set it in code; it is 64 KiB unless set.
	MaxPayloadBytes int
	// MaxEntriesPerBatch caps the entries one request, job, command, or task
	// records, so a loop can't fill memory. Set it in code; it is 1000
	// unless set.
	MaxEntriesPerBatch int
	// Gate decides who may open the dashboard. Set it in code, such as with
	// [Ability]. Unless set, only requests in the local environment may.
	Gate func(ctx context.Context) error
}

// Insight is the package. Install it with laravel.Options.Packages.
type Insight struct {
	configure []func(cfg *Config)
	cfg       Config
	env       config.Environment
	rec       *recorder
}

// New returns the package. Each configure function changes the settings that
// the package read from the environment:
//
//	insight.New(func(cfg *insight.Config) {
//		cfg.Gate = insight.Ability(abilities.ViewInsight)
//	})
func New(configure ...func(cfg *Config)) *Insight {
	return &Insight{configure: configure}
}

// Register installs the package in an application.
func (i *Insight) Register(app *laravel.Registrar) error {
	env := app.Env()
	appEnv := app.Config().App.Env
	cfg := Config{
		Enabled:           env.Bool("INSIGHT_ENABLED", appEnv == config.Local),
		Path:              env.String("INSIGHT_PATH", "/insight"),
		SampleRate:        env.Value("INSIGHT_SAMPLE_RATE", 1.0, parseRate),
		SlowQueryMS:       env.Int("INSIGHT_SLOW_QUERY_MS", 100),
		NPlusOneThreshold: env.Int("INSIGHT_N_PLUS_ONE_THRESHOLD", 5),
		LogLevel:          env.Value("INSIGHT_LOG_LEVEL", slog.LevelDebug, parseLevel),
		PruneHours:        env.Int("INSIGHT_PRUNE_HOURS", 24),
		SchedulePrune:     env.Bool("INSIGHT_SCHEDULE_PRUNE", false),
		Async:             env.Bool("INSIGHT_ASYNC", true),
		Watchers: Watchers{
			Requests:       env.Bool("INSIGHT_REQUEST_WATCHER", true),
			Queries:        env.Bool("INSIGHT_QUERY_WATCHER", true),
			Exceptions:     env.Bool("INSIGHT_EXCEPTION_WATCHER", true),
			Logs:           env.Bool("INSIGHT_LOG_WATCHER", true),
			Jobs:           env.Bool("INSIGHT_JOB_WATCHER", true),
			Mail:           env.Bool("INSIGHT_MAIL_WATCHER", true),
			Notifications:  env.Bool("INSIGHT_NOTIFICATION_WATCHER", true),
			ClientRequests: env.Bool("INSIGHT_CLIENT_REQUEST_WATCHER", true),
			Cache:          env.Bool("INSIGHT_CACHE_WATCHER", true),
			Schedule:       env.Bool("INSIGHT_SCHEDULE_WATCHER", true),
			Commands:       env.Bool("INSIGHT_COMMAND_WATCHER", true),
		},
		IgnorePaths:    env.List("INSIGHT_IGNORE_PATHS"),
		IgnoreCommands: env.List("INSIGHT_IGNORE_COMMANDS"),
		HiddenRequestHeaders: []string{
			"authorization", "proxy-authorization", "cookie", "set-cookie",
			"x-csrf-token", "x-xsrf-token", "x-api-key",
		},
		HiddenRequestParameters: []string{
			"password", "password_confirmation", "current_password", "_token",
			"token", "api_key", "secret", "card_number", "cvc", "cvv",
		},
		MaxPayloadBytes:    64 << 10,
		MaxEntriesPerBatch: 1000,
	}
	if len(cfg.IgnoreCommands) == 0 {
		cfg.IgnoreCommands = []string{
			"schedule:*", "queue:*", "migrate*", "db:*", "list", "help", "serve",
		}
	}
	for _, change := range i.configure {
		change(&cfg)
	}
	cfg.Path = "/" + strings.Trim(cfg.Path, "/")
	if err := cfg.check(); err != nil {
		return err
	}
	i.cfg = cfg
	i.env = appEnv
	i.rec = newRecorder(i)

	// The table and the prune command exist in every environment, so the
	// schema stays the same and old entries can be pruned after Insight is
	// turned off.
	app.Services(i)
	app.Migrations(migrations.All...)
	app.Commands(&PruneCommand{insight: i})
	if cfg.SchedulePrune {
		app.Schedule(func(ctx context.Context, s *schedule.Schedule) {
			s.Command("insight:prune").Hourly()
		})
	}
	if !cfg.Enabled {
		return nil
	}

	viewFiles, err := fs.Sub(views, "views")
	if err != nil {
		return err
	}
	app.Views("insight", viewFiles)
	assetFiles, err := fs.Sub(public, "public")
	if err != nil {
		return err
	}
	app.Assets("insight", assetFiles)
	app.Web(i.routes)
	app.Middleware(func(m *laravel.Middleware) {
		m.Global.Prepend(Watch{insight: i})
	})
	app.LogHandler(i.wrapLogHandler)
	app.Listeners(i.listeners()...)
	app.Ticks(laravel.Tick{
		Name:          "insight:flush",
		Every:         5 * time.Second,
		RunOnShutdown: true,
		Run:           i.flushStale,
	})

	return nil
}

// check returns a descriptive error for each setting that can't work.
func (cfg Config) check() error {
	var errs []error
	if cfg.Path == "/" {
		errs = append(errs, errors.New("insight: the dashboard can't be served at /: set INSIGHT_PATH to a path such as /insight"))
	}
	if cfg.SampleRate < 0 || cfg.SampleRate > 1 {
		errs = append(errs, fmt.Errorf("insight: the sample rate %v isn't between 0 and 1: set INSIGHT_SAMPLE_RATE to a share such as 0.25", cfg.SampleRate))
	}
	if cfg.SlowQueryMS < 0 {
		errs = append(errs, fmt.Errorf("insight: a query can't be slow after %d milliseconds: set INSIGHT_SLOW_QUERY_MS to 0 or more", cfg.SlowQueryMS))
	}
	if cfg.NPlusOneThreshold < 0 || cfg.NPlusOneThreshold == 1 {
		errs = append(errs, fmt.Errorf("insight: the N+1 threshold %d would flag every query: set INSIGHT_N_PLUS_ONE_THRESHOLD to 2 or more, or 0 to turn the hint off", cfg.NPlusOneThreshold))
	}
	if cfg.PruneHours < 1 {
		errs = append(errs, fmt.Errorf("insight: entries can't be kept for %d hours: set INSIGHT_PRUNE_HOURS to 1 or more", cfg.PruneHours))
	}
	if cfg.MaxEntriesPerBatch < 1 {
		errs = append(errs, errors.New("insight: Config.MaxEntriesPerBatch must be 1 or more"))
	}

	return errors.Join(errs...)
}

// Config returns the settings the package registered with.
func (i *Insight) Config() Config {
	return i.cfg
}

// From returns the Insight that ctx's application installed. It panics if
// the application didn't list the package in laravel.Options.Packages.
func From(ctx context.Context) *Insight {
	return laravel.ServicesOf[*Insight](ctx)
}

// sampled reports whether a new batch is recorded, by Config.SampleRate.
func (i *Insight) sampled() bool {
	switch {
	case i.cfg.SampleRate >= 1:
		return true
	case i.cfg.SampleRate <= 0:
		return false
	}

	return rand.Float64() < i.cfg.SampleRate
}

// parseRate reads INSIGHT_SAMPLE_RATE.
func parseRate(value string) (float64, error) {
	rate, err := strconv.ParseFloat(value, 64)
	if err != nil || rate < 0 || rate > 1 {
		return 0, errors.New("isn't a number from 0 to 1")
	}

	return rate, nil
}

// parseLevel reads INSIGHT_LOG_LEVEL.
func parseLevel(value string) (slog.Level, error) {
	switch strings.ToLower(value) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}

	return 0, errors.New("isn't debug, info, warning, or error")
}

// matches reports whether name is one of patterns, where a pattern ending in
// * matches every name it starts.
func matches(name string, patterns []string) bool {
	for _, pattern := range patterns {
		if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		} else if name == pattern {
			return true
		}
	}

	return false
}
