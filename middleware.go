package insight

import (
	"cmp"
	"context"
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/auth"
	"go.laravel.com/web"
)

// hidden replaces the values Insight doesn't record.
const hidden = "********"

// Watch is the global middleware that records each request, and gives the
// request a batch that its queries, log lines, and other entries join.
// Insight prepends it to the global stack, so it sees every routed request;
// remove it with m.Remove(insight.Watch{}) to stop recording requests.
type Watch struct {
	insight *Insight
}

// Handle records the request.
func (w Watch) Handle(r *web.Request, next web.Next) *web.Response {
	i := w.insight
	if i == nil {
		return next(r)
	}
	if i.ignoresPath(r.URL.Path) {
		return next(r.WithContext(WithoutRecording(r)))
	}
	b := i.rec.newBatch()
	if b.skip {
		return next(r.WithContext(withBatch(r, b)))
	}

	started := time.Now()
	var payload any
	if i.cfg.Watchers.Requests {
		payload = i.payload(r)
	}
	res := next(r.WithContext(withBatch(r, b)))
	if i.cfg.Watchers.Requests {
		i.recordRequest(r, res, b, started, payload)
	}
	i.rec.complete(b)
	if i.cfg.Async {
		r.Background(func(ctx context.Context) error { return i.Flush(WithoutRecording(ctx)) })
	} else if err := i.Flush(WithoutRecording(r)); err != nil {
		r.Report(err)
	}

	return res
}

// ignoresPath reports whether requests to path aren't recorded: the
// dashboard's, its assets', and Config.IgnorePaths.
func (i *Insight) ignoresPath(path string) bool {
	if path == i.cfg.Path || strings.HasPrefix(path, i.cfg.Path+"/") || strings.HasPrefix(path, "/vendor/insight/") {
		return true
	}

	return matches(path, i.cfg.IgnorePaths)
}

// recordRequest records the request entry of b.
func (i *Insight) recordRequest(r *web.Request, res *web.Response, b *batch, started time.Time, payload any) {
	status := cmp.Or(res.Status, http.StatusOK)
	route := r.Route()
	var size any
	if res.Body != nil {
		size = len(res.Body)
	} else if length, err := strconv.Atoi(res.Header.Get("Content-Length")); err == nil {
		size = length
	}
	duration := float64(time.Since(started).Microseconds()) / 1000
	content := map[string]any{
		"method":           r.Method,
		"uri":              i.redactQuery(r.URL),
		"route":            route.URI,
		"route_name":       route.Name,
		"status":           status,
		"duration_ms":      duration,
		"ip":               r.IP(),
		"request_id":       r.ID(),
		"headers":          i.headers(r.Header),
		"payload":          payload,
		"response_headers": i.headers(res.Header),
		"response_size":    size,
	}
	tags := append(statusTags(status), "method:"+strings.ToLower(r.Method))
	if route.Name != "" {
		tags = append(tags, "route:"+route.Name)
	}
	i.rec.record(b, started, TypeRequest, content, tags, "")
}

// headers returns h with the hidden headers' values replaced.
func (i *Insight) headers(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for name, values := range h {
		if slices.ContainsFunc(i.cfg.HiddenRequestHeaders, func(hiddenName string) bool { return strings.EqualFold(hiddenName, name) }) {
			out[name] = hidden
			continue
		}
		out[name] = strings.Join(values, ", ")
	}

	return out
}

// payload returns the request's JSON or form body with hidden fields
// replaced, a note for a body Insight doesn't read, or nil for none.
func (i *Insight) payload(r *web.Request) any {
	if r.Body == nil || r.Body == http.NoBody || i.cfg.MaxPayloadBytes <= 0 {
		return nil
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
	case mediaType == "application/x-www-form-urlencoded":
	case mediaType == "multipart/form-data":
		return "(multipart body not recorded)"
	case mediaType == "":
		return nil
	default:
		return "(" + mediaType + " body not recorded)"
	}

	body, err := r.PeekBody(i.cfg.MaxPayloadBytes + 1)
	if err != nil || len(body) == 0 {
		return nil
	}
	if len(body) > i.cfg.MaxPayloadBytes {
		return "(body over " + strconv.Itoa(i.cfg.MaxPayloadBytes) + " bytes not recorded)"
	}
	if mediaType == "application/x-www-form-urlencoded" {
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return "(malformed form body)"
		}
		out := map[string]any{}
		for key, values := range form {
			if i.hides(key) {
				out[key] = hidden
			} else if len(values) == 1 {
				out[key] = values[0]
			} else {
				out[key] = values
			}
		}
		return out
	}
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return "(malformed JSON body)"
	}

	return i.redact(decoded)
}

// redact returns v with the values of hidden fields replaced, at any depth.
func (i *Insight) redact(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for key, value := range v {
			if i.hides(key) {
				v[key] = hidden
			} else {
				v[key] = i.redact(value)
			}
		}
	case []any:
		for n, value := range v {
			v[n] = i.redact(value)
		}
	}

	return v
}

// redactQuery returns u's path and query string with hidden fields'
// values replaced.
func (i *Insight) redactQuery(u *url.URL) string {
	if u.RawQuery == "" {
		return u.Path
	}
	query := u.Query()
	for key := range query {
		if i.hides(key) {
			query[key] = []string{hidden}
		}
	}

	return u.Path + "?" + query.Encode()
}

// hides reports whether the field named key is hidden.
func (i *Insight) hides(key string) bool {
	lower := strings.ToLower(key)
	if strings.Contains(lower, "password") || strings.Contains(lower, "token") || strings.Contains(lower, "secret") {
		return true
	}

	return slices.ContainsFunc(i.cfg.HiddenRequestParameters, func(name string) bool { return strings.EqualFold(name, key) })
}

// RecordUser is web or API middleware that adds the authenticated user's ID
// to the recorded request, and tags it user:<id>. Append it after the
// middleware that authenticates users, which runs inside Insight's global
// middleware:
//
//	m.Web.Append(auth.Session[models.User]{}, insight.RecordUser{})
type RecordUser struct{}

// Handle notes the user's ID on the request's batch.
func (RecordUser) Handle(r *web.Request, next web.Next) *web.Response {
	if b := batchOf(r); b != nil && !b.skip {
		if id := auth.ID(r); id != "" {
			b.mu.Lock()
			b.user = id
			b.mu.Unlock()
		}
	}

	return next(r)
}
