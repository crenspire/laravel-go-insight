# Insight

<!-- crenspire:header -->
[![Go Reference](https://pkg.go.dev/badge/github.com/crenspire/laravel-go-insight.svg)](https://pkg.go.dev/github.com/crenspire/laravel-go-insight) ![Laravel Go 0.3](https://img.shields.io/badge/Laravel%20Go-0.3-ff2d20) ![Go 1.27+](https://img.shields.io/badge/go-1.27%2B-00add8) [![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Also available for Laravel Rust: [crenspire/laravel-rust-insight](https://github.com/crenspire/laravel-rust-insight).

<!-- crenspire:docs -->
**Documentation:** [crenspire.github.io/laravel-go-insight](https://crenspire.github.io/laravel-go-insight/)

- [Introduction](#introduction)
- [Installation](#installation)
- [Configuration](#configuration)
    - [Watchers](#watchers)
    - [Authorizing the dashboard](#authorizing-the-dashboard)
- [The dashboard](#the-dashboard)
- [What Insight records](#what-insight-records)
- [Pruning entries](#pruning-entries)
- [Testing](#testing)
- [Limitations](#limitations)
- [Roadmap](#roadmap)

<a name="introduction"></a>
## Introduction

Insight is a lightweight debug dashboard for [Laravel Go](https://go.laravel.com) applications. It records what each request, queued job, console command, and scheduled task did (its queries, log lines, reported errors, cache reads, emails, and outgoing HTTP requests) and shows them on a few server-rendered pages, grouped into a timeline per request.

> [!WARNING]
> Insight targets Laravel Go 0.3, which is a beta. It may break with framework releases until Laravel Go reaches 1.0.

Insight keeps its overhead low: entries collect in memory while the request or job runs and are written in one batch after the response is sent. Requests to the dashboard itself are never recorded.

<a name="installation"></a>
## Installation

Add the module:

```shell
go get github.com/crenspire/laravel-go-insight
```

Then list the package in `bootstrap/app.go`:

```go
import "github.com/crenspire/laravel-go-insight"

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			insight.New(func(cfg *insight.Config) {
				cfg.Gate = insight.Ability(policies.ViewInsight)
			}),
		},
		// ...
	}
}
```

And migrate, which creates the `insight_entries` table:

```shell
go run . migrate
```

The table is created in every environment, even where Insight is off, so every environment keeps the same schema.

<a name="configuration"></a>
## Configuration

Insight reads these variables from your `.env` file:

| Variable | What it sets | Default |
| --- | --- | --- |
| `INSIGHT_ENABLED` | Records entries and serves the dashboard | `true` when `APP_ENV=local`, else `false` |
| `INSIGHT_PATH` | Where the dashboard is served | `/insight` |
| `INSIGHT_SAMPLE_RATE` | The share of requests, jobs, commands, and tasks recorded, from `0` to `1` | `1` |
| `INSIGHT_SLOW_QUERY_MS` | Queries that take at least this long are tagged `slow` (`0` turns it off) | `100` |
| `INSIGHT_N_PLUS_ONE_THRESHOLD` | A select that runs this many times in one batch is tagged `n+1` (`0` turns it off) | `5` |
| `INSIGHT_LOG_LEVEL` | The lowest level of log lines recorded | `debug` |
| `INSIGHT_PRUNE_HOURS` | How many hours `insight:prune` keeps | `24` |
| `INSIGHT_SCHEDULE_PRUNE` | Runs `insight:prune` hourly on the scheduler | `false` |
| `INSIGHT_ASYNC` | Writes each batch in the background after the response | `true` |
| `INSIGHT_IGNORE_PATHS` | Request paths not recorded (`/health*` matches by prefix) | |
| `INSIGHT_IGNORE_COMMANDS` | Commands and scheduled tasks not recorded | `schedule:*,queue:*,migrate*,db:*,list,help,serve` |

Settings without a variable are set in code: `HiddenRequestHeaders` (`Authorization`, `Cookie`, and other credentials by default), `HiddenRequestParameters` (any field whose name contains `password`, `token`, or `secret` is hidden too), `MaxPayloadBytes` (64 KiB), and `MaxEntriesPerBatch` (1000).

```go
insight.New(func(cfg *insight.Config) {
	cfg.HiddenRequestParameters = append(cfg.HiddenRequestParameters, "iban")
})
```

<a name="watchers"></a>
### Watchers

Each kind of entry has a watcher, and every watcher is on unless its variable is `false`:

| Variable | Records |
| --- | --- |
| `INSIGHT_REQUEST_WATCHER` | Requests: method, URI, route, status, duration, headers, payload, response headers and size |
| `INSIGHT_QUERY_WATCHER` | Queries: SQL, duration, `slow` and `n+1` tags |
| `INSIGHT_EXCEPTION_WATCHER` | Reported errors: message, Go type, location, stack for panics |
| `INSIGHT_LOG_WATCHER` | Log lines at or above `INSIGHT_LOG_LEVEL`, with their fields |
| `INSIGHT_JOB_WATCHER` | Each processed job attempt: name, queue, attempt, outcome, duration, error |
| `INSIGHT_MAIL_WATCHER` | Each email sent: mailer, ID, mailable |
| `INSIGHT_NOTIFICATION_WATCHER` | Each SMS sent and Slack message posted |
| `INSIGHT_CLIENT_REQUEST_WATCHER` | Outgoing requests made with `httpclient`: method, URL, status or error, duration |
| `INSIGHT_CACHE_WATCHER` | Cache hits, misses, writes, and removals, with the key and store |
| `INSIGHT_SCHEDULE_WATCHER` | Scheduled task runs: finished, failed, or skipped |
| `INSIGHT_COMMAND_WATCHER` | Console commands: name, exit code, duration |

<a name="authorizing-the-dashboard"></a>
### Authorizing the dashboard

Unless you set `Gate`, only requests in the `local` environment may open the dashboard. To let your administrators in elsewhere, give Insight an [ability](https://go.laravel.com/docs/authorization) with `insight.Ability`:

```go
// policies/insight.go
func ViewInsight(_ context.Context, user *models.User) error {
	return auth.Allow(user.IsAdmin)
}
```

```go
insight.New(func(cfg *insight.Config) {
	cfg.Gate = insight.Ability(policies.ViewInsight)
})
```

The dashboard's routes are in the web group, so `auth.Session[models.User]` in your web middleware authenticates its visitors. `Gate` may also be any `func(ctx context.Context) error`.

To record which user made each request, append `insight.RecordUser` after your authentication middleware:

```go
m.Web.Append(auth.Session[models.User]{}, insight.RecordUser{})
```

<a name="the-dashboard"></a>
## The dashboard

Visit `/insight`. The list shows the latest entries, newest first, with a tab per type and filters for a tag, a status (`500` or `5xx`), and slow queries. Every entry page shows the entry's content and its batch's timeline: the request, then each query, log line, cache read, and job that it ran, with milliseconds since the request began. The "Auto-refresh" link reloads the page every five seconds, without any JavaScript.

The views are `insight::layout`, `insight::index` (an `insight.IndexPage`), and `insight::show` (an `insight.ShowPage`). Override them with `go run . vendor:publish insight index`. The stylesheet is served at `/vendor/insight/insight.css`.

You may read entries in your own code too:

```go
slow, err := insight.Entries(ctx, insight.Filter{Type: insight.TypeQuery, Slow: true})
timeline, err := insight.Batch(ctx, slow[0].BatchID)
```

<a name="what-insight-records"></a>
## What Insight records

Insight hooks into the framework only where Laravel Go lets a package:

- **Requests** — a global middleware, `insight.Watch`, prepended to the global stack, gives each request a batch.
- **Queries, cache, mail, SMS and Slack, outgoing requests, commands, reported errors, and logs** — a log handler registered with `app.LogHandler` reads the lines Laravel writes for each of them (`query`, `cache hit`, `mail sent`, `GET https://… 200`, `command finished`, the error handler's line, …). Insight asks for `debug` lines even when `LOG_LEVEL` is higher, and passes on only the lines your channels want.
- **Jobs** — a listener of `queue.JobProcessed`, which also closes the job's batch.
- **Scheduled tasks** — listeners of `schedule.TaskStarting`, `TaskFinished`, and `TaskSkipped`.

Entries are written when the request's response is ready (in the background), when a job attempt or task finishes, and when a command finishes. A tick, `insight:flush`, writes every five seconds whatever batches never finished.

To keep work out of Insight, run it with `insight.WithoutRecording(ctx)`.

<a name="pruning-entries"></a>
## Pruning entries

```shell
go run . insight:prune            # keeps INSIGHT_PRUNE_HOURS
go run . insight:prune --hours=48
```

Set `INSIGHT_SCHEDULE_PRUNE=true` to run it every hour on your scheduler.

<a name="testing"></a>
## Testing

Insight is off in tests unless you set `INSIGHT_ENABLED=true`. When a test checks entries, turn `Async` off, so a request's entries are written before the request returns:

```go
insight.New(func(cfg *insight.Config) { cfg.Async = false })
```

`laraveltest.RefreshDatabase` opens the test database with `laravel.Options.Logger`, which Laravel doesn't pass through package log handlers, so queries in tests reach Insight only if you wrap that logger with `LogHandler`:

```go
ins := insight.New(func(cfg *insight.Config) { cfg.Async = false })
laraveltest.New(t, laravel.Options{
	Packages: []laravel.Package{ins},
	Logger:   slog.New(ins.LogHandler(slog.NewTextHandler(t.Output(), nil))),
}, laraveltest.RefreshDatabase)
```

Your application's own database connection uses the application's logger, so in production Insight sees its queries without this.

Run the package's own tests with `go mod tidy && go test ./...`.

<a name="limitations"></a>
## Limitations

Laravel Go 0.3 doesn't let a package see everything, so Insight doesn't record:

- **Query bindings.** Laravel leaves bound values out of its query log line and `db.ExecutedQuery` on purpose. Insight's `bindings` is always `null`. Failed queries appear only as the error they cause.
- **Dispatched jobs.** There's no event when a job is dispatched, so Insight records attempts that workers process. Jobs on the `sync` connection dispatch no `JobProcessed`, so their queries and lines join the request that ran them, or are written by the flush tick a minute later.
- **Notifications** other than email, SMS, and Slack, and the recipients or subject of any email.
- **Log lines of `slog.Default()` in tests.** `laraveltest` doesn't make the application's logger the default, so in tests only Laravel's own lines are recorded.
- **Request bodies over `MaxPayloadBytes`, multipart bodies, and response bodies.**
- While Insight is on and you export traces, `debug` log lines become span events too, since Insight turns them on.

<a name="roadmap"></a>
## Roadmap

- A separate database connection for entries.
- Model events and dispatched events, through a listener of every event.
- Retrying writes that fail, and a "clear all" button.

## More packages

This package is one of crenspire's community packages for Laravel Go. See them all at [github.com/crenspire](https://github.com/crenspire).

## License

MIT. See [LICENSE](LICENSE).
