package serve

import "net/http"

func init() {
	addRoutes(route{"GET /api/session", (*Server).handleSession})
}

// sessionJSON tells the page the server's mode. It never carries the token:
// the page already has it (from the URL af serve printed), or it could not
// have reached this endpoint.
type sessionJSON struct {
	Write       bool   `json:"write"`
	Setup       bool   `json:"setup"`
	TokenHeader string `json:"token_header"`
	// PeerChecked: write requests are checked to come from this local user
	// (Linux). Without it the token alone grants write.
	PeerChecked bool `json:"peer_checked"`
	// AgentMayStart: af serve --agent-may-start, so af.write.* may start
	// runs and forks. Read-only: set only by the process flag.
	AgentMayStart bool `json:"agent_may_start"`
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, sessionJSON{Write: s.write, Setup: s.setup, TokenHeader: TokenHeader, PeerChecked: s.PeerChecked(), AgentMayStart: s.agentMayStart})
}
