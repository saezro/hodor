package admin

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/saezro/hodor/internal/auth"
	"github.com/saezro/hodor/internal/config"
	"github.com/saezro/hodor/internal/pin"
)

func (s *Server) handleCSRF(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, CSRFResponse{Token: s.csrfToken})
}

// stateKey mirrors internal/proxy.stateKey: grouped services share one
// switch, keyed by group name.
func stateKey(svc *config.Service) string { return svc.StateKey() }

// resolveKey resolves a CLI/API argument that may be a service name or a
// group name to the state-store key to act on.
func (s *Server) resolveKey(name string) (string, bool) {
	for i := range s.cfg().Services {
		if s.cfg().Services[i].Name == name {
			return stateKey(&s.cfg().Services[i]), true
		}
	}
	for i := range s.cfg().Services {
		if s.cfg().Services[i].Group == name {
			return name, true
		}
	}
	return "", false
}

func (s *Server) handleServicesList(w http.ResponseWriter, _ *http.Request) {
	out := make([]ServiceView, 0, len(s.cfg().Services))
	for i := range s.cfg().Services {
		svc := &s.cfg().Services[i]
		st, _ := s.state.Get(stateKey(svc))
		v := ServiceView{
			Name:  svc.Name,
			Title: svc.Title,
			Hosts: svc.Hosts,
			Mode:  svc.Mode,
			Group: svc.Group,
			Open:  st.Open,
		}
		if !st.Until.IsZero() {
			until := st.Until
			v.Until = &until
		}
		v.OpenedBy = st.OpenedBy
		v.Alternate = s.alternateView(svc)
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleServiceOpen(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	key, ok := s.resolveKey(name)
	if !ok {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "unknown service or group"})
		return
	}
	s.openService(w, r, key, s.actorLabel(r))
}

func (s *Server) handleServiceClose(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	key, ok := s.resolveKey(name)
	if !ok {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "unknown service or group"})
		return
	}
	s.closeService(w, key)
}

// alternateView is the alternate-entry part of GET /api/services, nil for a
// service without one.
func (s *Server) alternateView(svc *config.Service) *AlternateView {
	if svc.Alternate == nil {
		return nil
	}
	st, _ := s.state.Get(svc.AlternateKey())
	v := &AlternateView{
		Label:       svc.Alternate.Label,
		Description: svc.Alternate.Description,
		Hosts:       svc.Alternate.Hosts,
		Open:        st.Open,
		OpenedBy:    st.OpenedBy,
	}
	if st.Open && !st.Until.IsZero() {
		until := st.Until
		v.Until = &until
	}
	return v
}

// alternateService finds the service named name that has an alternate
// entry. Only an exact service name matches: never a group, and never a
// state key, so the alternate switch is reachable only through the
// dedicated panel endpoints below.
func (s *Server) alternateService(name string) (*config.Service, bool) {
	cfg := s.cfg()
	for i := range cfg.Services {
		if cfg.Services[i].Name == name && cfg.Services[i].Alternate != nil {
			return &cfg.Services[i], true
		}
	}
	return nil, false
}

// handleAlternateOpen answers POST /api/services/{name}/alternate/open. The
// alternate entry is always timed: a missing, empty or non-positive "for"
// is a 400, never "until closed", and so is any duration outside the
// configured durations.
func (s *Server) handleAlternateOpen(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.alternateService(r.PathValue("name"))
	if !ok {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "unknown service or no alternate entry"})
		return
	}
	var req OpenRequest
	if r.ContentLength != 0 {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	dur, err := time.ParseDuration(req.For)
	if req.For == "" || err != nil || dur <= 0 {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "the alternate entry needs a positive duration"})
		return
	}
	// Only the durations the panel offers (config durations) are accepted,
	// compared as parsed values ("60m" is "1h"): the alternate entry has no
	// other legitimate client, and this bounds how long it can stay open.
	if !s.allowedDuration(dur) {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "duration is not one of the configured durations"})
		return
	}
	key := svc.AlternateKey()
	if err := s.state.Open(key, dur, s.actorLabel(r)); err != nil {
		s.log.Error("alternate open failed", "key", key, "err", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "could not open"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// allowedDuration reports whether d equals one of the configured durations.
func (s *Server) allowedDuration(d time.Duration) bool {
	for _, c := range s.cfg().ParsedDurations {
		if c == d {
			return true
		}
	}
	return false
}

// handleAlternateClose answers POST /api/services/{name}/alternate/close.
func (s *Server) handleAlternateClose(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.alternateService(r.PathValue("name"))
	if !ok {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "unknown service or no alternate entry"})
		return
	}
	s.closeService(w, svc.AlternateKey())
}

// openService opens the state entry identified by key (a resolved
// service or group state key, see stateKey/resolveKey) for the
// duration in r's JSON body ({"for": "3h"}, empty = until closed),
// recording openedBy as who did it. Shared by the panel's
// /api/services/{name}/open and the scoped /api/v1/services/{name}/open.
func (s *Server) openService(w http.ResponseWriter, r *http.Request, key, openedBy string) {
	var req OpenRequest
	if r.ContentLength != 0 {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}

	var dur time.Duration
	if req.For != "" {
		d, err := time.ParseDuration(req.For)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid for duration"})
			return
		}
		dur = d
	}

	if err := s.state.Open(key, dur, openedBy); err != nil {
		s.log.Error("open failed", "key", key, "err", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "could not open"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// closeService closes the state entry identified by key. Shared by
// the panel's /api/services/{name}/close and the scoped
// /api/v1/services/{name}/close.
func (s *Server) closeService(w http.ResponseWriter, key string) {
	if err := s.state.Close(key); err != nil {
		s.log.Error("close failed", "key", key, "err", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "could not close"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePinsList(w http.ResponseWriter, _ *http.Request) {
	entries := s.pins.Pending()
	out := make([]PinView, 0, len(entries))
	for _, e := range entries {
		out = append(out, PinView{
			SessionID: e.SessionID,
			Service:   e.Service,
			CreatedAt: e.CreatedAt,
			ExpiresAt: e.ExpiresAt,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePinsApprove(w http.ResponseWriter, r *http.Request) {
	limitKey := clientLabel(r, s.cfg())
	if !s.pinLimit.Allow(limitKey) {
		writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: "too many attempts, try later"})
		return
	}

	var req ApprovePinRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid body"})
		return
	}
	entry, err := s.pins.Approve(req.Code)
	switch err {
	case nil:
		writeJSON(w, http.StatusOK, PinView{
			SessionID: entry.SessionID,
			Service:   entry.Service,
			CreatedAt: entry.CreatedAt,
			ExpiresAt: entry.ExpiresAt,
		})
	case pin.ErrNotFound:
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "no matching pending pin"})
	default:
		s.log.Error("pin approve failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "could not approve"})
	}
}

func (s *Server) handlePassesList(w http.ResponseWriter, _ *http.Request) {
	passes := s.state.Passes()
	out := make([]PassView, 0, len(passes))
	for _, p := range passes {
		out = append(out, PassView{
			ID:        p.ID,
			Service:   p.Service,
			CreatedAt: p.CreatedAt,
			Revoked:   p.Revoked,
			Label:     p.Label,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePassRevoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ok, err := s.state.RevokePass(id)
	if err != nil {
		s.log.Error("revoke failed", "id", id, "err", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "could not revoke"})
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "unknown pass"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleEventsList(w http.ResponseWriter, _ *http.Request) {
	events := s.state.Events()
	out := make([]EventView, 0, len(events))
	for _, e := range events {
		out = append(out, EventView{Time: e.Time, Message: e.Message})
	}
	writeJSON(w, http.StatusOK, out)
}

func clientLabel(r *http.Request, cfg *config.Config) string {
	ip := auth.ClientIP(r, cfg.Admin.ParsedProxies, cfg.Admin.TrustedHeader)
	if ip == nil {
		return "admin"
	}
	return ip.String()
}

// actorLabel is the label recorded as state.Entry.OpenedBy (and shown
// by the panel as "by <actor>") for an action performed through the
// panel's own /api/* (not /api/v1, which has its own v1Identity.openedBy):
// when r carries a trusted SSO header identity (see Server.headerUser),
// that identity is used so the panel shows the actual user instead of
// the reverse proxy's IP; otherwise it falls back to clientLabel.
func (s *Server) actorLabel(r *http.Request) string {
	if user, present, allowed := s.headerUser(r); present && allowed {
		return user
	}
	return clientLabel(r, s.cfg())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
