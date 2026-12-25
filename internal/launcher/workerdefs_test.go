package launcher

// Which workers there are: the ones a knowledge base's Inference documents
// define, the ones this machine's worker document does, the names that cannot
// stand together, and where each is on when nobody has said.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
	"github.com/xynolog/cli/internal/launcher/stack"
	"github.com/xynolog/sdk/go/api"
)

// clonedKB: a copy of the fixture knowledge base, for a test to change its
// documents.
func clonedKB(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(fixtureRoot)); err != nil {
		t.Fatal(err)
	}
	return root
}

// writeInference puts an Inference document named name in the knowledge base
// at root: every provider it names, and spec.engines' text.
func writeInference(t *testing.T, root, name, providers, engines string) {
	t.Helper()
	text := "apiVersion: xynolog.org/v1alpha1\nkind: Inference\nmetadata:\n  name: " + name +
		"\nspec:\n  providers: " + providers + "\n  engines: " + engines + "\n"
	if err := os.WriteFile(filepath.Join(root, stack.InferencePath(name)), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// poolOf: the machine's worker document providing workers.
func poolOf(workers ...api.WorkerPoolSpecWorkersItem) workerPoolDocument {
	doc := workerPoolDocument{path: "stack/workers.yaml", spec: catalogWorkerPool().Spec}
	if len(workers) > 0 {
		doc.spec.Workers = &workers
	}
	return doc
}

// provided: a worker the machine provides, whose one engine does yield jobs.
func provided(name string, provider api.InferenceProvider, model string) api.WorkerPoolSpecWorkersItem {
	w := api.WorkerPoolSpecWorkersItem{Name: api.WorkerName(name), Providers: map[api.InferenceProvider]api.Provider{provider: {}}}
	w.Jobs.Yield = &api.Engine{Provider: provider, Model: model}
	return w
}

func workerNames(defs []workerDefinition) string {
	var names []string
	for _, d := range defs {
		names = append(names, d.name)
	}
	return strings.Join(names, " ")
}

func definitionNamed(t *testing.T, defs []workerDefinition, name string) workerDefinition {
	t.Helper()
	for _, d := range defs {
		if d.name == name {
			return d
		}
	}
	t.Fatalf("no worker is called %s: %s", name, workerNames(defs))
	return workerDefinition{}
}

func loadedKB(t *testing.T, root, inference string) *stack.Stack {
	t.Helper()
	st, err := stack.Load(root, inference)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// A knowledge base defines `local`, with the set its stack starts on, and a
// worker for each other set, called by its name. Which is which follows the
// start.
func TestAKnowledgeBaseDefinesAWorkerForEachSet(t *testing.T) {
	for _, c := range []struct{ started, defined, localModel, other, otherModel string }{
		{"anthropic", "local ollama-gemma", "claude-sonnet-4-5-20250929", "ollama-gemma", "gemma4:26b"},
		{"ollama-gemma", "local anthropic", "gemma4:26b", "anthropic", "claude-sonnet-4-5-20250929"},
	} {
		defs, err := definedWorkers(fixtureRoot, loadedKB(t, fixtureRoot, c.started), poolOf())
		if err != nil {
			t.Fatal(err)
		}
		if got := workerNames(defs); got != c.defined {
			t.Errorf("started on %s, the knowledge base defines %q, want %q", c.started, got, c.defined)
		}
		for name, model := range map[string]string{"local": c.localModel, c.other: c.otherModel} {
			d := definitionNamed(t, defs, name)
			if yield := d.jobs[len(d.jobs)-1]; yield.job.name != "yield" || yield.engine.Model != model {
				t.Errorf("started on %s, %s does %s with %s, want %s", c.started, name, yield.job.name, yield.engine.Model, model)
			}
			if d.byMachine {
				t.Errorf("%s is the knowledge base's, and is read as this machine's", name)
			}
		}
	}
}

// The names the launcher takes are the ones Protocol does.
func TestAWorkersNameIsProtocols(t *testing.T) {
	text, err := os.ReadFile(harness.ProtocolSpec(t, "stack", "WorkerName.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct{ Pattern string }
	if err := json.Unmarshal(text, &schema); err != nil {
		t.Fatal(err)
	}
	if got := workerName.String(); got != schema.Pattern {
		t.Errorf("the launcher takes a worker's name by %s, and Protocol by %s", got, schema.Pattern)
	}
}

// What a knowledge base's document states of its jobs' engines and what this
// machine's worker document does are one shape: the same jobs, at the same
// fields, so one reader (jobEngines) reads both.
func TestTheTwoShapesOfAJobsEngineAreOne(t *testing.T) {
	var shape func(slots reflect.Type) string
	shape = func(slots reflect.Type) string {
		var b strings.Builder
		for i := 0; i < slots.NumField(); i++ {
			b.WriteString(strconv.Itoa(i) + jsonName(slots.Field(i)))
			if slots.Field(i).Type != engineType {
				b.WriteString("{" + shape(slots.Field(i).Type.Elem()) + "}")
			}
		}
		return b.String()
	}
	kb, machine := shape(reflect.TypeOf(api.ArchivistEnginesJobs{})), shape(reflect.TypeOf(api.JobEngines{}))
	if kb != machine {
		t.Errorf("a knowledge base's jobs are %s, and this machine's %s", kb, machine)
	}
}

// A set that gives no job an engine is no worker, and neither is one whose
// name a worker cannot have.
func TestASetThatCannotBeAWorkerIsNone(t *testing.T) {
	root := clonedKB(t)
	engines := "{ actors: {}, jobs: { yield: { provider: ollama, model: m } } }"
	writeInference(t, root, "reads-only", "{ ollama: {} }", "{ actors: { matcher: { provider: ollama, model: m } }, jobs: {} }")
	writeInference(t, root, strings.Repeat("a", 41), "{ ollama: {} }", engines)
	writeInference(t, root, "local", "{ ollama: {} }", engines)
	writeInference(t, root, strings.Repeat("a", 40), "{ ollama: {} }", engines)
	defs, err := definedWorkers(root, loadedKB(t, root, "anthropic"), poolOf())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := workerNames(defs), "local "+strings.Repeat("a", 40)+" ollama-gemma"; got != want {
		t.Errorf("the knowledge base defines %q, want %q", got, want)
	}
}

// A set that cannot be read is said where its worker is asked for, and stops
// nothing else.
func TestASetThatCannotBeReadIsItsWorkersAlone(t *testing.T) {
	root := clonedKB(t)
	writeInference(t, root, "draft", "{ ollama: {} }", "{ jobs: 3 }")
	defs, err := definedWorkers(root, loadedKB(t, root, "anthropic"), poolOf())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range defs {
		if (d.err != nil) != (d.name == "draft") {
			t.Errorf("%s: %v", d.name, d.err)
		}
	}
	if d := definitionNamed(t, defs, "draft"); !strings.Contains(d.err.Error(), "draft.yaml") {
		t.Errorf("the refusal does not name its file: %v", d.err)
	}
}

// With no engine for any job in the set the stack starts on, there is no
// `local`.
func TestNoJobMeansNoLocalWorker(t *testing.T) {
	st := fixtureStack(t, "anthropic")
	st.Inference.Spec.Engines.Jobs = api.ArchivistEnginesJobs{}
	defs, err := definedWorkers(fixtureRoot, st, poolOf())
	if err != nil {
		t.Fatal(err)
	}
	if got := workerNames(defs); got != "ollama-gemma" {
		t.Errorf("a set with no job defines %q", got)
	}
}

// The machine's workers follow, in its document's order, and keep the models
// it states.
func TestThisMachineProvidesItsOwnWorkers(t *testing.T) {
	defs, err := definedWorkers(fixtureRoot, fixtureStack(t, "anthropic"), poolOf(provided("cloud", "openai", "gpt"), provided("big", "ollama", "gemma4:27b")))
	if err != nil {
		t.Fatal(err)
	}
	if got := workerNames(defs); got != "local ollama-gemma cloud big" {
		t.Errorf("the workers are %q", got)
	}
	if cloud := definitionNamed(t, defs, "cloud"); !cloud.byMachine || cloud.jobs[0].engine.Model != "gpt" {
		t.Errorf("cloud is read as %+v", cloud)
	}
}

// What cannot stand is refused by its document and its field, before anything
// runs.
func TestAWorkerThatCannotStandIsRefused(t *testing.T) {
	stranger := provided("cloud", "openai", "gpt")
	stranger.Providers = map[api.InferenceProvider]api.Provider{"ollama": {}}
	idle := provided("cloud", "openai", "gpt")
	idle.Jobs = api.JobEngines{}
	for name, c := range map[string]struct {
		pool workerPoolDocument
		says []string
	}{
		"twice in the machine's document":       {poolOf(provided("cloud", "openai", "a"), provided("cloud", "openai", "b")), []string{"stack/workers.yaml", "spec.workers", `"cloud"`, "twice"}},
		"the name of the knowledge base's set":  {poolOf(provided("ollama-gemma", "openai", "a")), []string{"stack/workers.yaml", `"ollama-gemma"`, stack.InferencePath("ollama-gemma")}},
		"the set the stack starts on":           {poolOf(provided("anthropic", "openai", "a")), []string{"stack/workers.yaml", `"anthropic"`, stack.InferencePath("anthropic")}},
		"an engine whose provider is not there": {poolOf(stranger), []string{"stack/workers.yaml", `"openai"`, "providers"}},
		"no engine for any job":                 {poolOf(idle), []string{"stack/workers.yaml", `"cloud"`, "no job"}},
	} {
		_, err := definedWorkers(fixtureRoot, fixtureStack(t, "anthropic"), c.pool)
		if err == nil {
			t.Errorf("%s is let through", name)
			continue
		}
		for _, says := range c.says {
			if !strings.Contains(err.Error(), says) {
				t.Errorf("%s: the refusal does not say %s: %v", name, says, err)
			}
		}
	}
}

// Where nobody has said: `local` is on; another set of the knowledge base's is
// off; and one this machine provides is on at a knowledge base's first start
// alone, when that knowledge base's own file names every provider it uses.
func TestWhereAWorkerIsOnUntilSomebodySays(t *testing.T) {
	st := fixtureStack(t, "anthropic")
	both := provided("both", "anthropic", "claude")
	both.Providers["openai"] = api.Provider{}
	both.Jobs.Mark = &api.JobEnginesMark{Tagging: &api.Engine{Provider: "openai", Model: "gpt"}}
	unused := provided("unused", "anthropic", "claude")
	unused.Providers["openai"] = api.Provider{} // stated, and no engine is its
	defs, err := definedWorkers(fixtureRoot, st, poolOf(provided("cloud", "anthropic", "claude"), provided("other", "openai", "gpt"), both, unused))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name             string
		first, afterward bool
	}{
		{"local", true, true}, {"ollama-gemma", false, false},
		{"cloud", true, false}, {"other", false, false}, {"both", false, false}, {"unused", true, false},
	} {
		d := definitionNamed(t, defs, c.name)
		if got := d.onUnasked(st, false); got != c.first {
			t.Errorf("at a first start %s is on: %v, want %v", c.name, got, c.first)
		}
		if got := d.onUnasked(st, true); got != c.afterward {
			t.Errorf("at a knowledge base that has started before %s is on: %v, want %v", c.name, got, c.afterward)
		}
	}
}
