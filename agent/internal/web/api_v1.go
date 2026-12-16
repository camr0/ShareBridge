package web

import (
	"encoding/json"
	"log"
	"net/http"
	"time"
)

type v1ShareResponse struct {
	Code         string    `json:"code"`
	PublicURL    string    `json:"public_url"`
	ShareURL     string    `json:"share_url"`
	FileID       string    `json:"file_id"`
	Downloads    int       `json:"downloads"`
	MaxDownloads int       `json:"max_downloads"`
	RelayOnly    bool      `json:"relay_only"`
	ExpiresAt    time.Time `json:"expires_at"`
	CreatedAt    time.Time `json:"created_at"`
}

type v1CreateShareRequest struct {
	ShareURL     string `json:"share_url"`
	ShareType    string `json:"share_type"`
	Password     string `json:"password"`
	ExpiryHours  int    `json:"expiry_hours"`
	MaxDownloads int    `json:"max_downloads"`
	RelayOnly    bool   `json:"relay_only"`
}

type v1CreateShareResponse struct {
	Code      string    `json:"code"`
	PublicURL string    `json:"public_url"`
	ExpiresAt time.Time `json:"expires_at"`
}

type v1SettingsResponse struct {
	DefaultExpiryHours  int  `json:"default_expiry_hours"`
	DefaultMaxDownloads int  `json:"default_max_downloads"`
	DefaultRelayOnly    bool `json:"default_relay_only"`
	TURNAvailable       bool `json:"turn_available"`
}

type v1ErrorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeV1Error(w http.ResponseWriter, status int, msg, code string) {
	writeJSON(w, status, v1ErrorResponse{Error: msg, Code: code})
}

func (ws *WebServer) requireDaemonV1(w http.ResponseWriter) bool {
	if ws.daemon == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "Service unavailable", "UNAVAILABLE")
		return false
	}
	return true
}

func (ws *WebServer) v1ListSharesHandler(w http.ResponseWriter, r *http.Request) {
	if !ws.requireDaemonV1(w) {
		return
	}
	fileID := r.URL.Query().Get("file_id")
	sigURL := ws.daemon.GetConfig().SignalingURL
	shares := []v1ShareResponse{}
	for _, session := range ws.daemon.ListSessions() {
		s := session.Snapshot()
		if fileID != "" && s.FileID != fileID {
			continue
		}
		shares = append(shares, v1ShareResponse{
			Code:         s.Code,
			PublicURL:    derivePublicURL(sigURL, s.Code, s.ShareType),
			ShareURL:     s.ShareURL,
			FileID:       s.FileID,
			Downloads:    s.Downloads,
			MaxDownloads: s.MaxDownloads,
			RelayOnly:    s.RelayOnly,
			ExpiresAt:    s.ExpiresAt,
			CreatedAt:    s.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, shares)
}

func (ws *WebServer) v1CreateShareHandler(w http.ResponseWriter, r *http.Request) {
	if !ws.requireDaemonV1(w) {
		return
	}
	var req v1CreateShareRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeV1Error(w, http.StatusBadRequest, "Invalid request body", "BAD_REQUEST")
		return
	}
	if req.ShareURL == "" {
		writeV1Error(w, http.StatusBadRequest, "share_url is required", "BAD_REQUEST")
		return
	}
	if req.ShareType == "" {
		writeV1Error(w, http.StatusBadRequest, "share_type is required", "BAD_REQUEST")
		return
	}
	cfg := ws.daemon.GetConfig()
	if err := validateShareType(req.ShareType, cfg); err != nil {
		writeV1Error(w, http.StatusBadRequest, err.Error(), "BAD_REQUEST")
		return
	}

	expiryHours := req.ExpiryHours
	if expiryHours <= 0 {
		expiryHours = cfg.DefaultExpiry
	}
	code, err := ws.daemon.CreateSession(
		r.Context(), req.ShareURL, req.ShareType, req.Password,
		time.Duration(expiryHours)*time.Hour, req.MaxDownloads, req.RelayOnly,
	)
	if err != nil {
		if isValidationError(err) {
			writeV1Error(w, http.StatusBadRequest, err.Error(), "BAD_REQUEST")
			return
		}
		log.Printf("ERROR v1CreateShare: shareURL=%q shareType=%q err=%v", req.ShareURL, req.ShareType, err)
		writeV1Error(w, http.StatusInternalServerError, err.Error(), "INTERNAL_ERROR")
		return
	}

	session := ws.daemon.GetSession(code)
	if session == nil {
		writeV1Error(w, http.StatusInternalServerError, "Session not found after creation", "INTERNAL_ERROR")
		return
	}
	writeJSON(w, http.StatusCreated, v1CreateShareResponse{
		Code:      session.Code,
		PublicURL: derivePublicURL(cfg.SignalingURL, session.Code, session.ShareType),
		ExpiresAt: session.ExpiresAt,
	})
}

func (ws *WebServer) v1RevokeShareHandler(w http.ResponseWriter, r *http.Request) {
	if !ws.requireDaemonV1(w) {
		return
	}
	code := r.PathValue("code")
	if code == "" {
		writeV1Error(w, http.StatusBadRequest, "Missing share code", "BAD_REQUEST")
		return
	}
	if err := ws.daemon.RevokeSession(code); err != nil {
		writeV1Error(w, http.StatusNotFound, "Share not found", "NOT_FOUND")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (ws *WebServer) v1SettingsHandler(w http.ResponseWriter, r *http.Request) {
	if !ws.requireDaemonV1(w) {
		return
	}
	cfg := ws.daemon.GetConfig()
	writeJSON(w, http.StatusOK, v1SettingsResponse{
		DefaultExpiryHours:  cfg.DefaultExpiry,
		DefaultMaxDownloads: cfg.DefaultMaxDownloads,
		DefaultRelayOnly:    cfg.DefaultRelayOnly,
		TURNAvailable:       ws.daemon.HasTURN(),
	})
}
