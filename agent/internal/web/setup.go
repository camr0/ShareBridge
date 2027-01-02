package web

import (
	"html/template"
	"net/http"
)

var setupTemplate = template.Must(template.ParseFS(embeddedFS, "templates/setup.html"))

func (ws *WebServer) setupHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Agent unavailable.", http.StatusServiceUnavailable)
		return
	}
	cfg := ws.daemon.GetConfig()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := setupTemplate.Execute(w, pageData{Config: *cfg, Integrations: ws.integrationRows(cfg)}); err != nil {
		http.Error(w, "Could not render setup.", http.StatusInternalServerError)
	}
}

func (ws *WebServer) saveSetupHandler(w http.ResponseWriter, r *http.Request) {
	if ws.daemon == nil {
		http.Error(w, "Agent unavailable.", http.StatusServiceUnavailable)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid setup form.", http.StatusBadRequest)
		return
	}
	ws.settingsMu.Lock()
	defer ws.settingsMu.Unlock()
	cfg := *ws.daemon.GetConfig()
	cfg.SetupPending = false
	form := r.PostForm
	if len(form) == 1 && len(form["skip"]) == 1 && form.Get("skip") == "true" {
		ws.saveDraft(w, cfg)
		return
	}
	if !form.Has("default_relay_only") {
		http.Error(w, "Select a connection mode.", http.StatusBadRequest)
		return
	}
	rows := ws.integrationRows(&cfg)
	allowed := map[string]bool{"default_relay_only": true}
	for _, row := range rows {
		if !form.Has(row.Switch) {
			http.Error(w, "Choose which integrations to enable.", http.StatusBadRequest)
			return
		}
		allowed[row.Switch] = true
		if form.Get(row.Switch) == "true" {
			for _, field := range row.Fields {
				allowed[field.Key] = true
			}
		} else if !row.Configured && form.Get(row.Switch) == "false" && len(form[row.Switch]) == 1 {
			// Leave the switch unset so adding credentials in Settings still enables the app.
			form.Del(row.Switch)
		}
	}
	for key := range form {
		if !allowed[key] {
			http.Error(w, "Unexpected setup field.", http.StatusBadRequest)
			return
		}
	}
	draft, err := settingsDraft(cfg, form)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for _, row := range rows {
		if form.Get(row.Switch) == "true" && !draft.Integration(row.ID).Configured {
			http.Error(w, "Enter the connection details for "+row.Name+".", http.StatusBadRequest)
			return
		}
	}
	ws.saveDraft(w, draft)
}
