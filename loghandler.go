package insight

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/web"
)

// wrapLogHandler is the package's log handler: it passes each record on to
// the application's handler, and observes the records Insight records. It
// wraps the observer in web.LogHandler, which adds the request ID and the
// command, job, job_id, or task that logged the record.
func (i *Insight) wrapLogHandler(next slog.Handler) slog.Handler {
	// A handler that already observes for i, such as an Options.Logger built
	// with LogHandler, isn't wrapped twice.
	if h, ok := next.(*logHandler); ok && h.insight == i {
		return next
	}

	return &logHandler{insight: i, next: next, observer: web.LogHandler(observer{insight: i})}
}

// LogHandler wraps next so that Insight observes its records, for a logger
// that Laravel doesn't wrap with package log handlers. Laravel wraps the
// application's logger itself, so you only need this for a logger you pass
// directly to something else, such as laravel.Options.Logger in tests, where
// laraveltest opens the test database with that logger:
//
//	ins := insight.New()
//	laraveltest.New(t, laravel.Options{
//		Packages: []laravel.Package{ins},
//		Logger:   slog.New(ins.LogHandler(slog.NewTextHandler(t.Output(), nil))),
//	})
func (i *Insight) LogHandler(next slog.Handler) slog.Handler {
	return i.wrapLogHandler(next)
}

// logHandler sends each record to the application's handler, when it wants
// the record, and to Insight's observer.
type logHandler struct {
	insight  *Insight
	next     slog.Handler
	observer slog.Handler
}

// Enabled lets records through that the application's handler wants, or
// that Insight records: Laravel logs queries, cache operations, emails, and
// outgoing requests at the debug level, so Insight asks for debug records
// even when LOG_LEVEL is higher.
func (h *logHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level) || h.wants(ctx, level)
}

// Handle passes the record on.
func (h *logHandler) Handle(ctx context.Context, record slog.Record) error {
	var err error
	if h.next.Enabled(ctx, record.Level) {
		err = h.next.Handle(ctx, record)
	}
	if h.wants(ctx, record.Level) {
		err = errors.Join(err, h.observer.Handle(ctx, record.Clone()))
	}

	return err
}

// WithAttrs returns a handler whose records carry attrs.
func (h *logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &logHandler{insight: h.insight, next: h.next.WithAttrs(attrs), observer: h.observer.WithAttrs(attrs)}
}

// WithGroup returns a handler whose records' attributes are in the group.
func (h *logHandler) WithGroup(name string) slog.Handler {
	return &logHandler{insight: h.insight, next: h.next.WithGroup(name), observer: h.observer.WithGroup(name)}
}

// wants reports whether Insight may record a record at level logged with ctx.
func (h *logHandler) wants(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelDebug && recording(ctx)
}

// observer turns log records into entries.
type observer struct {
	insight *Insight
	attrs   []slog.Attr
	groups  []string
}

func (o observer) Enabled(context.Context, slog.Level) bool { return true }

func (o observer) WithAttrs(attrs []slog.Attr) slog.Handler {
	o.attrs = append(slices.Clip(o.attrs), grouped(o.groups, attrs)...)

	return o
}

func (o observer) WithGroup(name string) slog.Handler {
	if name != "" {
		o.groups = append(slices.Clip(o.groups), name)
	}

	return o
}

func (o observer) Handle(ctx context.Context, record slog.Record) error {
	fields := map[string]any{}
	for _, attr := range o.attrs {
		put(fields, attr)
	}
	var own []slog.Attr
	record.Attrs(func(attr slog.Attr) bool {
		own = append(own, attr)
		return true
	})
	for _, attr := range grouped(o.groups, own) {
		put(fields, attr)
	}
	at := record.Time
	if at.IsZero() {
		at = time.Now()
	}
	o.insight.observe(ctx, at, record.Level, record.Message, fields)

	return nil
}

// grouped nests attrs in groups.
func grouped(groups []string, attrs []slog.Attr) []slog.Attr {
	if len(groups) == 0 {
		return attrs
	}
	for _, name := range slices.Backward(groups) {
		attrs = []slog.Attr{slog.GroupAttrs(name, attrs...)}
	}

	return attrs
}

// put adds attr to fields as a plain value that encodes as JSON.
func put(fields map[string]any, attr slog.Attr) {
	value := attr.Value.Resolve()
	if attr.Key == "" && value.Kind() == slog.KindGroup {
		for _, inner := range value.Group() {
			put(fields, inner)
		}
		return
	}
	fields[attr.Key] = plain(value)
}

// plain returns value as a string, number, bool, or map.
func plain(value slog.Value) any {
	switch value.Kind() {
	case slog.KindString:
		return value.String()
	case slog.KindInt64:
		return value.Int64()
	case slog.KindUint64:
		return value.Uint64()
	case slog.KindFloat64:
		return value.Float64()
	case slog.KindBool:
		return value.Bool()
	case slog.KindDuration:
		return float64(value.Duration().Microseconds()) / 1000
	case slog.KindTime:
		return value.Time().UTC().Format(time.RFC3339Nano)
	case slog.KindGroup:
		group := map[string]any{}
		for _, attr := range value.Group() {
			put(group, attr)
		}
		return group
	}
	switch v := value.Any().(type) {
	case nil:
		return nil
	case error:
		return v.Error()
	case fmt.Stringer:
		return v.String()
	default:
		return fmt.Sprint(v)
	}
}

// The attributes that tag a record with its work, which the logs watcher
// leaves out of a line's context.
var workAttrs = []string{"request_id", "trace_id", "span_id", "command", "job", "job_id", "task", "tick", "workflow", "workflow_run", "step", "attempt", "cloud_request_id"}

// observe records the entry a log record stands for, into the batch of the
// work that logged it.
func (i *Insight) observe(ctx context.Context, at time.Time, level slog.Level, message string, fields map[string]any) {
	b := i.batchFor(ctx, fields)
	if b == nil {
		return
	}
	w := i.cfg.Watchers
	switch {
	case message == "query" && has(fields, "sql"):
		if w.Queries {
			i.recordQuery(b, at, fields)
		}
	case strings.HasPrefix(message, "cache ") && has(fields, "store"):
		if w.Cache {
			op := strings.TrimPrefix(message, "cache ")
			i.rec.record(b, at, TypeCache, map[string]any{"type": op, "key": fields["key"], "store": fields["store"]}, []string{op}, "")
		}
	case message == "mail sent" && has(fields, "mailer"):
		if w.Mail {
			i.rec.record(b, at, TypeMail, map[string]any{"mailer": fields["mailer"], "id": fields["id"], "mailable": fields["mailable"]}, nil, "")
		}
	case message == "SMS sent" && has(fields, "sender"):
		if w.Notifications {
			i.rec.record(b, at, TypeNotification, map[string]any{"channel": "sms", "sender": fields["sender"], "id": fields["id"]}, []string{"sms"}, "")
		}
	case message == "Slack message posted" && has(fields, "route"):
		if w.Notifications {
			i.rec.record(b, at, TypeNotification, map[string]any{"channel": "slack", "route": fields["route"]}, []string{"slack"}, "")
		}
	case message == "command finished" && has(fields, "exit_code"):
		i.finishCommand(ctx, b, at, fields)
	case isClientRequest(message, fields):
		if w.ClientRequests {
			i.recordClientRequest(b, at, message, fields)
		}
	case level >= slog.LevelError && has(fields, "type") && (has(fields, "location") || has(fields, "stack") || has(fields, "method")):
		if w.Exceptions {
			i.recordException(b, at, message, fields)
		}
	default:
		if w.Logs && level >= i.cfg.LogLevel {
			extra := map[string]any{}
			for key, value := range fields {
				if !slices.Contains(workAttrs, key) {
					extra[key] = value
				}
			}
			name := strings.ToLower(level.String())
			i.rec.record(b, at, TypeLog, map[string]any{"level": name, "message": message, "context": extra}, []string{name}, family(name, message))
		}
	}
}

// batchFor returns the batch that a record logged with ctx belongs to: its
// request's, or else its job's, task's, or command's, or nil when Insight
// doesn't record it.
func (i *Insight) batchFor(ctx context.Context, fields map[string]any) *batch {
	if !recording(ctx) {
		return nil
	}
	if b := batchOf(ctx); b != nil {
		return b
	}
	if has(fields, "tick") || has(fields, "workflow") {
		return nil
	}
	var b *batch
	if id, _ := fields["job_id"].(string); id != "" {
		b = i.rec.opened("job:" + id)
	} else if task, _ := fields["task"].(string); task != "" {
		if i.ignoresCommand(task) {
			return nil
		}
		b = i.rec.opened("task:" + task)
	} else if command, _ := fields["command"].(string); command != "" {
		if i.ignoresCommand(command) {
			return nil
		}
		b = i.rec.opened("command:" + command)
	}
	if b == nil || b.skip {
		return nil
	}

	return b
}

// ignoresCommand reports whether the command or task named name isn't
// recorded.
func (i *Insight) ignoresCommand(name string) bool {
	command, _, _ := strings.Cut(name, " ")

	return strings.HasPrefix(command, "insight:") || matches(command, i.cfg.IgnoreCommands)
}

func (i *Insight) recordQuery(b *batch, at time.Time, fields map[string]any) {
	sql, _ := fields["sql"].(string)
	duration := number(fields["duration_ms"])
	slow := i.cfg.SlowQueryMS > 0 && duration >= float64(i.cfg.SlowQueryMS)
	content := map[string]any{
		"sql":         sql,
		"bindings":    nil,
		"duration_ms": duration,
		"dialect":     fields["dialect"],
		"slow":        slow,
	}
	var tags []string
	if slow {
		tags = append(tags, "slow")
	}
	i.rec.record(b, at, TypeQuery, content, tags, family(sql))
}

// isClientRequest reports whether a record is the framework's line for an
// outgoing request: "GET https://api.example.com/rates 200" or
// "GET https://api.example.com/rates failed", with duration_ms.
func isClientRequest(message string, fields map[string]any) bool {
	if !has(fields, "duration_ms") || !has(fields, "status") && !has(fields, "error") {
		return false
	}
	method, rest, ok := strings.Cut(message, " ")

	return ok && method != "" && method == strings.ToUpper(method) && strings.Contains(rest, "://")
}

func (i *Insight) recordClientRequest(b *batch, at time.Time, message string, fields map[string]any) {
	method, rest, _ := strings.Cut(message, " ")
	url := rest
	if cut := strings.LastIndexByte(rest, ' '); cut > 0 {
		url = rest[:cut]
	}
	content := map[string]any{
		"method":      method,
		"url":         url,
		"status":      fields["status"],
		"error":       fields["error"],
		"duration_ms": number(fields["duration_ms"]),
	}
	var tags []string
	if status := int(number(fields["status"])); status > 0 {
		tags = statusTags(status)
	} else {
		tags = []string{"failed"}
	}
	i.rec.record(b, at, TypeClientRequest, content, tags, "")
}

func (i *Insight) recordException(b *batch, at time.Time, message string, fields map[string]any) {
	class, _ := fields["type"].(string)
	location, _ := fields["location"].(string)
	content := map[string]any{
		"class":    class,
		"message":  message,
		"location": location,
		"stack":    fields["stack"],
		"method":   fields["method"],
		"path":     fields["path"],
	}
	i.rec.record(b, at, TypeException, content, []string{class}, family(class, location))
}

// finishCommand records a console command and writes its batch.
func (i *Insight) finishCommand(ctx context.Context, b *batch, at time.Time, fields map[string]any) {
	name, _ := fields["command"].(string)
	if i.cfg.Watchers.Commands {
		exit := int(number(fields["exit_code"]))
		tags := []string{"exit:" + fmt.Sprint(exit)}
		if exit != 0 {
			tags = append(tags, "failed")
		}
		i.rec.record(b, at, TypeCommand, map[string]any{
			"name":        name,
			"exit_code":   exit,
			"duration_ms": number(fields["duration_ms"]),
		}, tags, family(name))
	}
	i.rec.finish("command:" + name)
	i.flushAfter(ctx)
}

// flushAfter writes the finished batches: in the background when
// Config.Async is on, or else before it returns.
func (i *Insight) flushAfter(ctx context.Context) {
	ctx = WithoutRecording(ctx)
	if i.cfg.Async {
		laravel.Background(ctx, i.Flush)
		return
	}
	if err := i.Flush(ctx); err != nil {
		laravel.Report(ctx, err)
	}
}

// has reports whether fields has key.
func has(fields map[string]any, key string) bool {
	_, ok := fields[key]

	return ok
}

// number returns v as a float64, or 0.
func number(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case uint64:
		return float64(n)
	case int:
		return float64(n)
	}

	return 0
}

// statusTags tags an HTTP status and its class, such as status:404 and
// status:4xx.
func statusTags(status int) []string {
	return []string{fmt.Sprintf("status:%d", status), fmt.Sprintf("status:%dxx", status/100)}
}

// Flush writes the entries of every finished batch. Insight calls it at the
// end of each request, job, command, and task, so call it yourself only from
// a test or a custom main function.
func (i *Insight) Flush(ctx context.Context) error {
	return i.rec.write(ctx)
}

// flushStale is the insight:flush tick: it closes batches that never
// finished, then writes what's waiting.
func (i *Insight) flushStale(ctx context.Context) error {
	for _, b := range i.rec.takeStale(time.Now()) {
		i.rec.complete(b)
	}

	return i.Flush(ctx)
}
