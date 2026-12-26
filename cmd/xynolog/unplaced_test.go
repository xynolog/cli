package main_test

// A shared container no role of this launcher runs in: another version of the
// launcher started it, and its record in stack.json is all that is known of
// it. A start leaves it, status shows it, the control API names no service in
// it, and the stop of the last stack stops it.

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// unplaced: the container these scenarios find left, one that launchers up to
// 26.12.1 ran for every knowledge base here.
const unplaced = "xynolog-browser"

// unplacedStops: the commands that stop unplaced: by the ID its record holds,
// and by its name.
var unplacedStops = []string{
	"container stop fid-" + unplaced, "container rm fid-" + unplaced,
	"container stop " + unplaced, "container rm " + unplaced,
}

// besideUnplaced starts s with args, and has unplaced run beside what that
// started, recorded as the launcher that ran it did.
func besideUnplaced(t *testing.T, s *scenario, args ...string) {
	t.Helper()
	if stdout, stderr, code := s.run(t, append([]string{"start"}, args...)...); code != 0 {
		t.Fatalf("start %v: exit %d\nstdout:\n%s\nstderr:\n%s", args, code, stdout, stderr)
	}
	editSharedRecords(t, s, func(shared map[string]any) {
		shared[unplaced] = map[string]any{
			"container": unplaced, "id": "fid-" + unplaced, "runtime": "container",
			"image": "ghcr.io/xynolog/" + unplaced + ":26.12.1", "memory": "1G",
			"endpoint": "http://localhost:3000", "ports": []int{3000}, "startedAt": "2026-12-20T00:00:00Z",
		}
	})
	s.extraEnv = append(s.extraEnv, "FAKERT_STATE_"+strings.TrimPrefix(unplaced, "xynolog-")+"=running")
}

func TestAStartLeavesAnUnplacedContainer(t *testing.T) {
	s := newScenario(t, "container")
	besideUnplaced(t, s)
	was, before := *readSharedRecords(t, s).Shared[unplaced], s.argv(t)
	if stdout, stderr, code := s.run(t, "start"); code != 0 {
		t.Fatalf("the next start: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	mustNotContain(t, "the next start's argv", strings.TrimPrefix(s.argv(t), before), unplaced)
	is := readSharedRecords(t, s).Shared[unplaced]
	if is == nil || is.ID != was.ID || is.Runtime != was.Runtime || is.Endpoint != was.Endpoint || is.StartedAt != was.StartedAt || !slices.Equal(is.Ports, was.Ports) {
		t.Errorf("after a start its record is %+v, was %+v", is, was)
	}
}

// Nothing here needs it, so status says whether it is up, and counts it for
// nothing.
func TestStatusShowsAnUnplacedContainer(t *testing.T) {
	s := newScenario(t, "container")
	besideUnplaced(t, s)
	stdout, _, code := s.run(t, "status", "--root", s.kb)
	if code != 0 {
		t.Errorf("status --root: exit %d for a stack all up, beside an unplaced container that does not answer\n%s", code, stdout)
	}
	mustContain(t, "status", stdout, "STARTED BY ANOTHER VERSION", "xynolog stop stops them with the last stack")
	mustContain(t, "its row while it does not answer", statusLine(t, stdout, unplaced), "container", "✗ running", "http://localhost:3000")
	serveHealth(t, 3000)
	stdout, _, _ = s.run(t, "status")
	mustContain(t, "its row while it answers", statusLine(t, stdout, unplaced), "✓ running")

	for _, service := range statusServices(t, s) {
		if service.Container != nil && service.Container.Name == unplaced || service.Probe != nil && *service.Probe == "http://localhost:3000" {
			t.Errorf("status.snapshot names %s in it: %+v", service.Role, service)
		}
	}
}

func TestTheLastStopStopsAnUnplacedContainer(t *testing.T) {
	s := newScenario(t, "container")
	besideUnplaced(t, s)
	ran := func(args ...string) (stdout, argv string) {
		t.Helper()
		before := s.argv(t)
		stdout, stderr, code := s.run(t, args...)
		if code != 0 {
			t.Fatalf("%v: exit %d\nstdout:\n%s\nstderr:\n%s", args, code, stdout, stderr)
		}
		return stdout, strings.TrimPrefix(s.argv(t), before)
	}
	_, argv := ran("stop", "--service", "smelter")
	mustNotContain(t, "the argv of a stop of one service", argv, unplaced)
	stdout, argv := ran("stop", "--dry-run")
	mustContain(t, "a dry run of the stop", stdout, append([]string{"# stop the shared " + unplaced + ":"}, unplacedStops...)...)
	mustNotContain(t, "the dry run's argv", argv, unplaced)

	// The ports its record says it was run on are checked with the stack's.
	s.extraEnv = append(s.extraEnv, "FAKERT_LSOF_3000=777", "FAKERT_PS_777=node")
	stdout, argv = ran("stop")
	mustContain(t, "the stop", stdout, unplaced+" stopped", "Port 3000 is still held by 777 (node)")
	mustContain(t, "the stop's argv", argv, unplacedStops...)
	if left, err := os.ReadFile(statePathFor(s.home)); !os.IsNotExist(err) {
		t.Errorf("stack.json after the stop: %v\n%s", err, left)
	}
}

// Launchers up to 26.12.1 ran it beside a codespace's stack too, which runs
// nothing else here.
func TestAStopOfTheLastCodespaceStopsAnUnplacedContainer(t *testing.T) {
	s := newCodespaceScenario(t)
	besideUnplaced(t, s, "--runtime", "codespace")
	stdout, stderr, code := s.run(t, "stop", "--dry-run")
	if code != 0 {
		t.Fatalf("stop --dry-run: exit %d\n%s", code, stderr)
	}
	mustContain(t, "a dry run of the stop", stdout, append([]string{"# stop the shared " + unplaced + ":"}, unplacedStops...)...)

	before := s.argv(t)
	stdout, stderr, code = s.run(t, "stop")
	if code != 0 {
		t.Fatalf("stop: exit %d\n%s", code, stderr)
	}
	mustContain(t, "the stop", stdout, unplaced+" stopped")
	mustContain(t, "the stop's argv", strings.TrimPrefix(s.argv(t), before), unplacedStops...)
	if left := readSharedRecords(t, s).Shared[unplaced]; left != nil {
		t.Errorf("after the stop its record is %+v", left)
	}
}
