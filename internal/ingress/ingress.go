// Package ingress puts the platform edge's credential gate and CORS rules in
// front of qits-maintenance-goservice when it serves direct TLS (`tls: wildcard`).
package ingress

import (
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/cors"
)

// HealthPaths are the deployer's readiness/liveness probes under /maintenance/q.
// Only these paths are open without a credential.
var HealthPaths = []string{
	"/maintenance/q/health",
	"/maintenance/q/health/live",
	"/maintenance/q/health/ready",
	"/maintenance/q/health/started",
}

// Options configure Wrap.
type Options struct {
	// Gate is the credential check; nil for none.
	Gate *auth.Normalizer
	// CORS turns on the edge's CORS rules for Domain.
	CORS bool
	// Domain is the platform domain; QITS_DOMAIN when empty.
	Domain string
}

// Wrap puts CORS and the credential gate in front of h.
func Wrap(h http.Handler, o Options) http.Handler {
	out := h
	if o.Gate != nil {
		o.Gate.HealthPaths = append([]string{}, HealthPaths...)
		out = o.Gate.Middleware(h)
	}
	if o.CORS {
		out = cors.Middleware(o.Domain)(out)
	}
	return out
}
