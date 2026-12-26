package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/graph"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
)

func TestInventoryStatus(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		status int
	}{
		{"not found", &inventory.DomainError{Kind: inventory.ErrNotFound, Message: "no repository x"}, http.StatusNotFound},
		{"empty inventory", &inventory.DomainError{Kind: inventory.ErrEmptyInventory, Message: "empty"}, http.StatusServiceUnavailable},
		{"empty image keep-set", &inventory.DomainError{Kind: inventory.ErrEmptyImageKeepSet, Message: "no images"}, http.StatusServiceUnavailable},
		{"deployments unanswered", fmt.Errorf("wrapped: %w", inventory.ErrDeploymentsUnanswered), http.StatusServiceUnavailable},
		{"system unanswered", &deployedpacts.DomainError{Kind: deployedpacts.ErrSystemDown, Message: "system 502"}, http.StatusServiceUnavailable},
		{"unrecorded deployment", &inventory.DomainError{Kind: inventory.ErrUnrecordedDeployment, Message: "unrecorded"}, http.StatusServiceUnavailable},
		{"release unanswered", &inventory.DomainError{Kind: inventory.ErrReleaseUnanswered, Message: "release 502"}, http.StatusServiceUnavailable},
		{"open fold unread", &inventory.DomainError{Kind: inventory.ErrFoldUnread, Message: "fold 404"}, http.StatusServiceUnavailable},
		{"anything else", errors.New("db exploded"), 0},
	} {
		if got := inventoryStatus(c.err); got != c.status {
			t.Errorf("%s: %d, want %d", c.name, got, c.status)
		}
	}
}

func TestPactsStatus(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		status int
	}{
		{"bad request", &deployedpacts.DomainError{Kind: deployedpacts.ErrBadRequest, Message: "provider is required"}, http.StatusBadRequest},
		{"jar unreadable", &deployedpacts.DomainError{Kind: deployedpacts.ErrPactJarUnreadable, Message: "could not read jar"}, http.StatusBadGateway},
		{"deployments down", &deployedpacts.DomainError{Kind: deployedpacts.ErrDeploymentsDown, Message: "deployments 502"}, http.StatusServiceUnavailable},
		{"system down", &deployedpacts.DomainError{Kind: deployedpacts.ErrSystemDown, Message: "system 502"}, http.StatusServiceUnavailable},
		{"anything else", errors.New("boom"), 0},
	} {
		if got := pactsStatus(c.err); got != c.status {
			t.Errorf("%s: %d, want %d", c.name, got, c.status)
		}
	}
}

func TestAFailureSaysItsTextAndNotItsCause(t *testing.T) {
	a, r := &api{}, httptest.NewRequest(http.MethodGet, "/", nil)
	for want, err := range map[string]error{
		"get thing failed":      &failure{"get thing", "get thing failed", errors.New("db exploded")},
		"internal server error": errors.New("db exploded"),
	} {
		if got := a.failed(r, err); got != said(want) {
			t.Errorf("%v, want %q", got, want)
		}
	}
}

// A closure says that it is cut, and nothing when it is complete.
func TestOnlyACutClosureSaysTruncated(t *testing.T) {
	for want, c := range map[string]graph.DownstreamClosure{
		`{"repository":"r","downstream":[],"truncated":true}`: {Repository: "r", Downstream: []graph.DownstreamEntry{}, Truncated: true},
		`{"repository":"r","downstream":[]}`:                  {Repository: "r", Downstream: []graph.DownstreamEntry{}},
	} {
		if raw, _ := json.Marshal(downstreamOf(c)); string(raw) != want {
			t.Errorf("%s, want %s", raw, want)
		}
	}
}

func TestAFlagIsTrueInAnyCase(t *testing.T) {
	yes, no := true, false
	if !isTrue(&yes, nil) || isTrue(&no, nil) || isTrue(nil, nil) {
		t.Error("a boolean is not taken as it is")
	}
	for value, want := range map[string]bool{"tRuE": true, " true": false, "yes": false, "": false} {
		if got := isTrue(nil, &apicall.ParameterError{Value: value, Err: errors.New("x")}); got != want {
			t.Errorf("%q: %v", value, got)
		}
	}
}
