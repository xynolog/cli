package launcher

// Finding the Browser, in process: BrowserTarget answers where the Browser is
// and whether it is up, and roleHealthy probes a role's recorded endpoint —
// the gateway through its generated client, a sidecar through the generic
// prober.

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
)

// ── the probe ───────────────────────────────────────────────────────────

// The case the stable-name fallback exists for: the record carries a container
// ID that does not resolve, while the endpoint is plainly live. Without the
// fallback, status prints "absent" beside a ✓.
func TestBrowserTargetFallsBackToTheStableNameForAStaleID(t *testing.T) {
	shim := t.TempDir()
	// A docker that knows only `xynolog-browser`, so a lookup by the stale
	// recorded ID fails exactly as the real one would.
	harness.StandIn(t, shim, "docker", harness.Says{Out: "running", OnlyGiven: "xynolog-browser"})
	t.Setenv("PATH", shim)

	ss := &StackSet{Shared: map[string]*ServiceState{"xynolog-browser": {
		Container: "xynolog-browser", ID: "0000deadbeef", Runtime: "docker", Endpoint: harness.LiveOrigin(t),
	}}}
	p := BrowserTarget(ss, "", nil)
	if !p.Running {
		t.Errorf("Running = false for an endpoint that answers")
	}
	if p.State != "running" {
		t.Errorf("State = %q, want %q from the xynolog-browser fallback", p.State, "running")
	}
	// It is another container than the recorded one, whose record is not its.
	if p.Container != nil {
		t.Errorf("Container = %+v, for a container no record is of", *p.Container)
	}
	if row := browserRow(ss, nil); row.word != "running" || row.container != nil {
		t.Errorf("the row is %q in %+v, want it running in no container recorded", row.word, row.container)
	}
	recorded := ss.Shared["xynolog-browser"]
	recorded.ID = "xynolog-browser"
	if p := BrowserTarget(ss, "", nil); p.State != "running" || p.Container != recorded {
		t.Errorf("State = %q in %+v, want it running in the container recorded", p.State, p.Container)
	}
}

// A container that merely has the recorded name, under another runtime than the
// one recorded, is not the recorded one.
func TestBrowserTargetTakesNoOtherRuntimesContainerForTheRecorded(t *testing.T) {
	shim := t.TempDir()
	harness.StandIn(t, shim, "docker", harness.Says{Out: "running", OnlyGiven: "xynolog-browser"})
	t.Setenv("PATH", shim)
	ss := &StackSet{Shared: map[string]*ServiceState{"xynolog-browser": {
		Container: "xynolog-browser", ID: "xynolog-browser", Runtime: "container", Endpoint: harness.LiveOrigin(t),
	}}}
	if p := BrowserTarget(ss, "", nil); p.State != "running" || p.Container != nil {
		t.Errorf("State = %q in %+v, want docker's running in no container recorded", p.State, p.Container)
	}
}

// Precedence is flag → record, and the flag has to win or --browser-url could
// not name a Browser the record has never heard of. With neither there is
// nothing to probe.
func TestBrowserTargetPrefersTheOverrideOverTheRecord(t *testing.T) {
	harness.NoRuntimes(t)
	live := harness.LiveOrigin(t)
	ss := &StackSet{Shared: map[string]*ServiceState{"xynolog-browser": {Container: "xynolog-browser", Endpoint: harness.DeadOrigin(t)}}}

	if p := BrowserTarget(ss, live, nil); !p.Running || p.Endpoint != live {
		t.Errorf("override ignored: endpoint %q running %v, want %q true", p.Endpoint, p.Running, live)
	}
	if p := BrowserTarget(&StackSet{}, "", nil); p.Endpoint != "" || p.Running {
		t.Errorf("no record, no flag: endpoint %q running %v, want none, not running", p.Endpoint, p.Running)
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
