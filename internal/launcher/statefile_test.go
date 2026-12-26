package launcher

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
)

// statefile_test.go — the record is either read or refused, never silently
// reduced to "this machine has no stacks".
//
// An empty stack set is an ANSWER, not the absence of one, and it is the one
// answer that costs a user a running stack: stop finds nothing to stop, status
// shows nothing, the containers and the codespace keep running. So a file that
// exists and cannot be turned into stacks must arrive carrying why.

// recordPath isolates the state home (stateHome, importcmd_test.go) and
// returns the stack.json path inside it — derived from statePath, so the test
// follows the launcher to whichever home this platform uses.
func recordPath(t *testing.T) string {
	t.Helper()
	harness.Home(t)
	p := statePath()
	if p == "" {
		t.Fatal("no state path with HOME set")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAbsentRecordIsACleanEmptySet(t *testing.T) {
	recordPath(t) // nothing written
	ss := LoadStackSet()
	if ss.unreadable != nil {
		t.Errorf("an absent record is the clean state, not a failure: %v", ss.unreadable)
	}
	if len(ss.Stacks) != 0 {
		t.Errorf("stacks = %v, want none", ss.Stacks)
	}
}

// An empty set with a shared container's record is what a machine with no stack
// and a container still running has — valid, and the reason "no stacks" cannot
// simply mean "unreadable". The container may be one another version of the
// launcher started, that no role of this one runs in, as the Browser's of
// 26.12.1 is: its record is kept, and it is listed after every container this
// version runs, so what stops them reaches it too.
func TestARecordOfAContainerAnotherVersionStartedIsKept(t *testing.T) {
	p := recordPath(t)
	body := `{"schema":3,"stacks":{},"shared":{` +
		`"xynolog-browser":{"container":"xynolog-browser","id":"bid","endpoint":"http://localhost:3000"},` +
		`"xynolog-worker":{"container":"xynolog-worker","id":"wid"}}}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	ss := LoadStackSet()
	if ss.unreadable != nil {
		t.Fatalf("a machine with no stack has its record refused: %v", ss.unreadable)
	}
	if b := ss.Shared["xynolog-browser"]; b == nil || b.ID != "bid" {
		t.Errorf("the record of another version's container is lost: %+v", ss.Shared)
	}
	if got := unplacedShared(ss); !slices.Equal(got, []string{"xynolog-browser"}) {
		t.Errorf("the containers no role runs in are %v, want xynolog-browser alone", got)
	}
	ours := sharedContainers(&StackSet{})
	if got, want := sharedContainers(ss), append(ours, "xynolog-browser"); !slices.Equal(got, want) {
		t.Errorf("the shared containers are %v, want %v", got, want)
	}
}

func TestUnreadableRecordIsNotAnEmptySet(t *testing.T) {
	// Each of these EXISTS and cannot be turned into stacks. The first is the
	// realistic one: a record written before the codespace placement became a
	// nested object still carries the instance name as a plain string there,
	// so the whole set fails to unmarshal — and every stack in it, including
	// the codespace nothing sweeps by name, would vanish from the launcher's
	// view.
	for _, tc := range []struct{ name, body string }{
		{"pre-placement codespace record", `{"schema":3,"stacks":{"codespace:owner/kb":{` +
			`"runtime":"codespace","codespace":"cs-1","repo":"owner/kb",` +
			`"forwardPort":4000,"services":{}}}}`},
		{"truncated file", `{"schema":3,"stacks":{"local":{"runtime":"container"`},
		{"not json at all", "half a log line\n"},
		{"stacks is not an object", `{"schema":3,"stacks":[]}`},
		{"stacks is null", `{"schema":3,"stacks":null}`},
		{"no stacks object", `{"schema":3,"runtime":"container","services":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := recordPath(t)
			if err := os.WriteFile(p, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			ss := LoadStackSet()
			if ss.unreadable == nil {
				t.Fatalf("read as %d stack(s) with no complaint — an unreadable record became \"no stacks recorded\"", len(ss.Stacks))
			}
			if !ss.refuseUnreadable(NewUI(false)) {
				t.Error("refuseUnreadable did not refuse a record it could not read")
			}
		})
	}
}

func TestSaveNeverOverwritesAnUnreadableRecord(t *testing.T) {
	// The file the launcher could not parse is the only evidence of what may
	// still be running. A save that replaced it with the one stack this
	// process happens to know about would destroy that evidence.
	p := recordPath(t)
	body := `{"schema":3,"stacks":{"codespace:owner/kb":{"codespace":"cs-1","services":{}}}}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	saveStack(&StackState{Runtime: "container", Services: map[string]ServiceState{}})
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("record removed: %v", err)
	}
	if string(b) != body {
		t.Errorf("unreadable record overwritten:\n%s", b)
	}
}
