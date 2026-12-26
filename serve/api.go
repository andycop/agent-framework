package serve

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/andycop/agent-framework/store"
)

// Helpers shared by every API file. Each feature's handlers live in their
// own file (runs_api.go, run_api.go, session_api.go, ...) and register their
// routes in routes.go's table from an init function.
//
// JSON shapes of the API: times are RFC 3339 in UTC; an empty string means
// not set (a run that has not ended).

func timeJSON(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// clip cuts s to at most n bytes without splitting a UTF-8 sequence.
func clip(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeRefusal writes a refused request: 403 with code "locked" when setup
// mode would have allowed it, otherwise 400.
func writeRefusal(w http.ResponseWriter, err error) {
	if errors.Is(err, errLocked) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error(), "code": "locked"})
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

// storeOr503 returns the store, or writes the error response and nil.
func (s *Server) storeOr503(w http.ResponseWriter) *store.DB {
	db, err := s.store()
	if errors.Is(err, errNoDB) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "no database at " + s.path + " yet: start a run with af run, or pass --db",
			"code":  "no_database",
		})
		return nil
	}
	if errors.Is(err, store.ErrSchemaTooOld) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": err.Error(), "code": "schema_too_old", "fix": s.upgradeFixText(),
		})
		return nil
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return nil
	}
	return db
}

func intParam(r *http.Request, name string, def, lo, hi int) int {
	v, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil {
		return def
	}
	return min(max(v, lo), hi)
}
