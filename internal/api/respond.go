package api

import (
	"encoding/json"
	"net/http"
)

// ErrorResponse is every refusal's body, the edge's and the API's alike.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody is what was refused and why. Code is one word a program reads;
// Message is billet's own words for a person, and never quotes what a request,
// GitHub or a guest wrote.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// The codes a refusal carries.
const (
	CodeBadRequest       = "bad_request"
	CodeUnauthenticated  = "unauthenticated"
	CodeSignInAgain      = "sign_in_again"
	CodeForbidden        = "forbidden"
	CodeNotFound         = "not_found"
	CodeConflict         = "conflict"
	CodeTooManySessions  = "too_many_sessions"
	CodeUnavailable      = "unavailable"
	CodeMethodNotAllowed = "method_not_allowed"
)

// WriteError writes one refusal.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	WriteJSON(w, status, ErrorResponse{Error: ErrorBody{Code: code, Message: message}})
}

// WriteJSON writes one JSON document with status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":{"code":"internal","message":"the answer could not be encoded"}}`)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	WriteBody(w, append(body, '\n'))
}

// WriteBody writes an answer's body once its status is out.
//
// A WRITE THAT FAILS IS A CONNECTION THAT IS GONE. The status line is already
// out, so there is no second way to report it and nobody left to report it to.
func WriteBody(w http.ResponseWriter, body []byte) {
	//nolint:gosec // G705: JSON or plain text, sent with its content type and nosniff, never HTML
	if _, err := w.Write(body); err != nil {
		_ = err
	}
}
