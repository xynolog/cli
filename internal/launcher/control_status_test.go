package launcher

import (
	"reflect"
	"testing"
	"time"

	"github.com/xynolog/sdk/go/api"

	"github.com/xynolog/cli/internal/launcher/harness"
)

func TestWorkloadStatusUsesHealthyServicesAndAvailableReadings(t *testing.T) {
	completed, failed := 10, 3
	service := func(role api.ServiceRole, healthy bool) api.ServiceStatus {
		return api.ServiceStatus{Role: role, Healthy: healthy}
	}

	tests := []struct {
		name     string
		services []api.ServiceStatus
		readout  string
		want     api.WorkloadStatus
	}{
		{
			name:     "gateway and dispatcher",
			services: []api.ServiceStatus{service("gateway", true), service("dispatcher", true)},
			readout:  sampleReadout,
			want: api.WorkloadStatus{
				Ledger: &api.WorkloadStatusLedger{Claims: 7, Capacity: 4096},
				Queue:  &api.WorkloadStatusQueue{Pending: 3, Running: 2, Completed: &completed, Failed: &failed},
			},
		},
		{
			name:     "gateway only",
			services: []api.ServiceStatus{service("gateway", true), service("dispatcher", false)},
			readout:  sampleReadout,
			want:     api.WorkloadStatus{Ledger: &api.WorkloadStatusLedger{Claims: 7, Capacity: 4096}},
		},
		{
			name:     "dispatcher without outcome counters",
			services: []api.ServiceStatus{service("dispatcher", true)},
			readout: `xynolog_job_queue_size{job="xynolog-dispatcher",job_status="pending",xynolog_kb="` + kbA + `"} 2
xynolog_job_queue_size{job="xynolog-dispatcher",job_status="running",xynolog_kb="` + kbA + `"} 1`,
			want: api.WorkloadStatus{Queue: &api.WorkloadStatusQueue{Pending: 2, Running: 1}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			readout := &lazyBody{body: test.readout, fetched: true}
			got := workloadStatus(stackView{}, kbA, test.services, readout)
			if !reflect.DeepEqual(got, &test.want) {
				t.Errorf("workload status = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestWorkloadStatusOmitsUnavailableReadings(t *testing.T) {
	service := func(role api.ServiceRole, healthy bool) api.ServiceStatus {
		return api.ServiceStatus{Role: role, Healthy: healthy}
	}

	t.Run("no healthy reporting service does not read collector", func(t *testing.T) {
		readout := &lazyBody{body: sampleReadout}
		got := workloadStatus(stackView{}, kbA, []api.ServiceStatus{service("gateway", false), service("dispatcher", false)}, readout)
		if got != nil {
			t.Fatalf("workload status = %#v, want nil", got)
		}
		if readout.fetched {
			t.Fatal("read collector despite neither service being healthy")
		}
	})

	t.Run("status adapter handles no services", func(t *testing.T) {
		if got := workloadStatus(stackView{}, kbA, nil, &lazyBody{}); got != nil {
			t.Fatalf("workload status = %#v, want nil", got)
		}
	})

	t.Run("healthy services without readings", func(t *testing.T) {
		got := workloadStatus(stackView{}, kbA, []api.ServiceStatus{service("gateway", true), service("dispatcher", true)}, &lazyBody{fetched: true})
		if got != nil {
			t.Fatalf("workload status = %#v, want nil", got)
		}
	})
}

// A service's container is said while it runs and once it has stopped, whole
// or not at all, and never of a service that runs in none.
func TestServiceStatusSaysTheContainerItRunsIn(t *testing.T) {
	started := time.Date(2026, 12, 22, 4, 45, 54, 0, time.UTC)
	recorded := ServiceState{Container: "xynolog-kb-smelter", Image: "ghcr.io/xynolog/xynolog-smelter:26.12.1@sha256:ab", Memory: "8G", StartedAt: started}
	said := &api.ServiceContainer{Name: "xynolog-kb-smelter", Image: "ghcr.io/xynolog/xynolog-smelter:26.12.1@sha256:ab", Memory: "8G", StartedAt: "2026-12-22T04:45:54Z"}
	noMemory, replaced := recorded, recorded
	noMemory.Memory = ""
	replaced.forgetContainer()

	tests := []struct {
		name string
		row  statusRow
		want *api.ServiceContainer
	}{
		{"running", statusRow{word: "running", container: &recorded}, said},
		{"exited", statusRow{word: "exited", container: &recorded}, said},
		{"recorded with no memory", statusRow{word: "running", container: &noMemory}, nil},
		{"replaced since it was recorded", statusRow{word: "running", container: &replaced}, nil},
		{"found by name, with no record", statusRow{word: "running"}, nil},
		{"gone", statusRow{word: "absent", container: &recorded}, nil},
		{"under a runtime that did not answer", statusRow{word: "unknown", unknown: true, container: &recorded}, nil},
		{"asked for by no document", statusRow{unconfigured: true}, nil},
		{"somebody else's", statusRow{word: "reachable", rt: "external"}, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.row.role = "smelter"
			got := serviceStatus(test.row, "index", true, nil)
			if !reflect.DeepEqual(got.Container, test.want) {
				t.Errorf("%s is said to run in %+v, want %+v", got.State, got.Container, test.want)
			}
		})
	}
}

// A page is named while its service answers, and not of one that is down.
func TestServiceStatusNamesThePageOfAServiceThatAnswers(t *testing.T) {
	row := statusRow{role: "graph", word: "running", probe: "http://localhost:7484/", healthy: true}
	if page := serviceStatus(row, "index", true, nil).Page; page == nil || *page != "http://localhost:7484/browser/" {
		t.Errorf("the page of a graph that answers is %v", page)
	}
	row.healthy = false
	if page := serviceStatus(row, "index", true, nil).Page; page != nil {
		t.Errorf("a graph that is down names the page %s", *page)
	}
}

// A shared container the stack's record says nothing of, which its start left
// alone or did not reach, is looked for where the stack runs, and is the one
// recorded when that is its runtime and it answers to its recorded ID.
func TestReadRowFindsTheRecordOfASharedContainerTheStackHasNoneOf(t *testing.T) {
	shim := t.TempDir()
	harness.StandIn(t, shim, "docker", harness.Says{Out: "exited", OnlyGiven: "xynolog-jaeger"})
	harness.StandIn(t, shim, "podman", harness.Says{Out: "running", OnlyGiven: "xynolog-jaeger"})
	t.Setenv("PATH", shim)
	view := stackView{st: &StackState{Runtime: "docker", Services: map[string]ServiceState{}}, key: "kb", runtimes: []string{"docker"}, runsUnder: "docker"}
	for _, c := range []struct {
		name, runtime, id string
		recorded          bool
	}{
		{"the one recorded", "docker", "xynolog-jaeger", true},
		{"forgotten when it was replaced", "docker", "", true},
		{"another of its name", "docker", "0000deadbeef", false},
		{"recorded under another runtime", "podman", "xynolog-jaeger", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			record := &ServiceState{Container: "xynolog-jaeger", ID: c.id, Runtime: c.runtime}
			row := readRow(view, "traces", map[string]*ServiceState{"xynolog-jaeger": record})
			if row.word != "exited" || row.rt != "docker" {
				t.Errorf("the row is %q under %q, want exited under docker", row.word, row.rt)
			}
			if (row.container == record) != c.recorded {
				t.Errorf("the row's container is %+v", row.container)
			}
		})
	}
}

// What runs under a name next is another container, and may run under another
// runtime: a stop has to look for it there. What a start compares to decide
// whether to keep what runs stands. A run that failed replaced nothing: another
// knowledge base's start may just have taken the name.
func TestARunForgetsTheContainerItReplaced(t *testing.T) {
	recorded := ServiceState{Container: "xynolog-jaeger", ID: "abc", Image: "jaeger:1", Memory: "1G", Runtime: "docker",
		Endpoint: "http://localhost:16686/", Ports: []int{16686}, StartedAt: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)}
	forgotten := ServiceState{Container: "xynolog-jaeger", Memory: "1G", Runtime: "podman",
		Endpoint: "http://localhost:16686/", Ports: []int{16686}}
	for _, c := range []struct {
		name string
		says harness.Says
		want ServiceState
	}{
		{"a run", harness.Says{Out: "def"}, forgotten},
		{"a run that failed", harness.Says{Exit: 125}, recorded},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			shim := t.TempDir()
			harness.StandIn(t, shim, "podman", c.says)
			t.Setenv("PATH", shim)
			before := recorded
			saveShared(&before)
			x := &liveExec{u: NewUI(true), rt: "podman"}
			if _, ok := x.runDetached([]string{"run", "-d", "--name", "xynolog-jaeger", "jaeger:2"}); ok != (c.says.Exit == 0) {
				t.Fatalf("the run is said to have worked: %v", ok)
			}
			if got := LoadStackSet().Shared["xynolog-jaeger"]; !reflect.DeepEqual(*got, c.want) {
				t.Errorf("the record is %+v, want %+v", *got, c.want)
			}
		})
	}
}
