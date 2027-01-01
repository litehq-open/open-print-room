package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	maxRequestBody = 1 << 20
	maxEnqueueBody = 70 << 20
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, protocol.NewError(code, message))
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	writeError(w, http.StatusMethodNotAllowed, protocol.CodeMethodNotAllowed, "That method is not allowed here.")
}

func decodeJSON(r *http.Request, v any) error {
	return decodeJSONLimit(r, v, maxRequestBody)
}

func decodeJSONLimit(r *http.Request, v any, limit int64) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, limit))
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}
