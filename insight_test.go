package insight_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/laraveltest"

	"github.com/crenspire/laravel-go-insight"
)

func TestARequestIsRecordedWithSecretsHidden(t *testing.T) {
	client := newApp(t)

	client.WithHeader("Authorization", "Bearer abc").
		PostJSON("/api/orders?api_key=k", map[string]any{"item": "book", "password": "hunter2", "nested": map[string]any{"token": "t"}}).
		AssertCreated()

	requests := entries(t, client.Context(), insight.Filter{Type: insight.TypeRequest})
	if len(requests) != 1 {
		t.Fatalf("got %d requests, want 1", len(requests))
	}
	request := requests[0].Content.V
	equal(t, "method", request["method"], any("POST"))
	equal(t, "uri", request["uri"], any("/api/orders?api_key=%2A%2A%2A%2A%2A%2A%2A%2A"))
	equal(t, "status", request["status"], any(float64(201)))
	equal(t, "authorization", request["headers"].(map[string]any)["Authorization"], any("********"))
	payload := request["payload"].(map[string]any)
	equal(t, "item", payload["item"], any("book"))
	equal(t, "password", payload["password"], any("********"))
	equal(t, "nested token", payload["nested"].(map[string]any)["token"], any("********"))
	if !slices.Contains(requests[0].TagList(), "status:2xx") {
		t.Errorf("tags %v don't include status:2xx", requests[0].TagList())
	}
}

func TestRepeatedQueriesAreFlaggedAsNPlusOne(t *testing.T) {
	client := newApp(t)

	client.Get("/api/products").AssertOK()

	queries := entries(t, client.Context(), insight.Filter{Type: insight.TypeQuery, Tag: "n+1"})
	if len(queries) != 6 {
		t.Fatalf("got %d N+1 queries, want 6", len(queries))
	}
	equal(t, "repeated", queries[0].Content.V["repeated"], any(float64(6)))
	if !strings.Contains(queries[0].Content.V["sql"].(string), "products") {
		t.Errorf("got SQL %v, want the products query", queries[0].Content.V["sql"])
	}
}

func TestASlowQueryThresholdOfZeroTagsNothing(t *testing.T) {
	client := newAppWith(t, func(cfg *insight.Config) {
		testConfig(cfg)
		cfg.SlowQueryMS = 0
	})

	client.Get("/api/products").AssertOK()

	if slow := entries(t, client.Context(), insight.Filter{Slow: true}); len(slow) != 0 {
		t.Errorf("got %d slow queries with the slow flag off, want 0", len(slow))
	}
}

func TestReportedErrorsAreRecorded(t *testing.T) {
	client := newApp(t)

	client.Get("/api/boom").AssertInternalServerError()

	exceptions := entries(t, client.Context(), insight.Filter{Type: insight.TypeException})
	if len(exceptions) != 1 {
		t.Fatalf("got %d exceptions, want 1", len(exceptions))
	}
	equal(t, "message", exceptions[0].Content.V["message"], any("the payment gateway timed out"))
	requests := entries(t, client.Context(), insight.Filter{Type: insight.TypeRequest, Status: "5xx"})
	if len(requests) != 1 {
		t.Fatalf("got %d 5xx requests, want 1", len(requests))
	}
	equal(t, "batch", exceptions[0].BatchID, requests[0].BatchID)
}

func TestTheDashboardListsAndShowsEntriesWithoutRecordingItself(t *testing.T) {
	client := newApp(t)
	client.Get("/api/products").AssertOK()

	client.Get("/insight").AssertOK().AssertSee("GET /api/products")
	client.Get("/insight?type=query&refresh=1").AssertOK().AssertSee("Auto-refresh on")

	request := entries(t, client.Context(), insight.Filter{Type: insight.TypeRequest})
	if len(request) != 1 {
		t.Fatalf("got %d requests, want only the API request", len(request))
	}
	client.Get("/insight/entries/" + request[0].UUID).AssertOK().AssertSee("Timeline").AssertSee("select")
	client.Get("/insight/entries/missing").AssertNotFound()
}

func TestTheGateKeepsVisitorsOut(t *testing.T) {
	client := newAppWith(t, func(cfg *insight.Config) {
		testConfig(cfg)
		cfg.Gate = func(context.Context) error { return auth.Deny("Insight is for admins.") }
	})

	client.Get("/insight").AssertForbidden()
}

func TestTheDefaultGateOnlyAllowsTheLocalEnvironment(t *testing.T) {
	client := newAppWith(t, func(cfg *insight.Config) { cfg.Async = false })

	client.Get("/insight").AssertForbidden()
}

func TestTurningInsightOffRecordsNothing(t *testing.T) {
	client := newApp(t, laraveltest.Env(map[string]string{"INSIGHT_ENABLED": "false"}))

	client.Get("/api/products").AssertOK()
	client.Get("/insight").AssertNotFound()
	client.AssertDatabaseCount(insight.Table, 0)
}

func TestASampleRateOfZeroRecordsNothing(t *testing.T) {
	client := newApp(t, laraveltest.Env(map[string]string{"INSIGHT_SAMPLE_RATE": "0"}))

	client.Get("/api/products").AssertOK()
	client.AssertDatabaseCount(insight.Table, 0)
}

func TestTurningAWatcherOffSkipsItsEntries(t *testing.T) {
	client := newApp(t, laraveltest.Env(map[string]string{"INSIGHT_QUERY_WATCHER": "false"}))

	client.Get("/api/products").AssertOK()

	if queries := entries(t, client.Context(), insight.Filter{Type: insight.TypeQuery}); len(queries) != 0 {
		t.Errorf("got %d queries with the query watcher off, want 0", len(queries))
	}
	if requests := entries(t, client.Context(), insight.Filter{Type: insight.TypeRequest}); len(requests) != 1 {
		t.Errorf("got %d requests, want 1", len(requests))
	}
}

func TestPruneDeletesOldEntries(t *testing.T) {
	client := newApp(t)
	old := client.Now().Add(-3 * time.Hour)
	must(t, db.Table(insight.Table).Insert(client.Context(), db.Values{
		"uuid": "0193b5d2-0000-7000-8000-000000000001", "batch_id": "0193b5d2-0000-7000-8000-000000000002",
		"type": insight.TypeLog, "family_hash": nil, "content": `{"message":"old"}`, "tags": "", "created_at": old,
	}))
	client.Get("/api/products").AssertOK()

	client.Command("insight:prune --hours=2").AssertSuccessful().AssertErrorOutputContains("Deleted 1 Insight entries")

	if remaining, err := insight.Prune(client.Context(), 2*time.Hour); err != nil || remaining != 0 {
		t.Errorf("got %d, %v, want nothing left to prune", remaining, err)
	}
}

func TestAnInvalidSampleRateStopsTheApplication(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config:   laraveltest.Config(),
		Env:      config.NewEnv(nil),
		Packages: []laravel.Package{insight.New(func(cfg *insight.Config) { cfg.SampleRate = 2 })},
	})

	if err == nil || !strings.Contains(err.Error(), "INSIGHT_SAMPLE_RATE") {
		t.Fatalf("got %v, want an error about INSIGHT_SAMPLE_RATE", err)
	}
}

func TestACommandIsRecorded(t *testing.T) {
	client := newApp(t)

	client.Command("orders:report").AssertSuccessful()

	commands := entries(t, client.Context(), insight.Filter{Type: insight.TypeCommand})
	if len(commands) != 1 {
		t.Fatalf("got %d commands, want 1", len(commands))
	}
	equal(t, "name", commands[0].Content.V["name"], any("orders:report"))
}
