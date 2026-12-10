package server

import (
	"net/http"

	"github.com/yanolja/ogem/alerting"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/protocol"
)

// RegisterAlertsRoutes mounts the master-guarded operational alerting status
// endpoint on controlMux.
func (s *ModelProxy) RegisterAlertsRoutes(controlMux *http.ServeMux) {
	if s == nil || controlMux == nil {
		return
	}
	controlMux.HandleFunc("/v1/alerts/status", auth.Protect(s.MasterGuard(), s.HandleAlertsStatus))
}

// HandleAlertsStatus implements GET /v1/alerts/status returning recent operational
// alerts, active failure/latency episodes, and delivery counters.
func (s *ModelProxy) HandleAlertsStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	if am := s.getAlertMonitor(); am != nil && am.Enabled() {
		if err := writeJSON(w, am.Status()); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode alerts status response", "error", err)
		}
		return
	}

	disabled := alerting.StatusSnapshot{
		Enabled:        false,
		RecentAlerts:   []alerting.Alert{},
		ActiveEpisodes: []alerting.EpisodeStatus{},
	}
	if err := writeJSON(w, disabled); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode disabled alerts status response", "error", err)
	}
}
