package launcher

// workerdefs.go — which workers there are. A worker is a name, how each of its
// providers is reached, and the engine it does each job with. Two kinds of
// document state one:
//
//   - a knowledge base's Inference documents: the one its stack starts on is
//     its `local`, and each other that gives a job an engine is a worker called
//     by the document's name;
//   - this machine's worker document (spec.workers), whose workers do the same
//     jobs with the same models at every knowledge base.
//
// A name is one worker's. Where each is switched on is kept in workerstate.go.

import (
	"fmt"
	"regexp"

	"github.com/xynolog/cli/internal/launcher/stack"
	"github.com/xynolog/sdk/go/api"
)

// localWorker: what a knowledge base's worker for the set its stack starts on
// is called, at every knowledge base.
const localWorker = "local"

// engineSource: a document that states engines and how each provider they name
// is reached.
type engineSource struct {
	document  string // where it is, for a refusal that names it
	at        string // where in it the providers are
	providers map[api.InferenceProvider]api.Provider
}

// workerDefinition: a worker, as the document that defines it states it.
type workerDefinition struct {
	name string
	engineSource
	jobs []jobEngine
	// byMachine: this machine's document defines it, not the knowledge base's.
	byMachine bool
	// err: why its document cannot be read. It is refused where the worker is
	// asked for, so a set nobody switched on stops no start.
	err error
}

// inferenceSource: st's engines, and how their providers are reached.
func inferenceSource(st *stack.Stack) engineSource {
	return engineSource{document: st.Files.Inference, at: "spec.providers", providers: st.Inference.Spec.Providers}
}

// localDefinition: the knowledge base's own worker for the set its stack
// starts on, st's; none when that set gives no job an engine.
func localDefinition(st *stack.Stack) []workerDefinition {
	jobs := jobEngines(st.Inference.Spec.Engines.Jobs)
	if len(jobs) == 0 {
		return nil
	}
	return []workerDefinition{{name: localWorker, engineSource: inferenceSource(st), jobs: jobs}}
}

// definedWorkers: every worker the knowledge base at root, started on st's
// Inference document, can have — its own, `local` first and the others by
// name, then this machine's, in its document's order. It refuses a name two
// documents give, and a worker of this machine's that cannot do a job.
func definedWorkers(root string, st *stack.Stack, pool workerPoolDocument) ([]workerDefinition, error) {
	defs := localDefinition(st)
	started := st.Inference.Metadata.Name
	sets := map[string]string{started: st.Files.Inference}
	for _, name := range stack.InferenceNames(root) {
		if name == started || checkWorkerName(name) != nil {
			continue
		}
		file := stack.InferencePath(name)
		sets[name] = file
		doc, err := stack.LoadInference(root, name)
		jobs := jobEngines(doc.Spec.Engines.Jobs)
		if err == nil && len(jobs) == 0 {
			continue
		}
		defs = append(defs, workerDefinition{name: name, engineSource: engineSource{document: file, at: "spec.providers", providers: doc.Spec.Providers}, jobs: jobs, err: err})
	}
	machine, err := machineWorkers(pool)
	if err != nil {
		return nil, err
	}
	for _, w := range machine {
		if set, taken := sets[w.name]; taken {
			return nil, planErr(pool.path, "spec.workers", "names a worker %q, and so does the knowledge base, by its %s: give this machine's another name", w.name, set)
		}
	}
	return append(defs, machine...), nil
}

// machineWorkers: the workers this machine's document provides, each with a
// name of its own and an engine it can reach.
func machineWorkers(pool workerPoolDocument) ([]workerDefinition, error) {
	if pool.spec.Workers == nil {
		return nil, nil
	}
	var defs []workerDefinition
	named := map[string]bool{}
	for _, w := range *pool.spec.Workers {
		d := workerDefinition{name: string(w.Name), engineSource: engineSource{document: pool.path, at: "spec.workers." + string(w.Name) + ".providers", providers: w.Providers}, jobs: jobEngines(w.Jobs), byMachine: true}
		if named[d.name] {
			return nil, planErr(pool.path, "spec.workers", "names the worker %q twice", d.name)
		}
		named[d.name] = true
		if len(d.jobs) == 0 {
			return nil, planErr(pool.path, "spec.workers", "gives the worker %q no job: give one an engine in its jobs", d.name)
		}
		for _, j := range d.jobs {
			if _, stated := d.providers[j.engine.Provider]; !stated {
				return nil, planErr(pool.path, "spec.workers", "has the worker %q do %s with %q, and its providers say nothing of it", d.name, j.job.name, j.engine.Provider)
			}
		}
		defs = append(defs, d)
	}
	return defs, nil
}

// workerName: what a worker may be called, so the client id and the container
// it makes are plain wherever they are shown. It is Protocol's WorkerName
// (TestAWorkersNameIsProtocols).
var workerName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// checkWorkerName: whether name may be a worker's that a document or a person
// names. `local` is each knowledge base's own.
func checkWorkerName(name string) error {
	if name == localWorker {
		return fmt.Errorf("%q is what every knowledge base's own worker is called; give another a name of its own", name)
	}
	if !workerName.MatchString(name) {
		return fmt.Errorf("%q is no worker's name: one to forty lowercase letters, digits and inner hyphens", name)
	}
	return nil
}

// onUnasked: whether the worker is on at the knowledge base of st while nobody
// has said. startedBefore: whether that knowledge base has. A worker is access
// to a record, so one that comes later is off until somebody gives it; at a
// first start this machine's are on where the knowledge base's own document
// names every provider they use, and so has its content go there already.
func (d workerDefinition) onUnasked(st *stack.Stack, startedBefore bool) bool {
	if !d.byMachine {
		return d.name == localWorker
	}
	if startedBefore {
		return false
	}
	for _, j := range d.jobs {
		if _, named := st.Inference.Spec.Providers[j.engine.Provider]; !named {
			return false
		}
	}
	return true
}
