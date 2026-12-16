package web

import (
	"log"
	"net/http"

	"sharebridge/agent/internal/history"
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

func (ws *WebServer) historyHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ws.renderPage(w, "history.html", pageData{Title: "History", ActivePage: "history", Unprotected: ws.password == "", Activity: ws.activity("", "", 0)})
}

func (ws *WebServer) recentDownloadsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	renderFragment(w, "recent-downloads", ws.activity("", "download", 5))
}

func (ws *WebServer) clearHistoryHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Agent unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := ws.daemon.History().Clear(); err != nil {
		log.Printf("clear history: %v", err)
		http.Error(w, "Could not clear history. Check the agent log.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("HX-Refresh", "true")
	w.WriteHeader(http.StatusNoContent)
}
