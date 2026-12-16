package insight

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"

	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

// Ability returns a Config.Gate that lets in the users that ability allows,
// such as a policy of your application's:
//
//	// policies/insight.go
//	func ViewInsight(_ context.Context, user *models.User) error {
//		return auth.Allow(user.IsAdmin)
//	}
//
//	insight.New(func(cfg *insight.Config) {
//		cfg.Gate = insight.Ability(policies.ViewInsight)
//	})
//
// Like auth.Authorize, the gate needs the dashboard's routes to authenticate
// users of type U, such as with auth.Session in the web middleware group.
func Ability[U any](ability auth.Ability[U]) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		return auth.Authorize[U](ctx, ability)
	}
}

// routes registers the dashboard's routes in the web group.
func (i *Insight) routes(route *routing.Router, _ *config.Config) {
	dashboard := route.Prefix(i.cfg.Path).Name("insight.").Middleware(authorize{insight: i})
	dashboard.Get("/", i.index).Name("index")
	dashboard.Get("/entries/{entry}", i.show).Name("show")
}

// authorize lets requests through that Config.Gate allows.
type authorize struct {
	insight *Insight
}

// Handle answers 403 Forbidden to visitors the gate doesn't allow.
func (a authorize) Handle(r *web.Request, next web.Next) *web.Response {
	gate := a.insight.cfg.Gate
	if gate == nil {
		gate = func(context.Context) error {
			return auth.Allow(a.insight.env == config.Local)
		}
	}
	if err := gate(r); err != nil {
		return web.Fail(err)
	}

	return next(r)
}

// Row is an entry as the dashboard's list shows it.
type Row struct {
	Entry
	// Summary is a line that says what the entry is.
	Summary string
	// Detail is a second, shorter line, such as a duration.
	Detail string
	// URL is the entry's page.
	URL string
}

// IndexPage is the data of the insight::index view.
type IndexPage struct {
	Page
	// Rows are the entries, newest first.
	Rows []Row
	// Filter is the filter the rows match.
	Filter Filter
	// NextURL is the next page's URL, or empty on the last page.
	NextURL string
	// Tabs link to each entry type.
	Tabs []Tab
}

// ShowPage is the data of the insight::show view.
type ShowPage struct {
	Page
	// Entry is the entry shown.
	Entry Row
	// Content is the entry's content as indented JSON.
	Content string
	// Timeline is every entry of the entry's batch, in order, with the
	// milliseconds since the batch's first entry.
	Timeline []TimelineRow
}

// TimelineRow is an entry of a batch's timeline.
type TimelineRow struct {
	Row
	// OffsetMS is how long after the batch's first entry it was recorded.
	OffsetMS float64
	// Current marks the entry the page shows.
	Current bool
}

// Page is what every dashboard page has.
type Page struct {
	// Title is the page's title.
	Title string
	// Base is the dashboard's path, such as /insight.
	Base string
	// Refresh is on when the page reloads itself every five seconds.
	Refresh bool
	// RefreshURL toggles Refresh.
	RefreshURL string
}

// Tab links to the entries of a type.
type Tab struct {
	// Type is the entry type, or empty for all.
	Type string
	// Label is the tab's text.
	Label string
	// URL lists the entries.
	URL string
	// Active marks the type shown.
	Active bool
}

// index lists entries: GET /insight?type=&tag=&slow=1&status=&before=&refresh=1.
func (i *Insight) index(r *web.Request) *web.Response {
	query := r.URL.Query()
	filter := Filter{
		Type:   query.Get("type"),
		Tag:    query.Get("tag"),
		Slow:   query.Get("slow") == "1",
		Status: query.Get("status"),
		Limit:  50,
	}
	if before, err := strconv.ParseInt(query.Get("before"), 10, 64); err == nil {
		filter.Before = before
	}
	entries, err := Entries(r, filter)
	if err != nil {
		return web.Fail(err)
	}

	page := IndexPage{Page: i.page(r, "Insight"), Filter: filter}
	for _, entry := range entries {
		page.Rows = append(page.Rows, i.row(entry))
	}
	if len(entries) == filter.Limit {
		next := r.URL.Query()
		next.Set("before", strconv.FormatInt(entries[len(entries)-1].ID, 10))
		page.NextURL = i.cfg.Path + "?" + next.Encode()
	}
	page.Tabs = append(page.Tabs, i.tab(r, "", "All"))
	for _, typ := range Types {
		page.Tabs = append(page.Tabs, i.tab(r, typ, label(typ)))
	}

	return web.View("insight::index", page)
}

// show shows an entry and its batch's timeline: GET /insight/entries/{entry}.
func (i *Insight) show(r *web.Request) *web.Response {
	entry, err := Find(r, r.PathValue("entry"))
	if err != nil {
		return web.Fail(err)
	}
	batch, err := Batch(r, entry.BatchID)
	if err != nil {
		return web.Fail(err)
	}
	content, err := json.MarshalIndent(entry.Content.V, "", "  ")
	if err != nil {
		return web.Fail(err)
	}

	page := ShowPage{Page: i.page(r, label(entry.Type)), Entry: i.row(entry), Content: string(content)}
	var first time.Time
	if len(batch) > 0 {
		first = batch[0].CreatedAt
		for _, other := range batch {
			if other.CreatedAt.Before(first) {
				first = other.CreatedAt
			}
		}
	}
	slices.SortStableFunc(batch, func(a, b Entry) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, other := range batch {
		page.Timeline = append(page.Timeline, TimelineRow{
			Row:      i.row(other),
			OffsetMS: float64(other.CreatedAt.Sub(first).Microseconds()) / 1000,
			Current:  other.UUID == entry.UUID,
		})
	}

	return web.View("insight::show", page)
}

// page returns what every page has, for the request.
func (i *Insight) page(r *web.Request, title string) Page {
	query := r.URL.Query()
	refresh := query.Get("refresh") == "1"
	if refresh {
		query.Del("refresh")
	} else {
		query.Set("refresh", "1")
	}
	toggle := r.URL.Path
	if encoded := query.Encode(); encoded != "" {
		toggle += "?" + encoded
	}

	return Page{Title: title, Base: i.cfg.Path, Refresh: refresh, RefreshURL: toggle}
}

// tab links to the entries of typ, keeping the auto-refresh setting.
func (i *Insight) tab(r *web.Request, typ, text string) Tab {
	query := url.Values{}
	if typ != "" {
		query.Set("type", typ)
	}
	if r.URL.Query().Get("refresh") == "1" {
		query.Set("refresh", "1")
	}
	link := i.cfg.Path
	if encoded := query.Encode(); encoded != "" {
		link += "?" + encoded
	}

	return Tab{Type: typ, Label: text, URL: link, Active: r.URL.Query().Get("type") == typ}
}

// row describes entry for a list.
func (i *Insight) row(entry Entry) Row {
	summary, detail := describe(entry.Type, entry.Content.V)

	return Row{Entry: entry, Summary: summary, Detail: detail, URL: i.cfg.Path + "/entries/" + url.PathEscape(entry.UUID)}
}

// describe returns the summary and detail lines of an entry's content.
func describe(typ string, c map[string]any) (summary, detail string) {
	ms := func(key string) string {
		if v, ok := c[key].(float64); ok {
			return strconv.FormatFloat(v, 'f', 2, 64) + " ms"
		}
		return ""
	}
	s := func(key string) string {
		if v, ok := c[key]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	}
	switch typ {
	case TypeRequest:
		return s("method") + " " + s("uri"), s("status") + " · " + ms("duration_ms")
	case TypeQuery:
		detail = ms("duration_ms")
		if c["slow"] == true {
			detail += " · slow"
		}
		if c["n_plus_one"] == true {
			detail += " · N+1 (" + s("repeated") + "×)"
		}
		return s("sql"), detail
	case TypeException:
		return s("class") + ": " + s("message"), s("location")
	case TypeLog:
		return s("message"), s("level")
	case TypeJob:
		return s("name"), s("outcome") + " · attempt " + s("attempt") + " · " + ms("duration_ms")
	case TypeMail:
		return s("mailable"), s("mailer")
	case TypeNotification:
		return s("channel") + " " + s("route") + s("sender"), s("id")
	case TypeClientRequest:
		return s("method") + " " + s("url"), s("status") + s("error") + " · " + ms("duration_ms")
	case TypeCache:
		return s("type") + " " + s("key"), s("store")
	case TypeSchedule:
		return s("name"), s("outcome") + " · " + ms("duration_ms")
	case TypeCommand:
		return s("name"), "exit " + s("exit_code") + " · " + ms("duration_ms")
	}

	return typ, ""
}

// label is an entry type's name for people.
func label(typ string) string {
	switch typ {
	case TypeRequest:
		return "Requests"
	case TypeQuery:
		return "Queries"
	case TypeException:
		return "Exceptions"
	case TypeLog:
		return "Logs"
	case TypeJob:
		return "Jobs"
	case TypeMail:
		return "Mail"
	case TypeNotification:
		return "Notifications"
	case TypeClientRequest:
		return "HTTP Client"
	case TypeCache:
		return "Cache"
	case TypeSchedule:
		return "Schedule"
	case TypeCommand:
		return "Commands"
	}

	return typ
}
