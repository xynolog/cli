package launcher

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
)

// healthEndpoint is the one home for the URL a start gates on and status
// reports. The literals below pin what it derives, with a plan and without
// one — they are not a second home.

// The status report, with no record to read a driver from. This is the
// static half: no plan, so no config-owned port.
func TestHealthEndpointReproducesTheStatusRoster(t *testing.T) {
	for _, c := range []struct{ role, want string }{
		{"worker", "http://localhost:24100/health"},
		{"gateway", "http://localhost:4000/api/health"},
		{"archivist", "http://localhost:24103/health"},
		{"librarian", "http://localhost:24104/health"},
		{"dispatcher", "http://localhost:24105/health"},
		{"weaver", "http://localhost:24102/health"},
		{"smelter", "http://localhost:24101/health"},
		{"identity-store", "tcp:localhost:5432"},
		{"messaging", "tcp:localhost:4222"},
		{"identity", "http://localhost:8080/realms/master"},
		{"graph", "http://localhost:7474"},
		{"vectors", "http://localhost:6333/readyz"},
		{"collector", "http://localhost:24110/metrics"},
		{"inference", "http://localhost:11434/api/version"},
		{"embedding", "http://localhost:11434/api/version"},
		{"traces", "http://localhost:16686"},
		{"metrics", "http://localhost:9090/-/healthy"},
	} {
		if got := healthEndpoint(c.role, probeDriver(c.role), nil, exposure{}); got != c.want {
			t.Errorf("%s: %q, want %q", c.role, got, c.want)
		}
	}
}

// The start gates, for a stack whose config is known. The ports here are the
// defaults, so they agree with the static half.
func TestHealthEndpointReproducesTheStartGates(t *testing.T) {
	plan := &launchPlan{
		GatewayPort: 4000,
		Roles: map[string]rolePlan{
			"identity-store": {Role: "identity-store", Driver: "postgres", Port: 5432},
			"messaging":      {Role: "messaging", Driver: "jetstream", Port: 4222},
			"graph":          {Role: "graph", Driver: "neo4j", Port: 7687},
			"vectors":        {Role: "vectors", Driver: "qdrant", Port: 6333},
			"inference":      {Role: "inference", Driver: "ollama", Port: 11434},
			"identity":       {Role: "identity", Driver: "keycloak", Port: 8080, Issuer: "http://localhost:8080/realms/xynolog"},
		},
	}
	for _, c := range []struct{ role, driver, want string }{
		{"traces", "jaeger", "http://localhost:16686"},
		{"collector", "otel", "http://localhost:24110/metrics"},
		{"messaging", "jetstream", "tcp:localhost:4222"},
		{"metrics", "prometheus", "http://localhost:9090/-/healthy"},
		{"gateway", driverXynolog, "http://localhost:4000/api/health"},
		{"worker", driverXynolog, "http://localhost:24100/health"},
		{"smelter", driverXynolog, "http://localhost:24101/health"},
		{"weaver", driverXynolog, "http://localhost:24102/health"},
		{"graph", "neo4j", "http://localhost:7474"},
		{"vectors", "qdrant", "http://localhost:6333/readyz"},
		{"inference", "ollama", "http://localhost:11434/api/version"},
		{"identity-store", "postgres", "tcp:localhost:5432"},
		{"archivist", driverXynolog, "http://localhost:24103/health"},
		{"librarian", driverXynolog, "http://localhost:24104/health"},
		{"dispatcher", driverXynolog, "http://localhost:24105/health"},
		// The configured realm, not master: it answers only once Keycloak
		// holds it, so that is what says the issuer is up.
		{"identity", "keycloak", "http://localhost:8080/realms/xynolog"},
	} {
		if got := healthEndpoint(c.role, c.driver, plan, exposure{}); got != c.want {
			t.Errorf("%s/%s: %q, want %q", c.role, c.driver, got, c.want)
		}
	}
}

// The reason there is one derivation: a config that changes a port must be
// probed at the port it names, which a hardcoded copy cannot do.
func TestHealthEndpointFollowsAConfigThatMovesAPort(t *testing.T) {
	plan := &launchPlan{
		GatewayPort: 4400,
		Roles: map[string]rolePlan{
			"identity-store": {Role: "identity-store", Driver: "postgres", Port: 5433},
			"messaging":      {Role: "messaging", Driver: "jetstream", Port: 4333},
			"vectors":        {Role: "vectors", Driver: "qdrant", Port: 6444},
			"inference":      {Role: "inference", Driver: "ollama", Port: 11555},
		},
	}
	for _, c := range []struct{ role, driver, want string }{
		{"identity-store", "postgres", "tcp:localhost:5433"},
		{"messaging", "jetstream", "tcp:localhost:4333"},
		{"vectors", "qdrant", "http://localhost:6444/readyz"},
		{"inference", "ollama", "http://localhost:11555/api/version"},
		{"gateway", driverXynolog, "http://localhost:4400/api/health"},
	} {
		if got := healthEndpoint(c.role, c.driver, plan, exposure{}); got != c.want {
			t.Errorf("%s moved its port: %q, want %q — the probe must follow the config's port", c.role, got, c.want)
		}
	}
}

// Every role must have a probe. A role with none is a row in the status
// report that can never say anything.
func TestEveryRoleHasAHealthEndpoint(t *testing.T) {
	for _, role := range roleOrder {
		if got := healthEndpoint(role, probeDriver(role), nil, exposure{}); got == "" {
			t.Errorf("role %q has no health endpoint — status could report nothing about it", role)
		}
	}
}

// ── the gateway's probe goes through the SDK ────────────────────────────

// The gateway is the one role in the status table with a generated client,
// and its probe must use it — that is the whole of "the launcher does not
// touch the wire". Asserted by watching the ROUTE: the generic prober fetches
// the recorded endpoint verbatim, the SDK asks its own /api/health.
func TestRoleHealthyProbesTheGatewayThroughTheSDK(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"healthy"}`))
	}))
	defer srv.Close()

	if !roleHealthy("gateway", srv.URL+"/api/health") {
		t.Error("a serving gateway must read healthy")
	}
	// A sidecar serves /health and has no client of its own; it keeps the
	// generic prober, and the recorded path must survive untouched.
	if !roleHealthy("worker", srv.URL+"/health") {
		t.Error("a serving sidecar must read healthy")
	}
	want := []string{"/api/health", "/health"}
	if len(paths) != 2 || paths[0] != want[0] || paths[1] != want[1] {
		t.Errorf("probed %v, want %v", paths, want)
	}
}

func TestRoleHealthyReportsADeadGateway(t *testing.T) {
	if roleHealthy("gateway", harness.DeadOrigin(t)+"/api/health") {
		t.Error("an unreachable gateway must not read healthy")
	}
	// A gateway record that is not the health route falls back rather than
	// guessing at an origin it cannot derive.
	if roleHealthy("gateway", harness.DeadOrigin(t)) {
		t.Error("an unreachable gateway must not read healthy on the fallback path either")
	}
}
