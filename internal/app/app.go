// Package app serves the signed-in Watchtower and owner-scoped mutations.
package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/config"
	"github.com/razzie-cloud/watchtower/internal/gatewayidentity"
	"github.com/razzie-cloud/watchtower/internal/health"
	"github.com/razzie-cloud/watchtower/internal/ingest"
	"github.com/razzie-cloud/watchtower/internal/logging"
	"github.com/razzie-cloud/watchtower/internal/pipeline"
	"github.com/razzie-cloud/watchtower/internal/store"
	"github.com/razzie-cloud/watchtower/internal/telegram"
	"github.com/razzie-cloud/watchtower/internal/web"
)

type Server struct {
	cfg         config.Config
	store       *store.Store
	verifier    *gatewayidentity.Verifier
	health      *health.Monitor
	host        string
	mux         *http.ServeMux
	collections *ingest.Client
	eligible    store.Eligibility
}
type identityKey struct{}
type identity struct {
	ID    uuid.UUID
	Name  string
	Admin bool
}

func user(r *http.Request) identity { return r.Context().Value(identityKey{}).(identity) }
func New(cfg config.Config, storage *store.Store, verifier *gatewayidentity.Verifier, monitor *health.Monitor) (http.Handler, error) {
	return NewWithEligibility(cfg, storage, verifier, monitor, nil)
}

func NewWithEligibility(cfg config.Config, storage *store.Store, verifier *gatewayidentity.Verifier, monitor *health.Monitor, eligible store.Eligibility) (http.Handler, error) {
	if cfg.TelegramEnabled && (eligible == nil || storage == nil || storage.Telegram == nil) {
		return nil, errors.New("Telegram requires eligibility and a configured service")
	}
	if cfg.SchedulingEnabled && eligible == nil {
		return nil, errors.New("Watchtower scheduling requires Gateway eligibility")
	}
	origin, e := url.Parse(cfg.Origin)
	if e != nil || origin.Host == "" || verifier == nil {
		return nil, errors.New("Watchtower requires origin and signed identity")
	}
	a := &Server{cfg: cfg, store: storage, verifier: verifier, health: monitor, host: origin.Host, mux: http.NewServeMux(), eligible: eligible}
	if cfg.CollectionsIngestOrigin != "" {
		a.collections, e = ingest.NewClient(cfg.CollectionsIngestOrigin)
		if e != nil {
			return nil, e
		}
	}
	a.routes()
	return logging.Middleware(a), nil
}
func (a *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	if strings.HasPrefix(r.URL.Path, "/connections/") {
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; object-src 'none'; frame-ancestors 'none'")
	if r.Host != a.host {
		host := r.Host
		if h, _, e := net.SplitHostPort(host); e == nil {
			host = h
		}
		ip := net.ParseIP(host)
		if (host == "localhost" || ip != nil && (ip.IsLoopback() || ip.IsPrivate())) && a.health.Handle(w, r) {
			return
		}
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/static/") {
		logging.SetRoute(r.Context(), "/static/")
		web.ServeStatic(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 32*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	language := web.SelectLanguage(r.Header.Get("Accept-Language"))
	w.Header().Set("Content-Language", language.Tag())
	w.Header().Set("Vary", "Accept-Language")
	_, pattern := a.mux.Handler(r)
	logging.SetRoute(ctx, pattern)
	if a.verifier.Verify(r, false) != nil {
		w.Header().Set("HX-Refresh", "true")
		reply(w, 401, map[string]string{"error": language.T("Your cloud session expired. Reload to sign in again.")})
		return
	}
	id, e := uuid.Parse(r.Header.Get("X-Auth-Request-User"))
	if e != nil || id == uuid.Nil {
		http.Error(w, language.T("Verified identity required."), 403)
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		if len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != a.cfg.Origin {
			reply(w, 403, map[string]string{"error": language.T("Submit this change from Watchtower.")})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	}
	a.mux.ServeHTTP(w, r.WithContext(context.WithValue(ctx, identityKey{}, identity{id, r.Header.Get("X-Auth-Request-Name"), a.verifier.IsAdmin(r)})))
}
func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func decode(r *http.Request, v any) bool {
	kind, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil || kind != "application/json" {
		return false
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}
func (a *Server) routes() {
	a.connectionRoutes()
	if a.cfg.TelegramEnabled {
		a.mux.HandleFunc("GET /admin/telegram", a.page)
		a.mux.HandleFunc("POST /telegram/{action}", a.telegramChange)
	}
	a.mux.HandleFunc("DELETE /notifications", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			IDs     []uuid.UUID
			Confirm bool
		}
		if !decode(r, &in) {
			failure(w, r, store.ErrConflict)
			return
		}
		if err := a.store.DeleteNotices(r.Context(), user(r).ID, in.IDs, in.Confirm); err != nil {
			failure(w, r, err)
			return
		}
		reply(w, 200, struct{}{})
	})
	a.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/monitors", 303) })
	for _, path := range []string{"/monitors", "/monitors/new", "/monitors/{id}", "/monitors/{id}/runs", "/monitors/{id}/runs/{run}", "/notifications"} {
		a.mux.HandleFunc("GET "+path, a.page)
	}
	for op, route := range map[string]string{"create": "POST /monitors", "save": "PATCH /monitors/{id}", "delete": "DELETE /monitors/{id}", "read": "POST /notifications/{id}/read", "preview": "POST /monitors/test"} {
		a.mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) { a.change(w, r, op) })
	}
	for _, op := range []string{"test", "runs", "pause", "resume", "reset-baseline", "clear-history"} {
		a.mux.HandleFunc("POST /monitors/{id}/"+op, func(w http.ResponseWriter, r *http.Request) { a.change(w, r, op) })
	}
}
func failure(w http.ResponseWriter, r *http.Request, e error) {
	status := 422
	message := e.Error()
	switch e {
	case sql.ErrNoRows:
		status = 404
		message = "This item is unavailable."
	case store.ErrConflict:
		status = 409
	case store.ErrConnection, store.ErrDisconnect, store.ErrScheduledConnection, store.ErrSchedulingOff, store.ErrScheduleResume:
		status = 409
	case store.ErrRate:
		status = 429
	case pipeline.ErrSteps, pipeline.ErrURL, store.ErrInvalid, store.ErrLimit, store.ErrFrequency, store.ErrBudget:
	default:
		var rate store.RateError
		if errors.As(e, &rate) {
			seconds := max(1, int((rate.After+time.Second-1)/time.Second))
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
			reply(w, 429, map[string]any{"error": web.SelectLanguage(r.Header.Get("Accept-Language")).T(store.ErrRate.Error()), "retryAt": rate.At.UTC()})
			return
		}
		status = 500
		message = "Could not complete the request. Try again."
		logging.Fail(r.Context(), slog.LevelError, "watchtower_state", e)
	}
	reply(w, status, map[string]string{"error": web.SelectLanguage(r.Header.Get("Accept-Language")).T(message)})
}

type input struct {
	Request           uuid.UUID
	Revision          int64
	Name              string
	Days              int
	Frequency         *int
	Steps             pipeline.Definition
	Previews, Confirm bool
}

func pathID(r *http.Request, key string) (uuid.UUID, error) {
	raw := r.PathValue(key)
	if raw == "" {
		return uuid.Nil, nil
	}
	id, e := uuid.Parse(raw)
	if e != nil || id == uuid.Nil || id.String() != raw {
		return uuid.Nil, sql.ErrNoRows
	}
	return id, nil
}
func (a *Server) change(w http.ResponseWriter, r *http.Request, op string) {
	ctx, o := r.Context(), user(r).ID
	id, e := pathID(r, "id")
	if e != nil {
		failure(w, r, e)
		return
	}
	var in input
	if !decode(r, &in) {
		failure(w, r, pipeline.ErrSteps)
		return
	}
	switch op {
	case "read":
		e = a.store.Read(ctx, o, id)
	case "preview", "test", "runs":
		if op == "runs" {
			in.Steps = nil
		} else if in.Steps == nil {
			failure(w, r, pipeline.ErrSteps)
			return
		}
		run, err := a.store.Observe(ctx, o, id, in.Request, in.Revision, in.Steps)
		if err != nil {
			failure(w, r, err)
			return
		}
		if op == "runs" {
			w.Header().Set("Location", "/monitors/"+id.String()+"/runs/"+run.ID.String())
			if a.collections != nil && run.Origin == "manual" {
				_ = a.store.Deliver(ctx, o, id, run.ID, in.Revision, a.collections)
			}
			run.Delivery, _ = a.store.Delivery(ctx, o, id, run.ID)
		}
		if op != "runs" && run.Failure != "" {
			reply(w, 422, map[string]any{"error": web.SelectLanguage(r.Header.Get("Accept-Language")).T(run.Failure), "run": run})
			return
		}
		reply(w, 200, run)
		return
	default:
		id, e = a.changeMonitor(ctx, o, id, op, in)
	}
	if e != nil {
		failure(w, r, e)
		return
	}
	status := 200
	if op == "create" {
		status = 201
	}
	reply(w, status, map[string]uuid.UUID{"id": id})
}

func (a *Server) changeMonitor(ctx context.Context, owner, id uuid.UUID, op string, in input) (uuid.UUID, error) {
	m := store.Monitor{Name: in.Name, Days: in.Days, Revision: in.Revision, Steps: in.Steps, Previews: in.Previews}
	if in.Frequency != nil {
		m.Frequency = *in.Frequency
	}
	var approved bool
	if op == "resume" || op == "save" && (in.Frequency == nil || !a.cfg.SchedulingEnabled) {
		current, err := a.store.Get(ctx, owner, id)
		if err != nil {
			return id, err
		}
		if in.Revision != current.Revision {
			return id, store.ErrConflict
		}
		if op == "save" {
			if in.Frequency == nil {
				m.Frequency = current.Frequency
			} else if m.Frequency > 0 && m.Frequency != current.Frequency {
				return id, store.ErrSchedulingOff
			}
		} else if current.Frequency > 0 && current.ScheduleState == "suspended" {
			if a.eligible == nil {
				return id, store.ErrSchedulingOff
			}
			ok, err := a.eligible(ctx, owner)
			if err != nil || !ok {
				return id, store.ErrScheduleResume
			}
			approved = true
		}
	}
	if op == "create" && m.Frequency > 0 && !a.cfg.SchedulingEnabled {
		return id, store.ErrSchedulingOff
	}
	return a.store.ChangeSchedule(ctx, owner, id, op, m, in.Confirm, approved)
}

type view struct {
	Telegram        *telegram.Settings
	ShowBotSettings bool
	web.Language
	Title, Home, Account, Screen, State    string
	User                                   identity
	Monitors                               []store.Monitor
	Monitor                                store.Monitor
	Notices                                []store.Notice
	FilterMonitor, Status, Days, NoticeIDs string
	Page, Total                            int
	Pages                                  []int
	Runs                                   []store.Run
	Next, Back                             int
	Connection                             *store.Connection
	CollectionsOrigin                      string
	Scheduling                             bool
	ScheduleCost                           int
	NextCheck                              *time.Time
}

func (a *Server) page(w http.ResponseWriter, r *http.Request) {
	ctx, o := r.Context(), user(r).ID
	v := view{Language: web.SelectLanguage(r.Header.Get("Accept-Language")), User: user(r), Home: a.cfg.LandingOrigin, Account: a.verifier.AccountURL(a.cfg.LandingOrigin)}
	v.CollectionsOrigin = a.cfg.CollectionsOrigin
	v.Scheduling = a.cfg.SchedulingEnabled
	v.ShowBotSettings = a.cfg.TelegramEnabled && v.User.Admin
	id, e := pathID(r, "id")
	if e != nil {
		failure(w, r, e)
		return
	}
	if r.URL.Path == "/admin/telegram" && !v.User.Admin {
		http.Error(w, v.T("Administrator access required."), http.StatusForbidden)
		return
	}
	if a.cfg.TelegramEnabled && (r.URL.Path == "/notifications" || r.URL.Path == "/admin/telegram" || id != uuid.Nil) {
		settings, err := a.store.Telegram.Settings(ctx, o, id)
		if err != nil {
			failure(w, r, err)
			return
		}
		v.Telegram = &settings
	}
	page := 1
	if raw := r.URL.Query().Get("page"); raw != "" {
		page, e = strconv.Atoi(raw)
		if e != nil || page < 1 || page > 100000 {
			failure(w, r, sql.ErrNoRows)
			return
		}
	}
	v.Back = page - 1
	switch r.URL.Path {
	case ingest.Callback:
		v.Screen = "connection-callback"
		v.Title = v.T("Finish connection")
	case "/monitors":
		v.Screen = "list"
		v.Title = v.T("Monitors")
		v.Monitors, e = a.store.List(ctx, o)
	case "/admin/telegram":
		v.Screen = "telegram-admin"
		v.Title = v.T("Telegram bot settings")
	case "/notifications":
		v.Screen = "inbox"
		v.Title = v.T("Inbox")
		q := r.URL.Query()
		v.FilterMonitor, v.Status, v.Days = q.Get("monitor"), q.Get("status"), q.Get("days")
		days := 0
		if v.Days != "" {
			days, e = strconv.Atoi(v.Days)
		}
		if e != nil || days < 0 || days > 30 || (v.Status != "" && v.Status != "read" && v.Status != "unread") {
			failure(w, r, sql.ErrNoRows)
			return
		}
		v.Monitors, e = a.store.List(ctx, o)
		if e != nil {
			break
		}
		found := v.FilterMonitor == ""
		for _, m := range v.Monitors {
			if m.ID.String() == v.FilterMonitor {
				found = true
			}
		}
		if !found {
			failure(w, r, sql.ErrNoRows)
			return
		}
		// Retention bounds the full selection to 1,000 notifications per owner.
		notices, err := a.store.Inbox(ctx, o, v.FilterMonitor, v.Status, days)
		if err != nil {
			failure(w, r, err)
			return
		}
		ids := make([]string, len(notices))
		for i, n := range notices {
			ids[i] = n.ID.String()
		}
		v.NoticeIDs = strings.Join(ids, ",")
		v.Total = len(notices)
		for i := 0; i < v.Total; i += 10 {
			v.Pages = append(v.Pages, len(v.Pages)+1)
		}
		v.Page = min(page, max(1, len(v.Pages)))
		start := (v.Page - 1) * 10
		v.Notices = notices[start:min(start+10, v.Total)]
		v.Back = v.Page - 1
		if v.Page < len(v.Pages) {
			v.Next = v.Page + 1
		}
	case "/monitors/new":
		v.Screen = "editor"
		v.Title = v.T("Create monitor")
		v.Monitor.Days = 7
	default:
		v.Monitor, e = a.store.Get(ctx, o, id)
		if e != nil {
			failure(w, r, e)
			return
		}
		v.Title = v.Monitor.Name
		v.Connection, e = a.store.Connection(ctx, o, id)
		if e != nil {
			failure(w, r, e)
			return
		}
		v.Screen = "editor"
		if strings.Contains(r.URL.Path, "/runs") {
			v.Screen = "history"
			run, err := pathID(r, "run")
			if err != nil {
				failure(w, r, err)
				return
			}
			v.Runs, e = a.store.History(ctx, o, id, run, page-1)
			if e == nil && strings.Contains(r.Header.Get("Accept"), "application/json") {
				reply(w, 200, v.Runs)
				return
			}
			if len(v.Runs) > 10 {
				v.Runs = v.Runs[:10]
				v.Next = page + 1
			}
		}
	}
	if e != nil {
		failure(w, r, e)
		return
	}
	if v.Screen == "editor" && (v.Scheduling || v.Monitor.Frequency > 0) {
		total, current, err := a.store.ScheduleUsage(ctx, o, id)
		if err != nil {
			failure(w, r, err)
			return
		}
		v.ScheduleCost = total - current
		v.NextCheck = v.Monitor.NextDue
		if v.Monitor.RetryAt != nil && (v.NextCheck == nil || v.Monitor.RetryAt.After(*v.NextCheck)) {
			v.NextCheck = v.Monitor.RetryAt
		}
	}
	raw, e := json.Marshal(v.Monitor)
	if e != nil {
		failure(w, r, e)
		return
	}
	v.State = string(raw)
	fragment := r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-History-Restore-Request") != "true"
	var out bytes.Buffer
	if e = web.Render(&out, v, fragment); e != nil {
		failure(w, r, e)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Vary", "Accept, Accept-Language, HX-Request, HX-History-Restore-Request")
	if fragment {
		w.Header().Set("HX-Push-Url", r.URL.RequestURI())
	}
	_, _ = w.Write(out.Bytes())
}
