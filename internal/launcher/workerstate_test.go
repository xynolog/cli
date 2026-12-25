package launcher

// What the launcher keeps of this machine's workers: which knowledge bases
// each serves, as whom and where; the port each is published on; and where
// somebody switched one on or off.

import (
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
	"github.com/xynolog/sdk/go/api"
)

// servedAt: a knowledge base on a worker's list, at gateway, signed in at as
// clientID, with one engine of model ("" for a worker of this machine's,
// whose engines are its document's).
func servedAt(domain, gateway, clientID, model string) servedKB {
	kb := servedKB{Domain: domain, GatewayUrl: gateway}
	kb.Identity.Issuer, kb.Identity.ClientId = "http://keycloak.localhost:8080/realms/"+domain, clientID
	if model != "" {
		kb.Engines = []api.WorkerEngineConfig{{Engine: api.Engine{Provider: "ollama", Model: model}, Jobs: []api.JobFilter{}, BaseUrl: "http://192.168.64.1:11434"}}
	}
	return kb
}

func domainsOf(served []servedKB) string {
	var out []string
	for _, kb := range served {
		out = append(out, kb.Domain)
	}
	return strings.Join(out, " ")
}

// changed: the state once change is made of what is kept.
func changed(t *testing.T, change func(*workerState)) workerState {
	t.Helper()
	state, err := changeWorkerState(func(s *workerState) error { change(s); return nil })
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// What one command keeps, the next reads: whole, in the order of the domains,
// and to the owner alone.
func TestWhatIsKeptOfTheWorkersIsReadBack(t *testing.T) {
	harness.Home(t)
	if state, err := loadWorkerState(); err != nil || !reflect.DeepEqual(state, workerState{}) {
		t.Fatalf("before anything is kept: %+v, %v", state, err)
	}
	kept := changed(t, func(s *workerState) {
		s.serve("local", servedAt("b.example:kb", "http://b", "xynolog-worker-local", "small"))
		s.serve("local", servedAt("a.example:kb", "http://a", "xynolog-worker-local", "large"))
		s.serve("cloud", servedAt("a.example:kb", "http://a", "xynolog-worker-cloud", ""))
		s.turn("a.example:kb", "thinking", true)
		s.registered("a.example:kb", "cloud", "thumb")
	})
	read, err := loadWorkerState()
	if err != nil || !reflect.DeepEqual(read, kept) {
		t.Fatalf("kept %+v\nread %+v, %v", kept, read, err)
	}
	if got := domainsOf(read.Workers["local"].Local); got != "a.example:kb b.example:kb" {
		t.Errorf("local serves %q", got)
	}
	if on, said := read.said("a.example:kb", "thinking"); !on || !said {
		t.Errorf("thinking was switched on: %v, %v", on, said)
	}
	if on, said := read.said("b.example:kb", "thinking"); on || said {
		t.Errorf("nobody said anything of thinking there: %v, %v", on, said)
	}
	if got := read.KnowledgeBases["a.example:kb"].Keys["cloud"]; got != "thumb" {
		t.Errorf("the key registered there is %q", got)
	}
	if said := harness.OpenToOthers(t, workerStatePath()); said != "" {
		t.Errorf("the file is open to others: %s", said)
	}
}

// A file that holds anything but what is kept is refused, by name: read as
// empty, it would start workers that serve less than they should.
func TestWhatIsKeptOfTheWorkersIsNotGuessedAt(t *testing.T) {
	harness.Home(t)
	changed(t, func(s *workerState) { s.turn("a.example:kb", "cloud", true) })
	for _, text := range []string{"", "{", `{"workers": 3}`, `{"added": []}`} {
		if err := os.WriteFile(workerStatePath(), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadWorkerState(); err == nil || !strings.Contains(err.Error(), workerStatePath()) {
			t.Errorf("%q is read, or refused without its name: %v", text, err)
		}
		if _, err := changeWorkerState(func(*workerState) error { return nil }); err == nil {
			t.Errorf("%q is written over", text)
		}
	}
}

// Two commands that change it at once both do.
func TestTwoChangesOfTheWorkersAtOnceAreBothKept(t *testing.T) {
	harness.Home(t)
	var both sync.WaitGroup
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	for _, name := range names {
		both.Add(1)
		go func() {
			defer both.Done()
			_, _ = changeWorkerState(func(s *workerState) error { s.turn("a.example:kb", name, true); return nil })
		}()
	}
	both.Wait()
	state, err := loadWorkerState()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(state.KnowledgeBases["a.example:kb"].On); got != len(names) {
		t.Errorf("%d of %d changes are kept", got, len(names))
	}
}

// A knowledge base's next start puts its own in place of what its last did,
// and only its own.
func TestAStartReplacesWhatItsLastPlaced(t *testing.T) {
	var s workerState
	s.serve("local", servedAt("a.example:kb", "http://old", "xynolog-worker-local", "small"))
	s.serve("local", servedAt("b.example:kb", "http://b", "xynolog-worker-local", "small"))
	s.serve("cloud", servedAt("a.example:kb", "http://old", "xynolog-worker-cloud", ""))
	s.leave("a.example:kb")
	if got := domainsOf(s.Workers["local"].Local); got != "b.example:kb" {
		t.Errorf("local serves %q", got)
	}
	if _, kept := s.Workers["cloud"]; kept {
		t.Error("a worker that serves nothing is kept")
	}
	s.serve("local", servedAt("b.example:kb", "http://new", "xynolog-worker-local", "small"))
	if got := s.Workers["local"].Local; len(got) != 1 || got[0].GatewayUrl != "http://new" {
		t.Errorf("local serves %+v", got)
	}
}

// One port holds one gateway: a start that takes it takes off every worker the
// other knowledge bases whose gateway was there, and says each once.
func TestAStartDisplacesWhoeverWasOnItsGatewaysPort(t *testing.T) {
	var s workerState
	for _, name := range []string{"local", "cloud"} {
		s.serve(name, servedAt("a.example:kb", "http://192.168.64.1:14000", "xynolog-worker-"+name, "m"))
		s.serve(name, servedAt("b.example:kb", "http://192.168.64.1:14001", "xynolog-worker-"+name, "m"))
	}
	if got := s.displace("c.example:kb", 14000); !reflect.DeepEqual(got, []string{"a.example:kb"}) {
		t.Errorf("displaced %v", got)
	}
	if got := domainsOf(s.Workers["cloud"].Local); got != "b.example:kb" {
		t.Errorf("cloud serves %q", got)
	}
	if got := s.displace("b.example:kb", 14001); got != nil {
		t.Errorf("a start displaces itself: %v", got)
	}
}

// The first worker is where the one worker was; each other has a port no
// knowledge base's block uses and no other worker has, and keeps it.
func TestEachWorkerKeepsAPortOfItsOwn(t *testing.T) {
	var s workerState
	fiat := map[int]bool{}
	for _, d := range serviceDescriptors {
		for _, need := range d.ports {
			for block := range 100 {
				fiat[blockPort(need.port, block)] = true
			}
		}
	}
	if got := s.port(localWorker); got != 24100 {
		t.Errorf("local is on %d", got)
	}
	ports := map[int]string{24100: localWorker}
	for i := range 30 {
		name := "w" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		s.serve(name, servedAt("a.example:kb", "http://a", "id", "m"))
		p := s.port(name)
		if other, taken := ports[p]; taken {
			t.Errorf("%s and %s are both on %d", name, other, p)
		}
		if fiat[p] {
			t.Errorf("%s is on %d, which a knowledge base's block places", name, p)
		}
		ports[p] = name
	}
	if s.leave("a.example:kb"); len(s.Workers) != 0 {
		t.Errorf("%d workers are kept that serve nothing", len(s.Workers))
	}
	s.serve("again", servedAt("a.example:kb", "http://a", "id", "m"))
	if got := s.port("again"); got != 24106 {
		t.Errorf("with every port free again, a worker is on %d", got)
	}
}

// A knowledge base somebody else runs is served beside the local ones, by the
// worker it was added to, in place of what that worker had of its domain.
func TestAKnowledgeBaseElsewhereIsOneWorkers(t *testing.T) {
	var s workerState
	s.serve("cloud", servedAt("a.example:kb", "http://a", "xynolog-worker-cloud", ""))
	if replaced := s.add("cloud", servedAt("far.example:kb", "https://far", "xynolog-worker-alice", "")); replaced {
		t.Error("the first is said to replace one")
	}
	if replaced := s.add("cloud", servedAt("far.example:kb", "https://far.new", "xynolog-worker-alice", "")); !replaced {
		t.Error("the second is not said to replace the first")
	}
	if got := s.Workers["cloud"]; domainsOf(got.Local) != "a.example:kb" || domainsOf(got.Elsewhere) != "far.example:kb" || got.Elsewhere[0].GatewayUrl != "https://far.new" {
		t.Errorf("cloud serves %+v", got)
	}
	s.leave("a.example:kb")
	if _, kept := s.Workers["cloud"]; !kept {
		t.Error("a worker that serves a knowledge base elsewhere is forgotten")
	}
	if !s.drop("cloud", "far.example:kb") || s.drop("cloud", "far.example:kb") {
		t.Error("what was added comes off once")
	}
}

// An entry is what the worker's document says of a knowledge base but for its
// engines, member for member: a member the schema gains is one that is kept,
// or the entry the launcher writes would lack it.
func TestAKeptKnowledgeBaseIsAWorkersEntryButItsEngines(t *testing.T) {
	kept, entry := reflect.TypeFor[servedKB](), reflect.TypeFor[api.WorkerKnowledgeBaseConfig]()
	if kept.NumField() != entry.NumField() {
		t.Fatalf("%d members are kept of an entry's %d", kept.NumField(), entry.NumField())
	}
	for i := range entry.NumField() {
		want := entry.Field(i)
		got, ok := kept.FieldByName(want.Name)
		if !ok || got.Type != want.Type || jsonName(got) != jsonName(want) {
			t.Errorf("an entry's %s is kept as %v", want.Name, got)
		}
	}
}
