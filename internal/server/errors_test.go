package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
)

func decodeMessage(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return body["message"]
}

func TestWriteInventoryError(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{"not found", &inventory.DomainError{Kind: inventory.ErrNotFound, Message: "no repository x"}, http.StatusNotFound, "no repository x"},
		{"empty inventory", &inventory.DomainError{Kind: inventory.ErrEmptyInventory, Message: "empty"}, http.StatusServiceUnavailable, "empty"},
		{"empty image keep-set", &inventory.DomainError{Kind: inventory.ErrEmptyImageKeepSet, Message: "no images"}, http.StatusServiceUnavailable, "no images"},
		{"deployments unanswered", fmt.Errorf("wrapped: %w", inventory.ErrDeploymentsUnanswered), http.StatusServiceUnavailable, "wrapped: qits-deployments did not answer"},
		{"unrecorded deployment", &inventory.DomainError{Kind: inventory.ErrUnrecordedDeployment, Message: "unrecorded"}, http.StatusServiceUnavailable, "unrecorded"},
		{"anything else", errors.New("db exploded"), http.StatusInternalServerError, "get thing failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeInventoryError(rec, httptest.NewRequest(http.MethodGet, "/", nil), nil, "get thing failed", c.err)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d", rec.Code, c.status)
			}
			if got := decodeMessage(t, rec); got != c.message {
				t.Fatalf("message %q, want %q", got, c.message)
			}
		})
	}
}

func TestWriteDeployedPactsError(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{"bad request", &deployedpacts.DomainError{Kind: deployedpacts.ErrBadRequest, Message: "provider is required"}, http.StatusBadRequest, "provider is required"},
		{"jar unreadable", &deployedpacts.DomainError{Kind: deployedpacts.ErrPactJarUnreadable, Message: "could not read jar"}, http.StatusBadGateway, "could not read jar"},
		{"deployments down", &deployedpacts.DomainError{Kind: deployedpacts.ErrDeploymentsDown, Message: "deployments 502"}, http.StatusServiceUnavailable, "deployments 502"},
		{"anything else", errors.New("boom"), http.StatusInternalServerError, "list pacts failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeDeployedPactsError(rec, httptest.NewRequest(http.MethodGet, "/", nil), nil, "list pacts failed", c.err)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d", rec.Code, c.status)
			}
			if got := decodeMessage(t, rec); got != c.message {
				t.Fatalf("message %q, want %q", got, c.message)
			}
		})
	}
}
