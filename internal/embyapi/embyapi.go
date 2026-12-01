// Package embyapi holds the Emby-compatible protocol surface. M0 only
// implements System/Info/Public; everything else is counted as unhandled
// so later milestones can prioritize by real client demand.
package embyapi

import (
	"encoding/json"
	"net/http"

	"nova-server/internal/unhandled"
)

// Handler serves /emby/* routes.
type Handler struct {
	ServerName string
	Version    string
	Unhandled  *unhandled.Tracker
}

// ServeHTTP routes Emby-compatible requests.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/emby/System/Info/Public", "/System/Info/Public":
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"LocalAddress":           "",
			"ServerName":             h.ServerName,
			"Version":                h.Version,
			"ProductName":            "NovaServer",
			"OperatingSystem":        "Linux",
			"Id":                     "novaserver",
			"StartupWizardCompleted": true,
		})
	default:
		if h.Unhandled != nil {
			h.Unhandled.Record(r.Method + " " + r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "not implemented"})
	}
}
