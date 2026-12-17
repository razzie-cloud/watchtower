package app

import (
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/razzie-cloud/watchtower/internal/ingest"
	"github.com/razzie-cloud/watchtower/internal/store"
)

func (a *Server) connectionRoutes() {
	a.mux.HandleFunc("GET "+ingest.Callback, a.page)
	a.mux.HandleFunc("POST /monitors/{id}/connections", a.beginConnection)
	a.mux.HandleFunc("POST /connections/collections/complete", a.completeConnection)
	a.mux.HandleFunc("POST /monitors/{id}/connections/{action}", a.connectionControl)
	a.mux.HandleFunc("POST /monitors/{id}/runs/{run}/retry-delivery", a.retryDelivery)
}
func connectionDecode(r *http.Request, v any) bool {
	raw, e := io.ReadAll(io.LimitReader(r.Body, ingest.ControlLimit+1))
	return e == nil && len(raw) <= ingest.ControlLimit && r.Header.Get("Content-Type") == "application/json" && ingest.Object(raw, v) == nil
}
func (a *Server) beginConnection(w http.ResponseWriter, r *http.Request) {
	id, e := pathID(r, "id")
	if e != nil {
		failure(w, r, e)
		return
	}
	var in struct {
		Revision int64  `json:"revision"`
		Trigger  string `json:"trigger"`
	}
	if !connectionDecode(r, &in) || a.collections == nil {
		failure(w, r, store.ErrConnection)
		return
	}
	destination, e := a.store.BeginPairing(r.Context(), user(r).ID, id, in.Revision, in.Trigger, a.cfg.CollectionsOrigin)
	if e != nil {
		failure(w, r, e)
		return
	}
	reply(w, 201, map[string]string{"destination": destination})
}
func (a *Server) completeConnection(w http.ResponseWriter, r *http.Request) {
	var in struct {
		State string `json:"state"`
		Code  string `json:"code"`
	}
	if !connectionDecode(r, &in) || a.collections == nil {
		failure(w, r, store.ErrConnection)
		return
	}
	exchange, e := a.store.ClaimPairing(r.Context(), user(r).ID, in.State, in.Code)
	if e != nil {
		failure(w, r, e)
		return
	}
	cred, e := a.collections.Exchange(r.Context(), exchange)
	if e != nil {
		failure(w, r, store.ErrConnection)
		return
	}
	id, _ := uuid.Parse(exchange.Monitor)
	if e = a.store.SaveCredential(r.Context(), user(r).ID, exchange, cred); e != nil {
		_ = a.collections.Control(r.Context(), "revoke", cred.GrantID, cred.Secret)
		failure(w, r, e)
		return
	}
	m, e := a.store.Get(r.Context(), user(r).ID, id)
	if e != nil {
		failure(w, r, e)
		return
	}
	c, e := a.store.ConnectionAction(r.Context(), user(r).ID, id, m.Revision, "finish", false)
	if e == nil {
		outcome := c.Send(r.Context(), a.collections, "activate")
		e = a.store.FinishConnection(r.Context(), user(r).ID, id, c, outcome)
	}
	// The credential is durable now. Ambiguous activation remains visible as Finish.
	if e != nil && e != store.ErrConnection {
		failure(w, r, e)
		return
	}
	reply(w, 200, map[string]string{"destination": "/monitors/" + id.String()})
}
func (a *Server) connectionControl(w http.ResponseWriter, r *http.Request) {
	id, e := pathID(r, "id")
	if e != nil {
		failure(w, r, e)
		return
	}
	var in struct {
		Revision int64 `json:"revision"`
		Confirm  bool  `json:"confirm"`
	}
	if !connectionDecode(r, &in) {
		failure(w, r, store.ErrConnection)
		return
	}
	action := r.PathValue("action")
	c, e := a.store.ConnectionAction(r.Context(), user(r).ID, id, in.Revision, action, in.Confirm)
	if e != nil {
		failure(w, r, e)
		return
	}
	if (action == "finish" || action == "disconnect") && a.collections != nil {
		operation := "activate"
		if action == "disconnect" {
			operation = "revoke"
		}
		outcome := c.Send(r.Context(), a.collections, operation)
		if e = a.store.FinishConnection(r.Context(), user(r).ID, id, c, outcome); e != nil {
			failure(w, r, e)
			return
		}
	}
	reply(w, 200, map[string]bool{"saved": true})
}
func (a *Server) retryDelivery(w http.ResponseWriter, r *http.Request) {
	id, e := pathID(r, "id")
	if e != nil {
		failure(w, r, e)
		return
	}
	run, e := pathID(r, "run")
	if e != nil {
		failure(w, r, e)
		return
	}
	var in struct {
		Revision int64 `json:"revision"`
	}
	if !connectionDecode(r, &in) || a.collections == nil {
		failure(w, r, store.ErrConnection)
		return
	}
	if e = a.store.Deliver(r.Context(), user(r).ID, id, run, in.Revision, a.collections); e != nil {
		failure(w, r, e)
		return
	}
	history, e := a.store.History(r.Context(), user(r).ID, id, run, 0)
	if e != nil {
		failure(w, r, e)
		return
	}
	reply(w, 200, history[0])
}
