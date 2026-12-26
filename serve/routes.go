package serve

import (
	"fmt"
	"net/http"
	"strings"
)

// A route is one entry in the server's route table. Each feature file adds
// its own routes from an init function:
//
//	func init() {
//		addRoutes(
//			route{"GET /api/board/{id}", (*Server).handleBoard},
//			route{"POST /api/board/{id}/tasks", (*Server).handleAddTask},
//		)
//	}
//
// The pattern is a net/http ServeMux pattern and must start with a method, so
// no route silently accepts every method. A non-GET route is a write route:
// the guard in guard.go refuses it unless the server runs in write mode, and
// in write mode it requires the per-process token and a same-origin request
// before the handler runs. Handlers never need to check that themselves.
//
// Routes added with addWriteRoutes instead exist only in write mode: in a
// read-only server they are not registered at all, GET included, so a
// read-only viewer exposes nothing about launching or settings.
type route struct {
	pattern string
	serve   func(s *Server, w http.ResponseWriter, r *http.Request)
}

// routeEntry is a route in the table.
type routeEntry struct {
	route
	writeOnly bool
}

// routes is the table every Handler is built from. It is filled by init
// functions and never changed afterwards.
var routes []routeEntry

// addRoutes appends to the route table. It panics on a pattern without a
// method or on a pattern registered twice, so a mistake fails at start-up
// (and in every test) instead of at request time.
func addRoutes(rs ...route) { add(false, rs) }

// addWriteRoutes appends routes that exist only in write mode.
func addWriteRoutes(rs ...route) { add(true, rs) }

func add(writeOnly bool, rs []route) {
	for _, r := range rs {
		if err := checkPattern(r.pattern); err != nil {
			panic(err)
		}
		for _, have := range routes {
			if have.pattern == r.pattern {
				panic(fmt.Sprintf("serve: route %q registered twice", r.pattern))
			}
		}
		if _, p, _ := strings.Cut(r.pattern, " "); strings.TrimSuffix(strings.TrimSuffix(p, "{$}"), "/") == ClaimPath {
			panic(fmt.Sprintf("serve: route %q would shadow the claim route, which is served before the token check", r.pattern))
		}
		if r.serve == nil {
			panic(fmt.Sprintf("serve: route %q has no handler", r.pattern))
		}
		routes = append(routes, routeEntry{r, writeOnly})
	}
}

// methods a route may name. HEAD and OPTIONS are left out on purpose: the
// guard refuses them, so a route for them could never be reached.
var routeMethods = map[string]bool{
	http.MethodGet: true, http.MethodPost: true, http.MethodPut: true,
	http.MethodPatch: true, http.MethodDelete: true,
}

func checkPattern(p string) error {
	method, path, ok := strings.Cut(p, " ")
	if !ok || !routeMethods[method] {
		return fmt.Errorf("serve: route %q must start with one of GET, POST, PUT, PATCH or DELETE", p)
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("serve: route %q: path must start with /", p)
	}
	return nil
}

// mux builds the request router from the route table, plus a JSON 404 for
// everything else.
func (s *Server) mux() *http.ServeMux {
	mux := http.NewServeMux()
	for _, rt := range routes {
		if rt.writeOnly && !s.write {
			continue
		}
		serve, pattern := rt.serve, rt.pattern
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			s.recorded(pattern, w, r, func(w http.ResponseWriter, r *http.Request) { serve(s, w, r) })
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})
	return mux
}
