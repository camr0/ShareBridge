package web

import (
	"fmt"
	"log"
	"net/http"
	"strconv"

	"sharebridge/gateway/internal/config"
	"sharebridge/gateway/internal/history"
)

type activityRow struct {
	history.Entry
	Label, Size, When string
}

func (ws *WebServer) activity(code, kind string, limit int) []activityRow {
	if ws.daemon == nil {
		return nil
	}
	entries := ws.daemon.History().Recent(code, kind, limit)
	rows := make([]activityRow, 0, len(entries))
	for _, e := range entries {
		row := activityRow{Entry: e, When: e.End.Local().Format("Jan 2, 15:04:05 MST"), Label: "Viewed"}
		if e.Kind == "download" {
			row.Label = "Failed"
			switch e.Result {
			case "sent":
				row.Label = "Sent"
			case "cancelled":
				row.Label = "Cancelled"
			}
			row.Size = formatSI(e.Bytes, "B")
		}
		rows = append(rows, row)
	}
	return rows
}

func formatHistoryLimits(cfg *config.Config) string {
	entries := strconv.Itoa(cfg.HistoryEntries)
	if n := len(entries) - 3; n > 0 {
		entries = entries[:n] + "," + entries[n:]
	}
	return fmt.Sprintf("%s entries for up to %d days", entries, cfg.HistoryDays)
}

func (ws *WebServer) historyHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	limits := ""
	if ws.daemon != nil {
		limits = formatHistoryLimits(ws.daemon.GetConfig())
	}
	ws.renderPage(w, "history.html", pageData{HistoryLimits: limits, Title: "History", ActivePage: "history", Unprotected: ws.password == "", Activity: ws.activity("", "", 0)})
}

func (ws *WebServer) recentDownloadsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	renderFragment(w, "recent-downloads", ws.activity("", "download", 5))
}

func (ws *WebServer) clearHistoryHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Gateway unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := ws.daemon.History().Clear(); err != nil {
		log.Printf("clear history: %v", err)
		http.Error(w, "Could not clear history. Check the gateway log.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("HX-Refresh", "true")
	w.WriteHeader(http.StatusNoContent)
}
