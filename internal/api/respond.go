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
	_, _ = w.Write(append(body, '\n'))
}
