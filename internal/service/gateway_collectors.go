package service

import (
	"fmt"
	"net/http"

	"dif/internal/gateway"
)

// The collectors calls are a no-op shim. The Assimbly gateway ships the
// events of a flow (logs, route and step events) to Elasticsearch with
// "collectors" its client registers around an install; the Fluxygen app's
// install fails when adding one is not answered with a 2xx. DIF has no
// collectors: these routes exist only so that the app's install does not
// fail. They read the body (so the body cap applies), ignore it and answer
// 200.

// collectorsIgnored is the message of every answer of the collectors shim.
const collectorsIgnored = "collectors are not supported; ignored"

// gatewayCollectorsRoutes registers the no-op shim of the two collectors
// calls of the Fluxygen app.
func (s *Service) gatewayCollectorsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/integration/collectors/add", s.serveCollectors("add", "/integration/collectors/add"))
	mux.HandleFunc("DELETE /api/integration/collectors/remove", s.serveCollectors("remove", "/integration/collectors/remove"))
}

// serveCollectors answers a collectors call, a no-op shim: it reads and
// ignores the body, logs the call (never the body) and answers 200 with an
// envelope that says nothing was done.
func (s *Service) serveCollectors(action, path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		accept := r.Header.Get("Accept")
		_, status := readGatewayBody(r)
		switch status {
		case http.StatusRequestEntityTooLarge:
			gateway.Write(w, accept, status, path, fmt.Sprintf("the body is larger than %d bytes", s.options.MaxBytes))
			return
		case http.StatusBadRequest:
			gateway.Write(w, accept, status, path, "the body did not read")
			return
		}
		user, _ := gatewayUser(r)
		s.logger.Info("gateway collectors call ignored", "action", action, "user", logName(user.Name))
		gateway.Write(w, accept, http.StatusOK, path, collectorsIgnored)
	}
}
