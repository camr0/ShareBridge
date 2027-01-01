package web

import (
	"fmt"
	"html/template"
	"net/http"
	"strings"

	"sharebridge/gateway/internal/traffic"
)

var trafficTemplate = template.Must(template.ParseFS(embeddedFS, "templates/traffic.html"))

type uploadCard struct {
	Name, Speed, Unit, Average, Sent string
	Points                           string
	TipY                             int
}

func newUploadCard(name string, speed, average, sent, peak int64, rates [traffic.GraphPoints]int64) uploadCard {
	card := uploadCard{Name: name, Speed: "Idle", Average: "—", Sent: formatSI(sent, "B")}
	if speed > 0 {
		card.Speed, card.Unit, _ = strings.Cut(formatSI(speed*8, "bps"), " ")
		card.Speed = strings.TrimSuffix(card.Speed, ".0")
	}
	if average > 0 {
		card.Average = formatSI(average*8, "bps")
	}
	// Both graphs use the same peak and an SVG viewBox of 180 by 48.
	var points strings.Builder
	for i, rate := range rates {
		card.TipY = 45 - int(42*rate/peak)
		if i > 0 {
			points.WriteByte(' ')
		}
		fmt.Fprintf(&points, "%d,%d", i*3, card.TipY)
	}
	card.Points = points.String()
	return card
}

func (ws *WebServer) trafficWidgetHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s := ws.daemon.Traffic()
	var direct, relay [traffic.GraphPoints]int64
	peak := int64(1)
	for i, rate := range s.Recent {
		direct[i], relay[i] = rate.Direct, rate.Relay
		peak = max(peak, rate.Direct, rate.Relay)
	}
	data := []uploadCard{
		newUploadCard("Direct", s.BytesPerSecond.Direct, s.AverageBytesPerSecond.Direct, s.Last30Days.Direct, peak, direct),
		newUploadCard("Relay", s.BytesPerSecond.Relay, s.AverageBytesPerSecond.Relay, s.Last30Days.Relay, peak, relay),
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
