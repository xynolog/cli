package launcher

// This machine's workers and the knowledge bases each serves: what `xynolog
// worker` and the control API's workers.* say and change, where it is kept, and
// what a start makes of it.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/xynolog/sdk/go/api"

	"github.com/xynolog/cli/internal/launcher/harness"
)

// gatewayNaming: a gateway whose resource metadata names issuers as the
// authorization servers it trusts, as the gateway serves it (RFC 9728).
func gatewayNaming(t *testing.T, issuers ...string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/oauth-protected-resource" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource": "https://other.example/kb",
			// A gateway that names none names an empty list: a nil slice writes null.
			"authorization_servers":    append([]string{}, issuers...),
			"bearer_methods_supported": []string{"header"},
		})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

const exampleDomain = "example.github.io:test-kb"

// knownKB: a copy of the fixture knowledge base, known to this machine and
// started on config; started says whether one of its starts has run here. The
// test stands in a directory that is no knowledge base's.
func knownKB(t *testing.T, config string, started bool) string {
	t.Helper()
	harness.Home(t)
	t.Setenv("ANTHROPIC_API_KEY", "")
	root := clonedKB(t)
	ident, err := readKBIdentity(root)
	if err != nil {
		t.Fatal(err)
	}
	kb := kbRoot{dir: root, ident: ident}
	registerRootUse(kb, started, config)
	if started {
		if err := keepPortBlock(kb, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(t.TempDir())
	return root
}

// workerOutput runs the worker verb and returns its exit code and what it
// printed. It finds no container runtime: a removal stops the worker's
// container under each there is, and this machine may run one of that name.
func workerOutput(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	var code int
	stdout, stderr := harness.CaptureOutput(t, func() { code = Worker(args) })
	return code, stdout, stderr
}

// mustWorker is workerOutput of a command that must succeed; its stdout.
func mustWorker(t *testing.T, args ...string) string {
	t.Helper()
	code, stdout, stderr := workerOutput(t, args...)
	if code != 0 {
		t.Fatalf("worker %v: exit %d\nstdout:\n%s\nstderr:\n%s", args, code, stdout, stderr)
	}
	return stdout
}

// addCloud adds this machine's worker cloud, on Anthropic's haiku.
func addCloud(t *testing.T) {
	t.Helper()
	mustWorker(t, "add", "cloud", "--inference", "anthropic", "--model", "claude-haiku-4-5")
}

// refusedAs: the code u's refusal carries to the control API, "" with none.
func refusedAs(u *UI) api.ControlErrorCode { return u.refused.code }

// refusable: a UI that keeps its refusal, as a control request's does.
func refusable() *UI { return &UI{quiet: true, refused: &refusal{}} }

func keptState(t *testing.T) workerState {
	t.Helper()
	state, err := loadWorkerState()
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// listedWorkers: every worker of this machine as `<name>:<on|off>` for each knowledge
// base of it.
func listedWorkers(t *testing.T) string {
	t.Helper()
	var workers []api.MachineWorker
	var ok bool
	_, stderr := harness.CaptureOutput(t, func() { workers, ok = machineWorkerList(NewUI(true)) })
	if !ok {
		t.Fatalf("no list:\n%s", stderr)
	}
	var out []string
	for _, w := range workers {
		line := string(w.Name)
		for _, kb := range w.KnowledgeBases {
			on := ":off"
			if kb.On {
				on = ":on"
			}
			line += on
		}
		out = append(out, line)
	}
	return strings.Join(out, " ")
}

// Every worker is listed once: a knowledge base's own for the set it starts
// on, `local`, is on; its other sets are off; and one this machine provides is
// on at a knowledge base that has never started, and names its provider, alone.
func TestEveryWorkerIsListedOnceWithWhereItIsOn(t *testing.T) {
	for why, c := range map[string]struct {
		started bool
		want    string
	}{
		"before its first start": {false, "local:on cloud:on ollama-gemma:off"},
		"once it has started":    {true, "local:on cloud:off ollama-gemma:off"},
	} {
		t.Run(why, func(t *testing.T) {
			root := knownKB(t, "anthropic", c.started)
			addCloud(t)
			if got := listedWorkers(t); got != c.want {
				t.Errorf("the workers are %q, want %q", got, c.want)
			}
			stdout := mustWorker(t, "list")
			harness.MustContainAll(t, "stdout", stdout, "local (each knowledge base's own models)", "cloud (this machine's models)", root,
				"every job with anthropic claude-haiku-4-5", "did:web:"+exampleDomain)
		})
	}
}

// A list writes nothing: what a machine that never had a worker has is said,
// and no document of its is made.
func TestAListOfWorkersWritesNothing(t *testing.T) {
	harness.Home(t)
	t.Chdir(t.TempDir())
	code, stdout, stderr := workerOutput(t, "list")
	if code != 0 || stdout != "" {
		t.Errorf("exit %d, stdout %q", code, stdout)
	}
	harness.MustContainAll(t, "stderr", stderr, "This machine has no worker")
	for _, path := range []string{workerPoolDocumentPath(), workerStatePath()} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("a list left %s: %v", path, err)
		}
	}
}

// A knowledge base whose folder is gone, or whose documents cannot be read, is
// said, and hides no other's workers.
func TestAKnowledgeBaseThatCannotBeReadHidesNoOther(t *testing.T) {
	gone, broken := clonedKB(t), clonedKB(t)
	root := knownKB(t, "anthropic", true)
	registerRootUse(kbRoot{dir: gone}, true, "anthropic")
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	registerRootUse(kbRoot{dir: broken}, true, "no-such-set")
	code, stdout, stderr := workerOutput(t, "list")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr)
	}
	harness.MustContainAll(t, "stdout", stdout, root, gone+" is gone", broken+" has cannot be read")
}

// `add` gives the worker a key of its own and one model for every job, in this
// machine's document, where a person's comments stay; it is what the control
// API answers.
func TestWorkerAddGivesItAKeyAndEveryJob(t *testing.T) {
	knownKB(t, "anthropic", true)
	if _, err := loadWorkerPoolDocument(false); err != nil {
		t.Fatal(err)
	}
	path := workerPoolDocumentPath()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("# mine\n"), before...), 0o644); err != nil {
		t.Fatal(err)
	}
	addCloud(t)
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(text), "# mine\n") {
		t.Errorf("the comment is gone:\n%s", text)
	}
	pool, err := loadWorkerPoolDocument(false)
	if err != nil {
		t.Fatal(err)
	}
	defs, err := machineWorkers(pool)
	if err != nil || len(defs) != 1 || defs[0].name != "cloud" {
		t.Fatalf("the document provides %v, %v", workerNames(defs), err)
	}
	if len(defs[0].jobs) != len(engineJobs()) {
		t.Errorf("cloud does %d jobs of %d", len(defs[0].jobs), len(engineJobs()))
	}
	for _, j := range defs[0].jobs {
		if *j.engine != (api.Engine{Provider: api.InferenceProviderAnthropic, Model: "claude-haiku-4-5"}) {
			t.Errorf("cloud does %s with %+v", j.job.name, *j.engine)
		}
	}
	u := NewUI(true)
	cloud, ok := keptWorkerKey(u, "cloud")
	if !ok || cloud.thumbprint == "" {
		t.Fatal("cloud has no key")
	}
	if local, _ := loadOrCreateWorkerKey(u, localWorker); local.thumbprint == cloud.thumbprint {
		t.Error("cloud signs with local's key")
	}
}

// A name is one worker's, on this machine and in each of its knowledge bases'
// documents, and is plain. A refused add makes no key and changes no document.
func TestAWorkerIsNotAddedByANameAnotherHas(t *testing.T) {
	knownKB(t, "anthropic", true)
	addCloud(t)
	before, err := os.ReadFile(workerPoolDocumentPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		code api.ControlErrorCode
	}{
		{"cloud", api.ControlErrorCodeWorkerNameTaken},
		{"local", api.ControlErrorCodeWorkerNameTaken},
		{"ollama-gemma", api.ControlErrorCodeWorkerNameTaken},
		{"anthropic", api.ControlErrorCodeWorkerNameTaken},
		{"Big", api.ControlErrorCodeInvalidParams},
		{"-", api.ControlErrorCodeInvalidParams},
	} {
		u := refusable()
		var ok bool
		harness.CaptureOutput(t, func() { _, ok = addWorker(u, c.name, "anthropic", "claude-haiku-4-5") })
		if ok || refusedAs(u) != c.code {
			t.Errorf("%q: added %v, refused as %q, want %q", c.name, ok, refusedAs(u), c.code)
		}
		if key, _ := keptWorkerKey(NewUI(true), c.name); c.name != "cloud" && key.thumbprint != "" {
			t.Errorf("%q was refused, and has a key", c.name)
		}
	}
	if after, _ := os.ReadFile(workerPoolDocumentPath()); string(after) != string(before) {
		t.Errorf("a refused add changed the document:\n%s", after)
	}
}

// Switched on or off where no stack runs, a worker is so from the next start:
// kept, and said again by the list. Each says which worker and where.
func TestAWorkerIsSwitchedForAKnowledgeBaseThatDoesNotRun(t *testing.T) {
	root := knownKB(t, "anthropic", true)
	addCloud(t)
	mustWorker(t, "kb", "add", "--worker", "cloud", "--root", root)
	mustWorker(t, "kb", "remove", "--worker", "local", "--root", root)
	if got, want := listedWorkers(t), "local:off cloud:on ollama-gemma:off"; got != want {
		t.Errorf("the workers are %q, want %q", got, want)
	}
	if on := keptState(t).KnowledgeBases[exampleDomain].On; !reflect.DeepEqual(on, map[string]bool{"cloud": true, "local": false}) {
		t.Errorf("kept %v", on)
	}

	u := refusable()
	harness.CaptureOutput(t, func() { switchWorker(u, "clod", root, true) })
	if refusedAs(u) != api.ControlErrorCodeUnknownWorker {
		t.Errorf("a name that is no worker's is refused as %q", refusedAs(u))
	}
	if on := keptState(t).KnowledgeBases[exampleDomain].On; len(on) != 2 {
		t.Errorf("a refused switch kept %v", on)
	}
}

// Where no stack runs and somebody else runs the issuer, no start locks the
// account of a worker switched off: that it is still open, and whose it is to
// lock, is a warning. Switched on, there is nothing to warn of.
func TestAWorkerSwitchedOffAtSomebodyElsesIssuerIsSaidToBeOpenWithNoStackRunning(t *testing.T) {
	root := knownKB(t, "anthropic", true)
	replaceIn(t, filepath.Join(root, ".xynolog", "stack", "knowledge-base.yaml"), "    shared:\n      accessTokenLifespan: 300\n",
		"    external: { type: oidc, url: \"https://id.example.com/realms/kb\" }\n")
	for _, on := range []bool{false, true} {
		var warned []string
		u := &UI{refused: &refusal{}, said: func(kind api.ProgressKind, text string) {
			if kind == api.ProgressKindWarn {
				warned = append(warned, text)
			}
		}}
		if _, ok := switchWorker(u, localWorker, root, on); !ok {
			t.Fatalf("on %v: refused: %+v", on, u.refused)
		}
		var want []string
		if !on {
			want = []string{"xynolog-worker-local can still sign in at https://id.example.com/realms/kb: whoever runs that issuer locks its account there."}
		}
		if !slices.Equal(warned, want) {
			t.Errorf("on %v: warned %q, want %q", on, warned, want)
		}
	}
}

// Before its first start, a knowledge base's worker is switched off for that
// start, which then does not switch it on.
func TestAWorkerSwitchedOffBeforeTheFirstStartStaysOff(t *testing.T) {
	root := knownKB(t, "anthropic", false)
	addCloud(t)
	mustWorker(t, "kb", "remove", "--worker", "cloud", "--root", root)
	if got, want := listedWorkers(t), "local:on cloud:off ollama-gemma:off"; got != want {
		t.Errorf("the workers are %q, want %q", got, want)
	}
}

// `remove` takes the worker out of the document and off every knowledge base,
// and destroys its key; the key its accounts were given is still known, by
// which the next start of each locks its account.
func TestWorkerRemoveLeavesNothingOfItButWhatLocksItsAccounts(t *testing.T) {
	root := knownKB(t, "anthropic", true)
	addCloud(t)
	mustWorker(t, "kb", "add", "--worker", "cloud", "--root", root)
	key, _ := keptWorkerKey(NewUI(true), "cloud")
	changed(t, func(s *workerState) {
		s.registered(exampleDomain, "cloud", key.thumbprint)
		s.add("cloud", servedAt("far.example:kb", "https://far", "xynolog-worker-alice", ""))
	})
	stdout := mustWorker(t, "remove", "cloud")
	harness.MustContainAll(t, "stdout", stdout, "removed cloud", exampleDomain+" are locked at their next start", "far.example:kb, which somebody else runs, still has an account")
	if got, want := listedWorkers(t), "local:on ollama-gemma:off"; got != want {
		t.Errorf("the workers are %q, want %q", got, want)
	}
	if key, _ := keptWorkerKey(NewUI(true), "cloud"); key.thumbprint != "" {
		t.Error("its key is kept")
	}
	state := keptState(t)
	if _, serves := state.Workers["cloud"]; serves {
		t.Errorf("it still serves %+v", state.Workers["cloud"])
	}
	kb := state.KnowledgeBases[exampleDomain]
	if _, said := kb.On["cloud"]; said || kb.Keys["cloud"] != key.thumbprint {
		t.Errorf("kept %+v, want its key's thumbprint alone", kb)
	}
}

// A worker a knowledge base defines is no command's to remove: it is switched
// off, and removing it says so.
func TestAKnowledgeBasesOwnWorkerIsNotRemoved(t *testing.T) {
	knownKB(t, "anthropic", true)
	for _, name := range []string{"local", "ollama-gemma"} {
		code, _, stderr := workerOutput(t, "remove", name)
		if code != 1 {
			t.Errorf("remove %s: exit %d, want 1", name, code)
		}
		harness.MustContainAll(t, "stderr", stderr, "xynolog worker kb remove --worker "+name)
	}
	if code, _, stderr := workerOutput(t, "remove", "nobody"); code != 1 || !strings.Contains(stderr, `no worker "nobody"`) {
		t.Errorf("remove of a name that is no worker's: exit %d\n%s", code, stderr)
	}
}

// A worker whose account cannot be locked is not removed: it would keep an
// account that reads, and nothing would be left here to lock it by.
func TestAWorkerThatCannotBeLockedIsNotRemoved(t *testing.T) {
	admin := newStubAdmin(t, fixtureKB(t).key(), correctRealm())
	root := syncFixture(t, admin)
	registerRootUse(kbRoot{dir: root}, true, "anthropic")
	t.Setenv("ANTHROPIC_API_KEY", "")
	addCloud(t)
	key, _ := keptWorkerKey(NewUI(true), "cloud")
	admin.hold(workerRep("cloud", key.registeredKey))
	changed(t, func(s *workerState) { s.registered(exampleDomain, "cloud", key.thumbprint) })

	admin.refuseWrites = true
	code, _, stderr := workerOutput(t, "remove", "cloud")
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	harness.MustContainAll(t, "stderr", stderr, "Locking the account of the worker cloud at "+exampleDomain)
	if kept, _ := keptWorkerKey(NewUI(true), "cloud"); kept.thumbprint != key.thumbprint {
		t.Error("its key was destroyed first")
	}
	if !strings.Contains(listedWorkers(t), "cloud") {
		t.Error("it was removed all the same")
	}

	admin.refuseWrites = false
	mustWorker(t, "remove", "cloud")
	if !admin.locked("xynolog-worker-cloud") || admin.locked(workerClientID(localWorker)) {
		t.Error("want cloud's account locked, and no other")
	}
}

// A knowledge base somebody else runs is one worker's of this machine's: the
// gateway says which issuer it trusts, and that is kept, to the owner alone.
func TestWorkerKBAddServesAKnowledgeBaseSomebodyElseRuns(t *testing.T) {
	knownKB(t, "anthropic", true)
	addCloud(t)
	first, second := gatewayNaming(t, "https://id.one/realms/kb"), gatewayNaming(t, "https://id.two/realms/kb")
	stdout := mustWorker(t, "kb", "add", "far.example:kb", "--worker", "cloud", "--gateway", first, "--client-id", "xynolog-worker-alice")
	harness.MustContainAll(t, "stdout", stdout, "cloud: added far.example:kb", "https://id.one/realms/kb")
	if got, want := listedWorkers(t), "local:on cloud:off:on ollama-gemma:off"; got != want {
		t.Errorf("the workers are %q, want %q", got, want)
	}
	stdout = mustWorker(t, "kb", "add", "far.example:kb", "--worker", "cloud", "--gateway", second, "--client-id", "xynolog-worker-zed")
	harness.MustContainAll(t, "stdout", stdout, "replaced far.example:kb")
	want := servedKB{Domain: "far.example:kb", GatewayUrl: second, Identity: api.WorkerKnowledgeBaseConfigIdentity{Issuer: "https://id.two/realms/kb", ClientId: "xynolog-worker-zed"}}
	if got := keptState(t).Workers["cloud"].Elsewhere; len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("kept %+v, want %+v", got, want)
	}
	if open := harness.OpenToOthers(t, workerStatePath()); open != "" {
		t.Errorf("what is kept %s", open)
	}
	harness.MustContainAll(t, "stdout", mustWorker(t, "list"), "somebody else runs it", second, "xynolog-worker-zed")

	mustWorker(t, "kb", "remove", "far.example:kb", "--worker", "cloud")
	if got := keptState(t).Workers["cloud"].Elsewhere; len(got) != 0 {
		t.Errorf("still serves %+v", got)
	}
	if code, _, stderr := workerOutput(t, "kb", "remove", "far.example:kb", "--worker", "cloud"); code != 1 {
		t.Errorf("a second remove: exit %d\n%s", code, stderr)
	}
}

// What the worker commands cannot do is refused, and keeps nothing.
func TestTheWorkerCommandsRefuseWhatTheyCannotDo(t *testing.T) {
	root := knownKB(t, "anthropic", true)
	addCloud(t)
	named := gatewayNaming(t, "https://id.far/realms/kb")
	before := keptState(t)
	elsewhere := func(domain, worker, gateway string) []string {
		return []string{"kb", "add", domain, "--worker", worker, "--gateway", gateway, "--client-id", "xynolog-worker-alice"}
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{elsewhere("far.example:kb", "cloud", harness.DeadOrigin(t)), "Nothing is added"},
		{elsewhere("far.example:kb", "cloud", gatewayNaming(t)), "published no authorization server"},
		{elsewhere("not a domain", "cloud", named), "is not a knowledge base's domain"},
		{elsewhere("far.example:kb", "local", named), "one somebody else runs gives it none"},
		{elsewhere("far.example:kb", "nobody", named), `no worker "nobody"`},
		{elsewhere(exampleDomain, "cloud", named), "--root " + root},
		{[]string{"kb", "add", "far.example:kb", "--worker", "cloud"}, "--gateway <url> and --client-id <id>"},
		{[]string{"kb", "add", "--root", root}, "Say which worker"},
		{[]string{"kb", "add", "--worker"}, "Missing value for --worker"},
		{[]string{"kb", "remove", "--root", root}, "Say which worker"},
		{[]string{"kb", "remove", "a.example:kb", "--worker", "cloud", "--root", root}, "remove takes one knowledge base"},
		{[]string{"kb", "remove", "a.example:kb", "--worker", "cloud", "--gateway", "x"}, "Unknown flag: --gateway"},
		{[]string{"kb"}, "worker kb takes add or remove"},
		{[]string{"kb", "list"}, "worker kb takes add or remove"},
		{[]string{"list", "local"}, "Unknown argument: local"},
		{[]string{"add", "big"}, "add takes one name and a provider"},
		{[]string{"add", "big", "--inference", "openai"}, "openai"},
		{[]string{"remove"}, "remove takes one name"},
	} {
		code, _, stderr := workerOutput(t, c.args...)
		if code != 1 {
			t.Errorf("%v: exit %d, want 1", c.args, code)
		}
		harness.MustContainAll(t, "stderr", stderr, c.want)
	}
	if after := keptState(t); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused command kept %+v, where there was %+v", after, before)
	}
}

// planned: the workers' part of a start of the fixture knowledge base, placing
// its gateway on gatewayPort.
func planned(t *testing.T, pool workerPoolDocument, gatewayPort int, asked workerAsked) (workersPlan, error) {
	t.Helper()
	w, err := workersAt(fixtureKB(t), fixtureStack(t, "anthropic"), pool, true, asked)
	if err != nil {
		t.Fatal(err)
	}
	return w, w.place(gatewayPort)
}

// A start runs each worker that is on, and those of this machine's that serve
// a knowledge base elsewhere; it takes off the lists every local knowledge base
// whose gateway was on the port its own takes. Planning it changes nothing.
func TestAStartPlansWhichWorkersItRunsAndWhomItDisplaces(t *testing.T) {
	harness.Home(t)
	pool := poolOf(provided("cloud", "anthropic", "claude"), provided("far", "anthropic", "claude"), provided("idle", "anthropic", "claude"))
	kept := changed(t, func(s *workerState) {
		s.serve("local", servedAt("a.example:kb", "http://192.168.64.1:14000", "xynolog-worker-local", "m"))
		s.serve("local", servedAt("b.example:kb", "http://192.168.64.1:14001", "xynolog-worker-local", "m"))
		s.serve("idle", servedAt("b.example:kb", "http://192.168.64.1:14001", "xynolog-worker-idle", ""))
		s.add("far", servedAt("far.example:kb", "https://far", "xynolog-worker-alice", ""))
		s.turn(exampleDomain, "cloud", true)
	})
	w, err := planned(t, pool, 14000, workerAsked{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"local", "cloud", "far"}; !slices.Equal(w.runs, want) {
		t.Errorf("it runs %v, want %v: idle serves another alone, which this start leaves be", w.runs, want)
	}
	if want := []string{"a.example:kb"}; !slices.Equal(w.displaced, want) {
		t.Errorf("it displaces %v, want %v", w.displaced, want)
	}
	if ports := portNumbers(w.needs); len(ports) != 3 || ports[0] != 24100 {
		t.Errorf("it needs the ports %v, want local's 24100 and one each", ports)
	}
	if after := keptState(t); !reflect.DeepEqual(after, kept) {
		t.Errorf("planning changed what is kept: %+v", after)
	}

	w, err = planned(t, pool, 14000, workerAsked{name: "cloud"})
	if err != nil || !slices.Equal(w.runs, []string{"cloud"}) || len(w.displaced) != 0 {
		t.Errorf("a start of cloud alone runs %v and displaces %v, %v", w.runs, w.displaced, err)
	}
}

// A knowledge base one of this machine's workers serves as somebody else's is
// refused its own start, naming the worker and how to take it off: a worker
// refuses a document that names a domain twice.
func TestAKnowledgeBaseServedAsSomebodyElsesIsRefusedItsStart(t *testing.T) {
	harness.Home(t)
	changed(t, func(s *workerState) {
		s.add("cloud", servedAt(exampleDomain, "https://far", "xynolog-worker-alice", ""))
	})
	_, err := planned(t, poolOf(provided("cloud", "anthropic", "claude")), 14000, workerAsked{})
	if err == nil || !strings.Contains(err.Error(), "xynolog worker kb remove "+exampleDomain+" --worker cloud") {
		t.Errorf("err = %v, want the way to take it off", err)
	}
}

// Each worker is handed the keys its own document names, and no other's: that
// is what makes a worker with one provider's key no holder of another's.
func TestEachWorkerIsHandedItsOwnKeysAlone(t *testing.T) {
	harness.Home(t)
	cloud := provided("cloud", "openai", "gpt")
	cloud.Providers["openai"] = api.Provider{ApiKey: &api.SecretRef{FromEnv: "OPENAI_API_KEY"}}
	changed(t, func(s *workerState) {
		other := servedAt("b.example:kb", "http://192.168.64.1:14001", "xynolog-worker-local", "m")
		variable := "OTHER_KEY"
		other.Engines[0].ApiKeyEnv = &variable
		s.serve("local", other)
		s.turn(exampleDomain, "cloud", true)
	})
	w, err := planned(t, poolOf(cloud), 14000, workerAsked{})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.secretsOf("local"); !slices.Equal(got, []string{"ANTHROPIC_API_KEY", "OTHER_KEY"}) {
		t.Errorf("local is handed %v", got)
	}
	if got := w.secretsOf("cloud"); !slices.Equal(got, []string{"OPENAI_API_KEY"}) {
		t.Errorf("cloud is handed %v", got)
	}
	if k, ok := w.namer("OTHER_KEY"); !ok || !strings.Contains(k.by, "b.example:kb") {
		t.Errorf("OTHER_KEY is named by %+v", k)
	}
	if _, ok := w.namer("UNNAMED"); ok {
		t.Error("a variable nobody names has a namer")
	}
}

// What is kept and cannot be read is refused by every command that reads it,
// naming the file: never read as nothing.
func TestWhatIsKeptAndCannotBeReadIsRefused(t *testing.T) {
	root := knownKB(t, "anthropic", true)
	addCloud(t)
	if err := writeOwnerOnly(workerStatePath(), []byte(`[{"domain": "a.example:kb"}]`)); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"list"},
		{"remove", "cloud"},
		{"key", "--worker", "cloud"},
		{"kb", "add", "--worker", "cloud", "--root", root},
		{"kb", "remove", "--worker", "cloud", "--root", root},
		{"kb", "remove", "a.example:kb", "--worker", "cloud"},
	} {
		code, _, stderr := workerOutput(t, args...)
		if code != 1 {
			t.Errorf("%v: exit %d, want 1", args, code)
		}
		harness.MustContainAll(t, "stderr", stderr, workerStatePath())
	}
}

// Forgetting a knowledge base takes it off every worker's list, and keeps what
// was said of each worker there, for a start that brings it back.
func TestForgettingAKnowledgeBaseTakesItOffEveryWorkersList(t *testing.T) {
	root := knownKB(t, "anthropic", true)
	changed(t, func(s *workerState) {
		s.serve("local", servedAt(exampleDomain, "http://192.168.64.1:14000", "xynolog-worker-local", "m"))
		s.serve("cloud", servedAt(exampleDomain, "http://192.168.64.1:14000", "xynolog-worker-cloud", ""))
		s.turn(exampleDomain, "cloud", true)
	})
	if _, ok := forgetRoot(NewUI(true), root); !ok {
		t.Fatal("not forgotten")
	}
	state := keptState(t)
	if len(state.Workers) != 0 {
		t.Errorf("still served: %+v", state.Workers)
	}
	if on, said := state.said(exampleDomain, "cloud"); !on || !said {
		t.Error("what was said of cloud there is gone")
	}
}
