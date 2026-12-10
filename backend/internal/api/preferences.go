package api

import (
	"encoding/json"
	"io"
	"net/http"
)

// handleGetAppPrefs: GET /api/preferences
func (s *Server) handleGetAppPrefs(w http.ResponseWriter, r *http.Request) {
	writeRaw(w, s.cfg.App())
}

// handlePutAppPrefs: PUT /api/preferences  (body = the full app prefs JSON)
//
// This blob is best-effort and frontend-owned: the browser mirrors it here
// with an unordered fire-and-forget PUT. It deliberately does NOT touch the
// /mcp security gate anymore — that moved to its own ordered, awaited
// endpoint (handlePutMCPGate) precisely because riding this channel let two
// quick toggles land out of order and desync the gate from the UI.
func (s *Server) handlePutAppPrefs(w http.ResponseWriter, r *http.Request) {
	raw, err := readJSONBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.cfg.SetApp(raw); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeRaw(w, raw)
}

// handleGetMCPGate: GET /api/mcp/gate — the current /mcp security gate as a
// canonical {enabled, allowWrite, readOnlyContexts, readDisabledContexts}
// object. The frontend adopts this verbatim at startup (server wins): the
// gate is a security control, so the persisted backend value is the source
// of truth, not the browser's localStorage.
func (s *Server) handleGetMCPGate(w http.ResponseWriter, r *http.Request) {
	writeRaw(w, canonicalGate(gatePayloadFromRaw(resolveMCPGate(s.cfg))))
}

// handlePutMCPGate: PUT /api/mcp/gate — the ONE writer of the /mcp gate.
// Body is a partial patch ({"enabled":true} on its own is fine); it's
// merged onto the current persisted gate, the enabled/allowWrite invariant
// is applied, and the result is persisted AND pushed into the live
// s.mcpFlags before the response returns. The frontend awaits this call and
// surfaces failures, so the UI can never silently claim a state the backend
// didn't accept.
func (s *Server) handlePutMCPGate(w http.ResponseWriter, r *http.Request) {
	patch, err := readJSONBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	merged, err := mergeGate(resolveMCPGate(s.cfg), patch)
	if err == nil && gatePayloadFromRaw(patch).ContextAliases != nil {
		err = s.validateAliases(gatePayloadFromRaw(merged).aliases())
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.cfg.SetMCPGate(merged); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.mcpFlags.applyFromGate(merged)
	audit(r, "mcp-gate-write")
	writeRaw(w, merged)
}

// handleGetClusterPrefs: GET /api/contexts/{ctx}/preferences
func (s *Server) handleGetClusterPrefs(w http.ResponseWriter, r *http.Request) {
	writeRaw(w, s.cfg.Cluster(r.PathValue("ctx")))
}

// handlePutClusterPrefs: PUT /api/contexts/{ctx}/preferences
func (s *Server) handlePutClusterPrefs(w http.ResponseWriter, r *http.Request) {
	raw, err := readJSONBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.cfg.SetCluster(r.PathValue("ctx"), raw); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeRaw(w, raw)
}

// handleGetMCPToken: GET /api/mcp/token — the bearer token /mcp requires via
// the X-Netsk8-MCP-Token header (see mcp.go).
//
// This is the same trust boundary as everything else under /api/ (decoded
// Secret values, manifest edits, exec) — no *stronger* gate is added here,
// and it can't meaningfully be: with AUTH_PASSWORD unset, nothing on this
// loopback port can tell "the browser tab this user opened" apart from any
// other local process, so a credential handed out over that same channel
// is only ever as protected as the channel itself. The token still has
// real value (it stops an MCP client from trivially discovering a
// write-capable server by port-scanning, and composes with AUTH_PASSWORD
// for an actual boundary when that's set — see the README's Security
// model) — it just isn't a substitute for AUTH_PASSWORD. Audited like the
// other sensitive reads (Secret values, exec) for the same reason: no
// stronger gate exists in the default posture, so a log trail of who
// asked is the best available signal.
func (s *Server) handleGetMCPToken(w http.ResponseWriter, r *http.Request) {
	token, err := s.cfg.MCPToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	audit(r, "mcp-token-read")
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

// handleRegenerateMCPToken: POST /api/mcp/token/regenerate — invalidates the
// current token, e.g. after a suspected leak. Any client (including the
// currently-connected GUI's own /mcp session) using the old token stops
// working until reconfigured with the new one.
func (s *Server) handleRegenerateMCPToken(w http.ResponseWriter, r *http.Request) {
	token, err := s.cfg.RegenerateMCPToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	audit(r, "mcp-token-regenerate")
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

// readJSONBody reads and validates a JSON request body (≤256 KiB).
func readJSONBody(r *http.Request) (json.RawMessage, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	if !json.Valid(body) {
		return nil, errInvalidJSON
	}
	return json.RawMessage(body), nil
}

func writeRaw(w http.ResponseWriter, raw json.RawMessage) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw) //nolint:gosec // application/json response, not rendered as HTML
}

type jsonError struct{}

func (jsonError) Error() string { return "invalid JSON body" }

var errInvalidJSON = jsonError{}
