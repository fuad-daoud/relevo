package serve

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// slowRequestThreshold is the latency past which the request log line goes
// out at WARN with the request's duration attached. Two seconds sits an order
// above healthy binding reads and below the remote prefetch deadline, so
// pre-deadline slowness on either side shows up in the log; bundle routes may
// trip it occasionally, which is acceptable one-line evidence.
var slowRequestThreshold = 2 * time.Second

type responseLogger struct {
	http.ResponseWriter
	status int
}

func (r *responseLogger) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code remote.Code, msg string) {
	writeJSON(w, status, remote.ErrorBody{
		Code:    code,
		Message: msg,
	})
}

// ownerLabel is the request log's owner field: the caller's label, or "-" when
// the request never authenticated at all -- the zero ClientID an auth failure
// leaves behind.
func ownerLabel(clients *Clients, caller remote.ClientID) string {
	if caller == "" {
		return "-"
	}
	return clients.LabelOf(caller)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/whoami", s.handleWhoAmI)
	mux.HandleFunc("POST /v1/bindings", s.handleCreateBinding)
	mux.HandleFunc("GET /v1/bindings", s.handleListBindings)
	mux.HandleFunc("GET /v1/bindings/{name}", s.handleGetBinding)
	mux.HandleFunc("POST /v1/bindings/{name}/done", s.handleDone)
	mux.HandleFunc("POST /v1/bindings/{name}/unbind", s.handleUnbind)
	mux.HandleFunc("POST /v1/bindings/{name}/stop", s.handleStop)
	mux.HandleFunc("POST /v1/bindings/{name}/resume", s.handleResume)
	mux.HandleFunc("POST /v1/bindings/{name}/checks", s.handleCreateCheck)
	mux.HandleFunc("GET /v1/bindings/{name}/checks/{id}", s.handleGetCheck)
	mux.HandleFunc("POST /v1/bindings/{name}/gate", s.handleSetGate)
	mux.HandleFunc("POST /v1/bindings/{name}/rounds", s.handleStartRound)
	mux.HandleFunc("GET /v1/bindings/{name}/rounds/{n}/files/{kind}", s.handleRoundFile)
	mux.HandleFunc("GET /v1/bindings/{name}/rounds/{n}/artifacts", s.handleRoundArtifacts)
	mux.HandleFunc("GET /v1/bindings/{name}/rounds/{n}/artifacts/{rel...}", s.handleRoundArtifact)
	mux.HandleFunc("GET /v1/bindings/{name}/rounds/{n}/bundle", s.handleRoundBundle)
	mux.HandleFunc("GET /v1/bindings/{name}/rounds/{n}/manifest", s.handleRoundManifest)
	mux.HandleFunc("GET /v1/bindings/{name}/rounds/{n}/content/{hash}", s.handleRoundContent)
	mux.HandleFunc("POST /v1/bindings/{name}/rounds/{n}/ack", s.handleAckRound)
	mux.HandleFunc("GET /v1/unconfirmed", s.handleUnconfirmed)
	history := (&History{db: s.cfg.DB, now: s.cfg.Now, runtime: s.runtime}).Handler()
	mux.Handle(remote.HistoryPath, history)
	mux.Handle(remote.HistoryPath+"/", history)
	mux.HandleFunc("POST /v1/bindings/{name}/unavailable", s.handleUnavailable)
	mux.HandleFunc("POST /v1/chains", s.handleCreateChain)
	mux.HandleFunc("GET /v1/chains/{name}", s.handleGetChain)
	mux.HandleFunc("POST /v1/chains/{name}/stop", s.handleStopChain)
	mux.HandleFunc("POST /v1/chains/{name}/resume", s.handleResumeChain)
	mux.HandleFunc("POST /v1/chains/{name}/done", s.handleDoneChain)
	mux.HandleFunc("POST /v1/unavailable", s.handleUnavailable)
	mux.HandleFunc("POST /v1/available", s.handleAvailable)

	// An older client asks these before it creates a binding.
	mux.HandleFunc("GET /v1/candidates", s.handleOlderClient)
	mux.HandleFunc("GET /v1/actors/{actor}", s.handleOlderClient)

	mux.HandleFunc("/v1/", s.handleNotFound)

	authenticatedMux := s.authenticate(mux)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every response says which audience scheme this server speaks, so a
		// client can tell a version refusal from a wrong-audience one.
		w.Header().Set(remote.HeaderAuthScheme, remote.AuthSchemeAudience)
		if !strings.HasPrefix(r.URL.Path, "/v1/") && r.URL.Path != "/v1" {
			writeErr(w, http.StatusUpgradeRequired, remote.CodeVersion, "this server speaks v1")
			return
		}

		rw := &responseLogger{ResponseWriter: w, status: http.StatusOK}
		started := time.Now()
		authenticatedMux.ServeHTTP(rw, r)
		elapsed := time.Since(started)

		owner := ownerLabel(s.clients, callerOf(r))
		attrs := []any{"method", r.Method, "path", r.URL.Path, "owner", owner, "status", rw.status}
		// client_version is informational: an absent header adds no attribute.
		if v := r.Header.Get(remote.HeaderClientVersion); v != "" {
			attrs = append(attrs, "client_version", v)
		}
		// One line per request either way: a slow one carries its duration at
		// WARN, so a client's retry and the server's slow line match by path.
		if elapsed >= slowRequestThreshold {
			slog.Warn("http request", append(attrs, "duration", elapsed)...)
		} else {
			slog.Info("http request", attrs...)
		}
	})
}

func (s *Server) handleWhoAmI(w http.ResponseWriter, r *http.Request) {
	caller := callerOf(r)
	label := s.clients.LabelOf(caller)
	who := remote.WhoAmI{
		ID:            caller,
		Label:         label,
		ServerVersion: remote.Version,
		Transports:    []string{"git-bundle"},
		// The server's own installation, not the caller's identity above.
		Installation:      s.cfg.Installation.ID,
		InstallationLabel: s.cfg.Installation.Label,
	}
	if rt, err := s.runtime(caller); err == nil {
		who.Features = []string{remote.FeatureTier, remote.FeatureQueue, remote.FeatureStop, remote.FeatureBuilder, remote.FeatureIdempotentSend, remote.FeatureAuthor, remote.FeatureRoles, remote.FeatureLabels, remote.FeatureReaders, remote.FeatureOrigin, remote.FeatureForce, remote.FeatureAccounts, remote.FeatureChainMember, remote.FeatureChain, remote.FeatureSubdir, remote.FeatureWorkflow, remote.FeatureCheck, remote.FeatureCleanup, remote.FeatureRoundSettings, remote.FeatureChainSettings}
		who.BuilderTier = string(relevo.ServedBuilderTier(rt))
		who.MaxTier = string(rt.Policy.MaxTierOrDefault())
		who.Harnesses, who.Logins = s.installedHarnesses(), loginNames(rt.Accounts)
		c, _ := s.census()
		budget, k, _ := s.admissionInputs(c.RunningRounds)
		view := s.buildersViewFor(c, budget, k)
		who.Builders = &view
		who.Builders.Scopes = s.cfg.Scope != nil
		if s.cfg.Scope != nil {
			who.Builders.Slice = s.cfg.Scope.Slice
			who.Builders.Quota = s.cfg.Scope.CPUQuota
		}
	}
	writeJSON(w, http.StatusOK, who)
}

func (s *Server) handleOlderClient(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusUpgradeRequired, remote.CodeVersion, upgradeSender)
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusNotFound, remote.CodeNotFound, "not found")
}
