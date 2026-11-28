package server

import (
	"cxpalm/internal/config"
	"cxpalm/internal/store"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

func (s *Server) qrLogin(w http.ResponseWriter, r *http.Request) {
	if !s.allowLoginAttempt(s.clientIP(r)) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "QR login rate limited", http.StatusTooManyRequests)
		return
	}
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer controller.SetReadDeadline(time.Time{})
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	var input struct {
		Ticket string `json:"ticket"`
		Name   string `json:"name"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var extra any
	if decoder.Decode(&input) != nil || decoder.Decode(&extra) != io.EOF || !store.ValidQRLoginTicket(input.Ticket) {
		http.Error(w, "invalid QR login request", http.StatusBadRequest)
		return
	}
	if input.Name == "" {
		input.Name = "Android App"
	}
	device, token, err := s.Store.RedeemQRLogin(input.Ticket, input.Name, s.clientIP(r))
	input.Ticket = ""
	if err != nil {
		if errors.Is(err, store.ErrUnauthorized) {
			http.Error(w, "QR code expired, replaced or used", http.StatusUnauthorized)
		} else {
			http.Error(w, "QR login unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	output(w, http.StatusOK, map[string]any{"device": device, "token": token, "version": config.Version})
}
