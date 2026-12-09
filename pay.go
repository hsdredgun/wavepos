package main

import (
	"encoding/json"
	"io"
	"log"
	"mime"
	"net/http"
	"strings"
)

// payPaths pay Lightning invoices from the dashboard. spark-helper keeps
// the limits; WavePos only lets the owner key reach them, and never the
// shop key, even when no owner key is set.
var payPaths = map[string]string{
	"/api/pay/quote":  "/v1/pay/quote",
	"/api/pay/send":   "/v1/pay/send",
	"/api/pay/status": "/v1/pay/status",
}

// handlePay passes a pay request on to spark-helper. Only JSON is
// accepted, so a plain cross-site form post can't start a payment.
func (s *server) handlePay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "JSON only", http.StatusUnsupportedMediaType)
		return
	}
	var req map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if r.URL.Path == "/api/pay/send" {
		log.Printf("pay: sending (max fee %v sats)", req["max_fee_sat"])
	}
	var resp json.RawMessage
	if err := s.pay.call(r.Context(), payPaths[r.URL.Path], req, &resp); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ownerOnlyPay reports whether path pays out, which needs the owner key.
func ownerOnlyPay(path string) bool {
	return strings.HasPrefix(path, "/api/pay/")
}
