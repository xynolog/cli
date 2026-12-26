package main_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xynolog/cli/internal/launcher/harness"

	"github.com/xynolog/sdk/go/api"
)

// controlAPIVersion: the version the spec's ApiVersion.json fixes.
func controlAPIVersion(t *testing.T) string {
	t.Helper()
	text, err := os.ReadFile(harness.ProtocolSpec(t, "control", "ApiVersion.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Const string `json:"const"`
	}
	if err := json.Unmarshal(text, &schema); err != nil || schema.Const == "" {
		t.Fatalf("ApiVersion.json fixes no version: %s", text)
	}
	return schema.Const
}

// controlMessage: any line xynolog control writes.
type controlMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

// wireLog: what xynolog control writes on stderr, kept for a failure to show.
type wireLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *wireLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *wireLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// controlClient: one xynolog control process, spoken to a line at a time.
type controlClient struct {
	t          *testing.T
	apiVersion string
	stdin      io.WriteCloser
	stderr     *wireLog
	lines      chan string
	exited     chan error
	lastID     int
}

// fail ends the test with what xynolog control wrote on stderr.
func (c *controlClient) fail(format string, a ...any) {
	c.t.Helper()
	c.t.Fatalf(format+"\nstderr:\n%s", append(a, c.stderr)...)
}

func startControl(t *testing.T, s *scenario) *controlClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	cmd := s.command(ctx, "control")
	cmd.Stdin = nil
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := &wireLog{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting xynolog control: %v", err)
	}
	c := &controlClient{t: t, apiVersion: controlAPIVersion(t), stdin: stdin, stderr: stderr, lines: make(chan string), exited: make(chan error, 1)}
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 1<<20), 1<<24)
		for scanner.Scan() {
			c.lines <- scanner.Text()
		}
		close(c.lines)
		c.exited <- cmd.Wait()
	}()
	return c
}

// call sends method a request of params, apiVersion stated, and gives its
// result and the progress lines sent for it. Every line read on the way is a
// JSON-RPC 2.0 message.
func (c *controlClient) call(method string, params map[string]any) (json.RawMessage, []string) {
	c.t.Helper()
	c.lastID++
	id := c.lastID
	params["apiVersion"] = c.apiVersion
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if _, err := c.stdin.Write(append(line, '\n')); err != nil {
		c.fail("%s: writing the request: %v", method, err)
	}
	var progress []string
	deadline := time.After(5 * time.Minute)
	for {
		select {
		case <-deadline:
			c.fail("%s: no answer in five minutes; progress so far: %v", method, progress)
		case text, open := <-c.lines:
			if !open {
				c.fail("%s: xynolog control ended before answering; progress: %v", method, progress)
			}
			var m controlMessage
			if err := json.Unmarshal([]byte(text), &m); err != nil || m.JSONRPC != "2.0" {
				c.fail("%s: xynolog control wrote a line that is not a JSON-RPC message: %q", method, text)
			}
			if m.Method == "notifications/progress" {
				var p struct {
					RequestID int    `json:"requestId"`
					Kind      string `json:"kind"`
					Text      string `json:"text"`
				}
				if err := json.Unmarshal(m.Params, &p); err != nil {
					c.fail("%s: progress %s: %v", method, m.Params, err)
				}
				if p.RequestID != id {
					c.fail("%s: progress of request %d arrived after its answer: %s: %s", method, p.RequestID, p.Kind, p.Text)
				}
				progress = append(progress, p.Kind+": "+p.Text)
				continue
			}
			if m.Method != "" {
				continue
			}
			if string(m.ID) != itoa(id) {
				c.fail("%s: answered under id %s, want %d", method, m.ID, id)
			}
			if m.Error != nil {
				c.fail("%s: refused %d %s %s; progress: %v", method, m.Error.Code, m.Error.Message, m.Error.Data, progress)
			}
			return m.Result, progress
		}
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// end closes the server's stdin, which ends it, and gives how it exited.
func (c *controlClient) end() error {
	c.t.Helper()
	if err := c.stdin.Close(); err != nil {
		c.t.Fatal(err)
	}
	deadline := time.After(time.Minute)
	lines := c.lines
	for {
		select {
		case text, open := <-lines:
			if !open {
				lines = nil
				continue
			}
			c.t.Errorf("xynolog control wrote %q after its last request was answered", text)
		case err := <-c.exited:
			return err
		case <-deadline:
			c.fail("xynolog control did not end within a minute of its stdin closing")
		}
	}
}

type wireStatus struct {
	KnowledgeBases []struct {
		Key      string `json:"key"`
		Recorded bool   `json:"recorded"`
		Healthy  bool   `json:"healthy"`
		Starting bool   `json:"starting"`
	} `json:"knowledgeBases"`
	Shared []json.RawMessage `json:"shared"`
}

// A client drives a whole lifecycle over xynolog control's stdio: what the
// launcher is, a start, the snapshot of the stack it started, a stop, and the
// snapshot after. Each operation's narration arrives as its progress, and
// nothing else reaches stdout but JSON-RPC messages; closing stdin ends the
// server cleanly.
func TestControlDrivesALifecycleOverStdio(t *testing.T) {
	s := newScenario(t, "container")
	c := startControl(t, s)

	about, _ := c.call("launcher.about", map[string]any{})
	var described struct {
		APIVersions []string `json:"apiVersions"`
	}
	if err := json.Unmarshal(about, &described); err != nil || !slices.Contains(described.APIVersions, c.apiVersion) {
		t.Errorf("launcher.about answered %s, which names no %s", about, c.apiVersion)
	}

	started, progress := c.call("stack.start", map[string]any{"runtime": "container"})
	var start struct {
		DryRun        bool `json:"dryRun"`
		KnowledgeBase *struct {
			Key     string `json:"key"`
			Healthy bool   `json:"healthy"`
		} `json:"knowledgeBase"`
	}
	if err := json.Unmarshal(started, &start); err != nil || start.DryRun || start.KnowledgeBase == nil || !start.KnowledgeBase.Healthy {
		t.Fatalf("stack.start answered %s, want the knowledge base healthy\nprogress: %v", started, progress)
	}
	if len(progress) == 0 {
		t.Error("stack.start sent no progress: a start narrates what it does")
	}

	snapshot, _ := c.call("status.snapshot", map[string]any{})
	var running wireStatus
	if err := json.Unmarshal(snapshot, &running); err != nil {
		t.Fatalf("status.snapshot answered %s: %v", snapshot, err)
	}
	if len(running.KnowledgeBases) != 1 || running.KnowledgeBases[0].Key != start.KnowledgeBase.Key ||
		!running.KnowledgeBases[0].Recorded || !running.KnowledgeBases[0].Healthy {
		t.Errorf("status.snapshot after the start answered %s, want the one knowledge base started, recorded and healthy", snapshot)
	}

	stopped, progress := c.call("stack.stop", map[string]any{})
	var stop struct {
		DryRun bool `json:"dryRun"`
	}
	if err := json.Unmarshal(stopped, &stop); err != nil || stop.DryRun {
		t.Errorf("stack.stop answered %s\nprogress: %v", stopped, progress)
	}

	after, _ := c.call("status.snapshot", map[string]any{})
	var quiet wireStatus
	if err := json.Unmarshal(after, &quiet); err != nil {
		t.Fatalf("status.snapshot answered %s: %v", after, err)
	}
	for _, kb := range quiet.KnowledgeBases {
		if kb.Healthy || kb.Starting {
			t.Errorf("status.snapshot after the stop answered %s, want nothing running", after)
		}
	}

	if err := c.end(); err != nil {
		t.Errorf("xynolog control ended with %v when its stdin closed, want exit 0", err)
	}
}

// startedContainer: a container a start ran, as its run line has it.
type startedContainer struct{ memory, line string }

// startedContainers: each container argv ran detached, by its name; the last
// run of a name is the one that stands.
func startedContainers(t *testing.T, argv string) map[string]startedContainer {
	t.Helper()
	started := map[string]startedContainer{}
	for _, line := range strings.Split(argv, "\n") {
		words := strings.Fields(line)
		if !slices.Contains(words, "run") || !slices.Contains(words, "-d") {
			continue
		}
		after := func(flag string) string {
			i := slices.Index(words, flag)
			if i < 0 || i+1 >= len(words) {
				t.Fatalf("a container was run with no %s: %s", flag, line)
			}
			return words[i+1]
		}
		started[after("--name")] = startedContainer{memory: after("--memory"), line: line}
	}
	return started
}

// statusSnapshot: what status.snapshot answers for s, asked of a control
// server that ends with the call.
func statusSnapshot(t *testing.T, s *scenario) api.StatusSnapshotResult {
	t.Helper()
	c := startControl(t, s)
	answer, _ := c.call("status.snapshot", map[string]any{})
	if err := c.end(); err != nil {
		t.Errorf("xynolog control ended with %v when its stdin closed, want exit 0", err)
	}
	var snapshot api.StatusSnapshotResult
	if err := json.Unmarshal(answer, &snapshot); err != nil {
		t.Fatalf("status.snapshot answered %s: %v", answer, err)
	}
	return snapshot
}

// statusServices: every service the status gives for s, its one knowledge
// base's and then the shared.
func statusServices(t *testing.T, s *scenario) []api.ServiceStatus {
	t.Helper()
	snapshot := statusSnapshot(t, s)
	if len(snapshot.KnowledgeBases) != 1 {
		t.Fatalf("status.snapshot answered for %d knowledge bases, want one: %+v", len(snapshot.KnowledgeBases), snapshot.KnowledgeBases)
	}
	return slices.Concat(snapshot.KnowledgeBases[0].Services, snapshot.Shared)
}

// addressesGiven: each address the status gives a knowledge base at, as JSON
// with its members in order.
func addressesGiven(t *testing.T, s *scenario) []string {
	t.Helper()
	var given []string
	for _, kb := range statusSnapshot(t, s).KnowledgeBases {
		if kb.Kb == nil {
			continue
		}
		text, err := json.Marshal(kb.Kb)
		if err != nil {
			t.Fatal(err)
		}
		var members map[string]any
		if err := json.Unmarshal(text, &members); err != nil {
			t.Fatal(err)
		}
		if text, err = json.Marshal(members); err != nil {
			t.Fatal(err)
		}
		given = append(given, string(text))
	}
	slices.Sort(given)
	return given
}

// The status gives a knowledge base the address it answers at on this machine:
// a local one's gateway, a codespace one's forward. With it go its identity
// and where it runs, and nothing else: a secret least of all.
func TestTheStatusGivesAKnowledgeBaseItsAddress(t *testing.T) {
	const (
		local     = `{"did":"did:web:example.github.io:test-kb","host":"localhost","managedBy":"xynolog-launcher","placement":"local","port":4000,"siteName":"Test Knowledge Base"}`
		codespace = `{"did":"did:web:example.github.io:test-kb","host":"localhost","managedBy":"xynolog-launcher","placement":"codespace","port":4000,"repo":"` + csRepo + `"}`
	)
	at4001 := strings.Replace(codespace, "4000", "4001", 1)
	type step struct {
		args  []string
		given []string
	}
	for _, c := range []struct {
		name     string
		sequence []step
	}{
		// A did names a knowledge base, not a running copy of it: a clone and a
		// codespace of one repository are one knowledge base at two addresses,
		// and neither hides the other. The local stack holds 4000, so the
		// forward is given the next port. A stack that is gone is at no address.
		{"one in two places at both", []step{
			{[]string{"start", "--runtime", "container"}, []string{local}},
			{[]string{"start", "--runtime", "codespace"}, []string{at4001, local}},
			{[]string{"stop", "--repo", csRepo, "--delete"}, []string{local}},
			{[]string{"stop", "--runtime", "container"}, nil},
		}},
		// One process holds a port, so one knowledge base is at it. A local
		// start drops the forward that holds its port, whose record keeps the
		// port and says nothing answers there: then, and once the local stack
		// is gone too.
		{"a dropped forward at none", []step{
			{[]string{"start", "--runtime", "codespace"}, []string{codespace}},
			{[]string{"start", "--runtime", "container"}, []string{local}},
			{[]string{"stop", "--runtime", "container"}, nil},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newCodespaceScenario(t)
			for _, step := range c.sequence {
				if stdout, stderr, code := s.run(t, step.args...); code != 0 {
					t.Fatalf("%v: exit %d\nstdout:\n%s\nstderr:\n%s", step.args, code, stdout, stderr)
				}
				// Asked from outside the clone, the status is of every stack.
				s.cwd, s.noGitRoot = t.TempDir(), true
				given := addressesGiven(t, s)
				s.cwd, s.noGitRoot = "", false
				if !slices.Equal(given, step.given) {
					t.Errorf("after %v the addresses are\n  %v\nwant\n  %v", step.args, given, step.given)
				}
			}
		})
	}
}

// The status says which container each running service is in, as the start ran
// it: the name, the image and the memory its run line has, and when it was
// recorded. A record that holds no memory, as an earlier launcher's of Ollama
// and of the telemetry does not, says none of it, and the next start runs that
// service afresh, once. One that holds another memory is run afresh too.
func TestTheStatusSaysWhichContainerEachServiceRunsIn(t *testing.T) {
	s := newScenario(t, "container")
	// A ceiling of the document's own, which is not the launcher's default.
	const smelter = "    image: ghcr.io/xynolog/xynolog-smelter:latest\n    resources: { limits: { memory: "
	editDocument(t, s, "index.yaml", smelter+"2G", smelter+"8G")
	began := time.Now().Add(-time.Second)
	start := func(label string) (stdout string) {
		t.Helper()
		stdout, stderr, code := s.run(t, "start")
		if code != 0 {
			t.Fatalf("%s: exit %d\nstdout:\n%s\nstderr:\n%s", label, code, stdout, stderr)
		}
		return stdout
	}
	start("the first start")
	started := startedContainers(t, string(s.mustLog(t)))
	for name, c := range started {
		scripted := strings.TrimPrefix(name, "xynolog-")
		s.extraEnv = append(s.extraEnv, "FAKERT_STATE_"+scripted+"=running", "FAKERT_IMAGE_"+scripted+"="+imageOf(t, s, name, c))
	}

	said := map[string]bool{}
	for _, service := range statusServices(t, s) {
		if service.State != "running" {
			if service.Container != nil {
				t.Errorf("%s is %s, and is said to run in %+v", service.Role, service.State, *service.Container)
			}
			continue
		}
		if service.Container == nil {
			t.Errorf("%s runs, and no container is said", service.Role)
			continue
		}
		got, ran := *service.Container, started[service.Container.Name]
		said[got.Name] = true
		if ran.memory == "" || string(got.Memory) != ran.memory || !slices.Contains(strings.Fields(ran.line), string(got.Image)) {
			t.Errorf("%s is said to run in %+v; it was run by: %s", service.Role, got, ran.line)
		}
		at, err := time.Parse(time.RFC3339, got.StartedAt)
		if err != nil || at.Before(began) || at.After(time.Now()) {
			t.Errorf("%s is said to have started at %q: %v", service.Role, got.StartedAt, err)
		}
	}
	for name := range started {
		if !said[name] {
			t.Errorf("%s was started, and no service is said to run in it", name)
		}
	}

	if got := started["xynolog-example.github.io-test-kb-smelter"].memory; got != "8G" {
		t.Errorf("the smelter was run with %s, want the 8G its document states", got)
	}

	recordMemory(t, s, map[string]string{"xynolog-ollama": "", "xynolog-jaeger": "", "xynolog-prometheus": "", "xynolog-otel-collector": "512M"})
	for _, service := range statusServices(t, s) {
		if contains := service.Role == "traces" || service.Role == "metrics" || service.Role == "inference"; contains &&
			(service.State != "running" || service.Container != nil) {
			t.Errorf("with no memory recorded, %s is %s in %+v, want it running in no container it names", service.Role, service.State, service.Container)
		}
	}
	mustContain(t, "the start after", start("the start after"),
		"inference — Ollama container on", "traces — Jaeger UI on", "metrics — Prometheus on", "collector — OTLP on")
	afresh := readSharedRecords(t, s)
	mustContain(t, "the one after that", start("the one after that"), "inference — the shared Ollama already running",
		"traces — Jaeger already running", "metrics — Prometheus already running", "collector — OTel already running")
	for name, record := range readSharedRecords(t, s).Shared {
		if before := afresh.Shared[name]; before == nil || record.Memory == "" || record.StartedAt != before.StartedAt {
			t.Errorf("a start that kept %s changed its record: %+v, was %+v", name, record, before)
		}
	}

	// A start that leaves the backends alone records no service of its own
	// for them, and they are in the containers they were.
	if _, stderr, code := s.run(t, "start", "--no-observe"); code != 0 {
		t.Fatalf("start --no-observe: exit %d\nstderr:\n%s", code, stderr)
	}
	for _, service := range statusServices(t, s) {
		if service.State == "running" && service.Container == nil {
			t.Errorf("after start --no-observe, %s runs, and no container is said", service.Role)
		}
	}
}

// A service started again in a container that never answers is not said to run
// in the one before it: its record is of a container that is gone.
func TestTheStatusForgetsAContainerAStartReplaced(t *testing.T) {
	for _, c := range []struct {
		role      api.ServiceRole
		port      string
		container string
		start     []string
	}{
		{"dispatcher", "24105", "example.github.io-test-kb-dispatcher", []string{"--service", "dispatcher"}},
		// The graph before it has the stack's record read, and written again.
		{"smelter", "24101", "example.github.io-test-kb-smelter", []string{"--group", "index"}},
		{"metrics", "9090", "prometheus", []string{"--service", "metrics"}},
		{"vectors", "6330", "qdrant", []string{"--service", "vectors"}},
		{"inference", "11434", "ollama", []string{"--service", "inference"}},
	} {
		t.Run(string(c.role), func(t *testing.T) {
			s := newScenario(t, "container")
			if _, stderr, code := s.run(t, "start"); code != 0 {
				t.Fatalf("start: exit %d\nstderr:\n%s", code, stderr)
			}
			// The new container is there, and has stopped before it answers.
			s.extraEnv = append(s.extraEnv, "FAKERT_STATE_"+c.container+"=exited", "FAKERT_SKIP_SERVE="+c.port)
			if stdout, _, code := s.run(t, append([]string{"start"}, c.start...)...); code == 0 {
				t.Fatalf("a %s that never answers was started:\n%s", c.role, stdout)
			}
			seen := false
			for _, service := range statusServices(t, s) {
				if service.Role != c.role {
					continue
				}
				seen = true
				if service.State != "stopped" || service.Container != nil {
					t.Errorf("%s is %s in %+v, want it stopped in no container it names", c.role, service.State, service.Container)
				}
			}
			if !seen {
				t.Errorf("the status says nothing of %s", c.role)
			}
			// An ID left behind would name a container that is gone: under
			// docker and podman nothing would then be found of the new one.
			records, name := readSharedRecords(t, s), "xynolog-"+c.container
			if shared := records.Shared[name]; shared != nil && shared.ID != "" {
				t.Errorf("the record of %s still names %s", name, shared.ID)
			}
			for role, own := range records.Stacks[localKey].Services {
				if own.Container == name && own.Provided == "launcher" && own.ID != "" {
					t.Errorf("the record of %s still names %s", role, own.ID)
				}
			}
		})
	}
}

// A service that came up after its start gave up on it is kept by the next one,
// which finds it running the image it would run.
func TestAStartKeepsAServiceThatCameUpLate(t *testing.T) {
	s := newScenario(t, "container")
	if _, stderr, code := s.run(t, "start"); code != 0 {
		t.Fatalf("start: exit %d\nstderr:\n%s", code, stderr)
	}
	usual, image := s.extraEnv, readSharedRecords(t, s).Shared["xynolog-prometheus"].Image
	s.extraEnv = append(slices.Clone(usual), "FAKERT_STATE_prometheus=exited", "FAKERT_SKIP_SERVE=9090")
	if stdout, _, code := s.run(t, "start", "--service", "metrics"); code == 0 {
		t.Fatalf("a Prometheus that never answers was started:\n%s", stdout)
	}
	s.extraEnv = append(slices.Clone(usual), "FAKERT_STATE_prometheus=running", "FAKERT_IMAGE_prometheus="+image)
	stdout, stderr, code := s.run(t, "start")
	if code != 0 {
		t.Fatalf("the next start: exit %d\nstderr:\n%s", code, stderr)
	}
	mustContain(t, "the next start", stdout, "metrics — Prometheus already running")
}

// A start that ran nothing has nothing to forget: another program holds the
// port, so the service is in the container it was, under the runtime it was.
func TestTheStatusKeepsAContainerAStartDidNotReplace(t *testing.T) {
	s := newScenario(t, "container", "docker")
	if _, stderr, code := s.run(t, "start", "--runtime", "docker"); code != 0 {
		t.Fatalf("start: exit %d\nstderr:\n%s", code, stderr)
	}
	before := *readSharedRecords(t, s).Shared["xynolog-prometheus"]
	s.extraEnv = append(s.extraEnv, "FAKERT_LSOF_9090=12345", "FAKERT_PS_12345=prometheus")
	if stdout, _, code := s.run(t, "start", "--service", "metrics", "--runtime", "container"); code == 0 {
		t.Fatalf("a Prometheus was started on a port another program holds:\n%s", stdout)
	}
	after := *readSharedRecords(t, s).Shared["xynolog-prometheus"]
	if before.Memory == "" || after.ID != before.ID || after.Image != before.Image || after.Memory != before.Memory ||
		after.StartedAt != before.StartedAt || after.Runtime != before.Runtime {
		t.Errorf("the record is %+v, was %+v", after, before)
	}
}

// imageOf: the image name's record says it was run from, which its run line has.
func imageOf(t *testing.T, s *scenario, name string, ran startedContainer) string {
	t.Helper()
	records := readSharedRecords(t, s)
	image := ""
	if shared := records.Shared[name]; shared != nil {
		image = shared.Image
	}
	for _, stack := range records.Stacks {
		for _, service := range stack.Services {
			if service.Container == name && service.Image != "" {
				image = service.Image
			}
		}
	}
	if image == "" || !slices.Contains(strings.Fields(ran.line), image) {
		t.Fatalf("%s is recorded with the image %q; it was run by: %s", name, image, ran.line)
	}
	return image
}

// recordMemory has the shared record of each container hold the memory given,
// or none for "".
func recordMemory(t *testing.T, s *scenario, memories map[string]string) {
	t.Helper()
	editSharedRecords(t, s, func(shared map[string]any) {
		for name, memory := range memories {
			shared[name].(map[string]any)["memory"] = memory
		}
	})
}

// editSharedRecords has edit change the shared containers' records in
// stack.json, by container name.
func editSharedRecords(t *testing.T, s *scenario, edit func(shared map[string]any)) {
	t.Helper()
	path := statePathFor(s.home)
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(text, &state); err != nil {
		t.Fatal(err)
	}
	// A machine that runs no shared container has no member for them.
	shared, ok := state["shared"].(map[string]any)
	if !ok {
		shared = map[string]any{}
		state["shared"] = shared
	}
	edit(shared)
	if text, err = json.Marshal(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, text, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The status names the page of each service a person opens one of, on the
// port that service is asked at.
func TestTheStatusNamesThePagesAPersonOpens(t *testing.T) {
	s := newScenario(t, "container")
	if _, stderr, code := s.run(t, "start"); code != 0 {
		t.Fatalf("start: exit %d\nstderr:\n%s", code, stderr)
	}
	pages := map[api.ServiceRole]string{}
	for _, service := range statusServices(t, s) {
		if service.Page != nil {
			pages[service.Role] = *service.Page
		}
	}
	want := map[api.ServiceRole]string{
		"graph":     "http://localhost:7474/browser/",
		"vectors":   "http://192.168.64.1:6330/dashboard",
		"traces":    "http://localhost:16686/",
		"metrics":   "http://localhost:9090/",
		"collector": "http://192.168.64.1:24110/metrics",
	}
	if !maps.Equal(pages, want) {
		t.Errorf("the pages are %v, want %v", pages, want)
	}
}
