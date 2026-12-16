package web

import (
	"fmt"
	"html/template"
	"net/http"
)

var trafficTemplate = template.Must(template.ParseFS(embeddedFS, "templates/traffic.html"))

type trafficData struct {
	Average string
	Speed   string
	Direct  string
	Relay   string
}

func (ws *WebServer) trafficWidgetHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	snapshot := ws.daemon.Traffic()
	data := trafficData{
		Average: "—",
		Speed:   "Idle",
		Direct:  formatSI(snapshot.Last30Days.Direct, "B"),
		Relay:   formatSI(snapshot.Last30Days.Relay, "B"),
	}
	if snapshot.AverageBytesPerSecond > 0 {
		data.Average = formatSI(snapshot.AverageBytesPerSecond*8, "bps")
	}
	if snapshot.BytesPerSecond > 0 {
		data.Speed = formatSI(snapshot.BytesPerSecond*8, "bps")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := trafficTemplate.ExecuteTemplate(w, "traffic", data); err != nil {
		http.Error(w, fmt.Sprintf("render traffic: %v", err), http.StatusInternalServerError)
	}
}

// formatSI uses decimal prefixes to match the relay quota's gigabytes.
func formatSI(n int64, unit string) string {
	value, prefix := float64(n), ""
	for _, next := range []string{"k", "M", "G", "T"} {
		if value < 999.95 {
			break
		}
		value, prefix = value/1000, next
	}
	if prefix == "" {
		return fmt.Sprintf("%d %s", n, unit)
	}
	return fmt.Sprintf("%.1f %s%s", value, prefix, unit)
}
