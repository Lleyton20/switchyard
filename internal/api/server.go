// Package api exposes the flag store over HTTP using only net/http
// and its Go 1.22+ method-and-pattern routing.
package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Lleyton20/switchyard/internal/flags"
)

// Server wires a flags.Store to HTTP routes.
type Server struct {
	store *flags.Store
	mux   *http.ServeMux
}

// NewServer builds the routing table:
//
//	POST   /flags          create a flag
//	GET    /flags          list flags
//	GET    /flags/{key}    get one flag
//	PUT    /flags/{key}    replace a flag
//	DELETE /flags/{key}    delete a flag
//	POST   /evaluate       evaluate a flag for a subject
//	GET    /audit          audit log (oldest first)
//	GET    /metrics        evaluation counters
//	GET    /healthz        liveness probe
func NewServer(store *flags.Store) *Server {
	s := &Server{store: store, mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /flags", s.createFlag)
	s.mux.HandleFunc("GET /flags", s.listFlags)
	s.mux.HandleFunc("GET /flags/{key}", s.getFlag)
	s.mux.HandleFunc("PUT /flags/{key}", s.updateFlag)
	s.mux.HandleFunc("DELETE /flags/{key}", s.deleteFlag)
	s.mux.HandleFunc("POST /evaluate", s.evaluate)
	s.mux.HandleFunc("GET /audit", s.audit)
	s.mux.HandleFunc("GET /metrics", s.metrics)
	s.mux.HandleFunc("GET /healthz", s.healthz)
	return s
}

// Handler returns the root handler (the mux itself).
func (s *Server) Handler() http.Handler { return s.mux }

// actor identifies who made a mutation for the audit log. There is
// no authentication in this service (see README limitations), so
// this is a self-declared label, not a verified identity.
func actor(r *http.Request) string {
	if a := strings.TrimSpace(r.Header.Get("X-Actor")); a != "" {
		return a
	}
	return "api"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// decodeJSON reads one JSON object with a size cap and unknown-field
// rejection, so typos in field names fail loudly instead of being
// silently dropped.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// storeError maps store errors to HTTP statuses.
func storeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, flags.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, flags.ErrExists):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, flags.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func (s *Server) createFlag(w http.ResponseWriter, r *http.Request) {
	var f flags.Flag
	if !decodeJSON(w, r, &f) {
		return
	}
	created, err := s.store.Create(f, actor(r))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) listFlags(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"flags": s.store.List()})
}

func (s *Server) getFlag(w http.ResponseWriter, r *http.Request) {
	f, err := s.store.Get(r.PathValue("key"))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, f)
}

func (s *Server) updateFlag(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var f flags.Flag
	if !decodeJSON(w, r, &f) {
		return
	}
	if f.Key != "" && f.Key != key {
		writeError(w, http.StatusBadRequest, "body key does not match path key")
		return
	}
	updated, err := s.store.Update(key, f, actor(r))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) deleteFlag(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Delete(r.PathValue("key"), actor(r)); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) evaluate(w http.ResponseWriter, r *http.Request) {
	var req flags.Request
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.FlagKey) == "" {
		writeError(w, http.StatusBadRequest, "flag_key is required")
		return
	}
	if strings.TrimSpace(req.SubjectID) == "" {
		writeError(w, http.StatusBadRequest, "subject_id is required")
		return
	}
	// Unknown flag -> 200 with value=false, reason=flag_not_found.
	// Evaluation is on the caller's hot path; a missing flag must
	// degrade to "off", not to an error the caller has to handle.
	writeJSON(w, http.StatusOK, s.store.Evaluate(req))
}

func (s *Server) audit(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"audit": s.store.Audit()})
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.Metrics())
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
