package insight

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"go.laravel.com/db"
)

// The types of entries Insight records.
const (
	// TypeRequest is an incoming HTTP request.
	TypeRequest = "request"
	// TypeQuery is a database query.
	TypeQuery = "query"
	// TypeException is a reported error.
	TypeException = "exception"
	// TypeLog is a log line.
	TypeLog = "log"
	// TypeJob is an attempt of a queued job.
	TypeJob = "job"
	// TypeMail is an email a mailer sent.
	TypeMail = "mail"
	// TypeNotification is an SMS sent or a Slack message posted.
	TypeNotification = "notification"
	// TypeClientRequest is an outgoing HTTP request.
	TypeClientRequest = "client_request"
	// TypeCache is a cache hit, miss, write, or removal.
	TypeCache = "cache"
	// TypeSchedule is a run of a scheduled task.
	TypeSchedule = "schedule"
	// TypeCommand is a console command.
	TypeCommand = "command"
)

// Types lists every entry type in the order the dashboard shows them.
var Types = []string{
	TypeRequest, TypeCommand, TypeSchedule, TypeJob, TypeException, TypeLog,
	TypeQuery, TypeCache, TypeClientRequest, TypeMail, TypeNotification,
}

// Entry is a recorded entry, stored in the insight_entries table.
type Entry struct {
	// ID orders entries by when they were written.
	ID int64 `json:"id"`
	// UUID identifies the entry in the dashboard's URLs.
	UUID string `json:"uuid"`
	// BatchID is shared by every entry one request, job, command, or
	// scheduled task recorded.
	BatchID string `json:"batch_id"`
	// Type is one of the Type constants, such as TypeQuery.
	Type string `json:"type"`
	// FamilyHash is shared by entries of the same kind, such as runs of the
	// same SQL or reports of the same error, or is nil.
	FamilyHash *string `json:"family_hash"`
	// Content is what was recorded, which depends on Type.
	Content db.JSON[map[string]any] `json:"content"`
	// Tags are the entry's tags wrapped in commas, such as ",slow,n+1,", so
	// that a LIKE matches whole tags on every database. Read them with
	// [Entry.TagList].
	Tags      string    `json:"tags"`
	CreatedAt time.Time `json:"created_at"`
}

// TagList returns the entry's tags.
func (e Entry) TagList() []string {
	return splitTags(e.Tags)
}

// pending is an entry recorded in memory and not yet written.
type pending struct {
	uuid       string
	batchID    string
	typ        string
	familyHash string
	content    map[string]any
	tags       []string
	at         time.Time
}

// values returns the row that writes e.
func (e pending) values() db.Values {
	content, err := json.Marshal(e.content)
	if err != nil {
		content, _ = json.Marshal(map[string]any{"error": "the entry's content didn't encode as JSON: " + err.Error()})
	}
	var family any
	if e.familyHash != "" {
		family = e.familyHash
	}

	return db.Values{
		"uuid":        e.uuid,
		"batch_id":    e.batchID,
		"type":        e.typ,
		"family_hash": family,
		"content":     string(content),
		"tags":        joinTags(e.tags),
		"created_at":  e.at.UTC(),
	}
}

// joinTags wraps tags in commas, as the tags column stores them.
func joinTags(tags []string) string {
	if len(tags) == 0 {
		return ""
	}

	return "," + strings.Join(tags, ",") + ","
}

// splitTags reads the tags column.
func splitTags(tags string) []string {
	var out []string
	for tag := range strings.SplitSeq(tags, ",") {
		if tag != "" {
			out = append(out, tag)
		}
	}

	return out
}

// Filter narrows the entries that [Entries] returns.
type Filter struct {
	// Type keeps entries of one type, such as TypeQuery.
	Type string
	// Tag keeps entries with the tag.
	Tag string
	// Slow keeps slow queries.
	Slow bool
	// Status keeps requests and outgoing requests with the status, such as
	// 500, or class of status, such as 5xx.
	Status string
	// Before keeps entries written before the entry with this ID, for the
	// next page.
	Before int64
	// Limit is how many entries to return; 50 unless set.
	Limit int
}

// Entries returns the latest entries that match filter, newest first.
func Entries(ctx context.Context, filter Filter) ([]Entry, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	q := db.Table(Table).OrderByDesc("id").Limit(limit)
	if filter.Type != "" {
		q = q.WhereEq("type", filter.Type)
	}
	for _, tag := range []string{filter.Tag, slowTag(filter.Slow), statusTag(filter.Status)} {
		if tag != "" {
			q = q.WhereLike("tags", "%,"+tag+",%", true)
		}
	}
	if filter.Before > 0 {
		q = q.WhereLt("id", filter.Before)
	}

	return q.Get[Entry](WithoutRecording(ctx))
}

// Batch returns every entry of the batch, in the order they were recorded.
func Batch(ctx context.Context, batchID string) ([]Entry, error) {
	return db.Table(Table).WhereEq("batch_id", batchID).OrderBy("id").Get[Entry](WithoutRecording(ctx))
}

// Find returns the entry with uuid, or a *db.NotFoundError.
func Find(ctx context.Context, uuid string) (Entry, error) {
	return db.Table(Table).WhereEq("uuid", uuid).First[Entry](WithoutRecording(ctx))
}

func slowTag(slow bool) string {
	if slow {
		return "slow"
	}

	return ""
}

func statusTag(status string) string {
	if status == "" {
		return ""
	}

	return "status:" + strings.ToLower(status)
}
