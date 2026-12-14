package main_test

// The container runtimes: whether each answers (runtimes.status), starting one
// (runtime.start, xynolog runtime start), what a request does under one that
// does not answer, and what status says of what runs under it. The fake
// runtime's markers script them (internal/launcher/fakert/main.go).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xynolog/cli/internal/launcher/harness"
	"github.com/xynolog/sdk/go/api"
)

// mark leaves the fake runtime's marker file name, holding text.
func mark(t *testing.T, s *scenario, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.fakertDir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// secretFromOp: the scenario's ANTHROPIC_API_KEY read from 1Password, and the
// argv log emptied of the read that verified it.
func secretFromOp(t *testing.T, s *scenario) {
	t.Helper()
	if _, stderr, code := s.run(t, "settings", "secret", "set", "ANTHROPIC_API_KEY", "op://OSS/Anthropic/credential"); code != 0 {
		t.Fatalf("secret set: exit %d\n%s", code, stderr)
	}
	if err := os.Truncate(s.log, 0); err != nil {
		t.Fatal(err)
	}
}

// A start under a runtime that is not running asks the person for nothing:
// it is refused before a secret is read, naming how to start the runtime.
func TestAStartUnderARuntimeThatIsNotRunningReadsNoSecret(t *testing.T) {
	for _, args := range [][]string{
		{"start", "--config", "anthropic"},
		{"start", "--service", "worker", "--config", "anthropic"},
		{"start", "--group", "index", "--config", "anthropic"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			s := newScenario(t, "container", "op")
			secretFromOp(t, s)
			mark(t, s, "refuses-container", "")
			stdout, stderr, code := s.run(t, args...)
			if code == 0 {
				t.Fatalf("a start under a runtime that is not running must be refused\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
			}
			mustContain(t, "the refusal", stdout+stderr, "Apple container's API server is not running. Start it: container system start")
			argv := s.argv(t)
			mustNotContain(t, "the start's commands", argv, "op read", "container run")
		})
	}
}

// The issuer a clean of a realm runs is not run under a runtime that is not
// running: the clean asks it whether it runs, and nothing more.
func TestACleanOfARealmUnderARuntimeThatIsNotRunningRunsNothing(t *testing.T) {
	s := newScenario(t, "container")
	if _, stderr, code := s.run(t, "start"); code != 0 {
		t.Fatalf("start: exit %d\nstderr:\n%s", code, stderr)
	}
	if _, stderr, code := s.run(t, "stop"); code != 0 {
		t.Fatalf("stop: exit %d\nstderr:\n%s", code, stderr)
	}
	before := s.argv(t)
	mark(t, s, "refuses-container", "")
	stdout, stderr, code := s.run(t, "clean", "--store", "identity-store")
	if code == 0 {
		t.Fatalf("a clean that must run the issuer under a runtime that is not running must be refused\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	mustContain(t, "the refusal", stdout+stderr, "Apple container's API server is not running")
	mustNotContain(t, "the clean's commands", strings.TrimPrefix(s.argv(t), before), "container run")
}

// An image built on this machine is never pulled, so a start without it is
// refused before a secret is read, naming what builds it.
func TestAStartWithoutAnImageBuiltHereReadsNoSecret(t *testing.T) {
	s := newScenario(t, "container", "op")
	localImages(t, s)
	secretFromOp(t, s)
	mark(t, s, "images-missing", "ghcr.io/xynolog/xynolog-gateway:local\nghcr.io/xynolog/xynolog-browser:local\n")
	stdout, stderr, code := s.run(t, "start", "--config", "anthropic")
	if code == 0 {
		t.Fatalf("a start without its images must be refused\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	mustContain(t, "the refusal", stdout+stderr,
		"ghcr.io/xynolog/xynolog-gateway:local, ghcr.io/xynolog/xynolog-browser:local",
		"make build builds every image, or make gateway, make browser")
	mustNotContain(t, "the start's commands", s.argv(t), "op read", "container run")
}

// service.run of an image built here that is not here is refused before
// anything runs.
func TestControlRunRefusesAnImageBuiltHereThatIsNotHere(t *testing.T) {
	s := newScenario(t, "container")
	localImages(t, s)
	mark(t, s, "images-missing", "ghcr.io/xynolog/xynolog-smelter:local\n")
	c := startControl(t, s)
	id := c.send("service.run", runParams(s, "smelter-1"))
	read := c.readUntil("service.run's answer", answerTo(id))
	if got := refusedWith(t, read[len(read)-1]); got != "control.image-missing" {
		t.Fatalf("service.run answered with %q, want control.image-missing; read:\n%s", got, describe(read))
	}
	mustNotContain(t, "the run's commands", s.argv(t), "container run")
}

// runtimes.status answers each runtime the launcher drives, in its order, within
// the bound on one that does not answer, and says nothing as it asks.
func TestRuntimesStatusAnswersWithinItsBound(t *testing.T) {
	s := newScenario(t, "container", "docker")
	mark(t, s, "hangs-docker", "")
	c := startControl(t, s)
	began := time.Now()
	result, progress := c.call("runtimes.status", map[string]any{})
	if took := time.Since(began); took > 12*time.Second {
		t.Errorf("runtimes.status answered after %s: a runtime that hangs held it past its bound", took)
	}
	var got api.RuntimesStatusResult
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	want := []api.RuntimeState{
		{Name: api.RuntimeContainer, Found: true, Verdict: api.RuntimeVerdictAnswers},
		{Name: api.RuntimePodman, Found: false, Verdict: api.RuntimeVerdictNoVerdict},
		{Name: api.RuntimeDocker, Found: true, Verdict: api.RuntimeVerdictNoVerdict},
	}
	if !slices.Equal(got.Runtimes, want) {
		t.Errorf("runtimes = %v, want %v", got.Runtimes, want)
	}
	if got.Preference != nil || got.Chosen == nil || *got.Chosen != api.RuntimeContainer {
		t.Errorf("runtimes.status answered %s; want no preference saved, and container chosen", result)
	}
	if len(progress) != 0 {
		t.Errorf("runtimes.status sent progress: %v", progress)
	}
}

// What runs under a runtime that does not answer is unknown, and nothing under
// it is inspected, so status answers within the bound on asking it.
func TestStatusSaysUnknownUnderARuntimeThatDoesNotAnswer(t *testing.T) {
	s := newScenario(t, "container")
	if _, stderr, code := s.run(t, "start"); code != 0 {
		t.Fatalf("start: exit %d\nstderr:\n%s", code, stderr)
	}
	mark(t, s, "hangs-container", "")
	c := startControl(t, s)
	began := time.Now()
	result, _ := c.call("status.snapshot", map[string]any{})
	if took := time.Since(began); took > 30*time.Second {
		t.Errorf("status.snapshot answered after %s: it inspected under a runtime that does not answer", took)
	}
	var got api.StatusSnapshotResult
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.KnowledgeBases) != 1 {
		t.Fatalf("knowledgeBases: %s", result)
	}
	kb := got.KnowledgeBases[0]
	if kb.StartsUnder == nil || *kb.StartsUnder != api.RuntimeContainer {
		t.Errorf("status.snapshot answered %s; want startsUnder container, its record's", result)
	}
	unknown := 0
	for _, svc := range append(kb.Services, got.Shared...) {
		if svc.RunsOn != nil && *svc.RunsOn == string(api.RuntimeContainer) {
			unknown++
			if svc.State != api.ServiceStatusStateUnknown {
				t.Errorf("%s runs under container, which does not answer, and reads %s", svc.Role, svc.State)
			}
		}
	}
	if unknown == 0 {
		t.Errorf("no service reads as running under container: %s", result)
	}

	stdout, stderr, _ := s.run(t, "status")
	mustContain(t, "status", stdout+stderr, "container did not answer within 10s", "its services read unknown")
}

// A runtime this machine has that would run nothing status reports is passed
// over: it neither turns a service it never ran unknown nor gets a warning.
func TestARuntimeThatWouldRunNothingLeavesStatusAlone(t *testing.T) {
	s := newScenario(t, "container", "docker")
	mark(t, s, "refuses-docker", "")
	c := startControl(t, s)
	result, _ := c.call("status.snapshot", map[string]any{})
	var got api.StatusSnapshotResult
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	for _, kb := range got.KnowledgeBases {
		for _, svc := range append(kb.Services, got.Shared...) {
			if svc.State == api.ServiceStatusStateUnknown {
				t.Errorf("%s reads unknown, and nothing would run it under docker", svc.Role)
			}
		}
	}
	stdout, stderr, _ := s.run(t, "status")
	mustNotContain(t, "status", stdout+stderr, "Docker daemon is not running")
}

// runtime.start starts a runtime that is not running, saying so as it goes,
// and waits for it to answer; one that answers already is left as it is.
func TestRuntimeStartStartsARuntime(t *testing.T) {
	s := newScenario(t, "container")
	mark(t, s, "refuses-container", "")
	c := startControl(t, s)
	result, progress := c.call("runtime.start", map[string]any{"runtime": "container"})
	if string(result) != `{"runtime":"container"}` {
		t.Errorf("runtime.start answered %s", result)
	}
	if len(progress) == 0 {
		t.Error("runtime.start said nothing as it started the runtime")
	}
	mustContain(t, "the start's commands", s.argv(t), "container system start --disable-kernel-install")
	before := s.argv(t)
	c.call("runtime.start", map[string]any{"runtime": "container"})
	mustNotContain(t, "a start of a runtime that answers", strings.TrimPrefix(s.argv(t), before), "system start")
}

func TestRuntimeStartCommandStartsPodman(t *testing.T) {
	s := newScenario(t, "podman")
	mark(t, s, "refuses-podman", "")
	stdout, stderr, code := s.run(t, "runtime", "start", "podman")
	if code != 0 {
		t.Fatalf("runtime start podman: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	mustContain(t, "the start's commands", s.argv(t), "podman machine start")
}

// Docker Desktop's docker is started as its app is: open opens the app it is
// found in.
func TestRuntimeStartOpensDockerDesktop(t *testing.T) {
	s := newScenario(t, "open")
	app := filepath.Join(asTheSystemNamesIt(t, t.TempDir()), "Docker.app")
	bin := filepath.Join(app, "Contents", "Resources", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// A hard link: the path the launcher resolves docker to is the app's.
	if err := os.Link(fakertBin, filepath.Join(bin, harness.Exe("docker"))); err != nil {
		t.Fatal(err)
	}
	s.shim += string(os.PathListSeparator) + bin
	mark(t, s, "refuses-docker", "")
	stdout, stderr, code := s.run(t, "runtime", "start", "docker")
	if code != 0 {
		t.Fatalf("runtime start docker: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	mustContain(t, "the start's commands", s.argv(t), "open "+filepath.ToSlash(app)+"\n")
	mustContain(t, "the start", stdout+stderr, "docker is running.")
}

// A docker that is not Docker Desktop's is its vendor's to start.
func TestRuntimeStartRefusesADockerThatIsNotDockerDesktops(t *testing.T) {
	s := newScenario(t, "docker")
	mark(t, s, "refuses-docker", "")
	stdout, stderr, code := s.run(t, "runtime", "start", "docker")
	if code == 0 {
		t.Fatalf("runtime start docker must be refused\nstdout:\n%s", stdout)
	}
	mustContain(t, "the refusal", stdout+stderr, "is not Docker Desktop's, so xynolog cannot start it")
	c := startControl(t, s)
	id := c.send("runtime.start", map[string]any{"runtime": "docker"})
	read := c.readUntil("runtime.start's answer", answerTo(id))
	if got := refusedWith(t, read[len(read)-1]); got != "control.runtime-not-startable" {
		t.Errorf("runtime.start answered with %q, want control.runtime-not-startable", got)
	}
}
