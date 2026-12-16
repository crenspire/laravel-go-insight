package insight

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"

	"go.laravel.com/db"
)

// newObserved returns an Insight with every watcher on, the logger whose
// records it observes, and a request batch to log into.
func newObserved(t *testing.T) (*Insight, *slog.Logger, *batch) {
	t.Helper()

	i := &Insight{cfg: Config{
		Enabled:            true,
		SampleRate:         1,
		SlowQueryMS:        100,
		NPlusOneThreshold:  3,
		LogLevel:           slog.LevelDebug,
		MaxEntriesPerBatch: 1000,
		Watchers: Watchers{
			Requests: true, Queries: true, Exceptions: true, Logs: true, Jobs: true, Mail: true,
			Notifications: true, ClientRequests: true, Cache: true, Schedule: true, Commands: true,
		},
	}}
	i.rec = newRecorder(i)

	return i, slog.New(i.wrapLogHandler(slog.DiscardHandler)), i.rec.newBatch()
}

func types(b *batch) []string {
	var out []string
	for _, e := range b.entries {
		out = append(out, e.typ)
	}

	return out
}

func TestFrameworkLinesBecomeEntries(t *testing.T) {
	_, logger, b := newObserved(t)
	ctx := withBatch(context.Background(), b)

	logger.DebugContext(ctx, "query", "sql", "select * from users where id = ?", "duration_ms", 250.5, "dialect", "sqlite")
	logger.DebugContext(ctx, "cache missed", "store", "memory", "key", "settings")
	logger.DebugContext(ctx, "mail sent", "mailer", "log", "id", "m1", "mailable", "Welcome")
	logger.DebugContext(ctx, "SMS sent", "sender", "log", "id", "s1")
	logger.DebugContext(ctx, "GET https://api.example.com/rates 503", "status", 503, "duration_ms", 12.0)
	logger.ErrorContext(ctx, "boom", "method", "GET", "path", "/", "location", "/app/x.go:3", "type", "*errors.errorString")
	logger.InfoContext(ctx, "Order placed.", "order", 7)

	want := []string{TypeQuery, TypeCache, TypeMail, TypeNotification, TypeClientRequest, TypeException, TypeLog}
	if got := types(b); !slices.Equal(got, want) {
		t.Fatalf("got entries %v, want %v", got, want)
	}
	query := b.entries[0]
	if query.content["slow"] != true || !slices.Contains(query.tags, "slow") {
		t.Errorf("got query %v %v, want it slow", query.content, query.tags)
	}
	client := b.entries[4]
	if client.content["url"] != "https://api.example.com/rates" || !slices.Contains(client.tags, "status:5xx") {
		t.Errorf("got outgoing request %v %v", client.content, client.tags)
	}
	log := b.entries[6]
	if log.content["context"].(map[string]any)["order"] != int64(7) {
		t.Errorf("got log context %v, want the order", log.content["context"])
	}
}

func TestRepeatedSelectsAreMarked(t *testing.T) {
	i, logger, b := newObserved(t)
	ctx := withBatch(context.Background(), b)

	for range 3 {
		logger.DebugContext(ctx, "query", "sql", "select * from posts where user_id = ?", "duration_ms", 1.0)
	}
	logger.DebugContext(ctx, "query", "sql", "select * from users", "duration_ms", 1.0)
	i.rec.complete(b)

	var flagged int
	for _, e := range i.rec.ready {
		if e.content["n_plus_one"] == true {
			flagged++
		}
	}
	if flagged != 3 {
		t.Errorf("got %d queries flagged, want 3", flagged)
	}
}

func TestLinesOfJobsAndCommandsJoinTheirBatches(t *testing.T) {
	i, logger, _ := newObserved(t)
	var written int
	i.rec.insert = func(_ context.Context, rows []db.Values) error {
		written += len(rows)
		return nil
	}

	logger.InfoContext(context.Background(), "Charged.", "job", "ChargeCard", "job_id", "j1")
	logger.InfoContext(context.Background(), "Built.", "command", "reports:build")
	logger.DebugContext(context.Background(), "command finished", "command", "reports:build", "exit_code", 0, "duration_ms", 5.0)
	logger.InfoContext(context.Background(), "Tick.", "tick", "flags:refresh")
	logger.InfoContext(context.Background(), "Unrelated.")

	job := i.rec.open["job:j1"]
	if job == nil || len(job.entries) != 1 {
		t.Fatalf("got job batch %v, want one entry", job)
	}
	if _, open := i.rec.open["command:reports:build"]; open {
		t.Error("the command's batch is still open after command finished")
	}
	if written != 2 {
		t.Errorf("got %d entries written, want the command's log line and the command", written)
	}
	if len(i.rec.open) != 1 {
		t.Errorf("got open batches %v, want only the job's", i.rec.open)
	}
}

func TestContextsWithoutRecordingAreSkipped(t *testing.T) {
	_, logger, b := newObserved(t)
	ctx := WithoutRecording(withBatch(context.Background(), b))

	logger.ErrorContext(ctx, "write failed", "error", errors.New("disk full"))

	if len(b.entries) != 0 {
		t.Errorf("got %d entries, want none", len(b.entries))
	}
}

func TestTheRequestPayloadIsRedacted(t *testing.T) {
	i, _, _ := newObserved(t)
	i.cfg.HiddenRequestParameters = []string{"cvc"}

	got := i.redact(map[string]any{"name": "Ada", "CVC": "123", "api_token": "t", "items": []any{map[string]any{"new_password": "p"}}}).(map[string]any)

	if got["name"] != "Ada" || got["CVC"] != hidden || got["api_token"] != hidden {
		t.Errorf("got %v", got)
	}
	if got["items"].([]any)[0].(map[string]any)["new_password"] != hidden {
		t.Errorf("got nested %v", got["items"])
	}
}
