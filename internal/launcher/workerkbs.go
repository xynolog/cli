package launcher

// workerkbs.go — every worker this machine can run and where each is on: what
// `xynolog worker list` prints and the control API answers. It is read from
// the documents of each knowledge base known here and this machine's, and from
// what is kept of the workers (workerstate.go); no issuer is asked.

import (
	"fmt"
	"maps"
	"reflect"
	"slices"

	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"

	"github.com/xynolog/cli/internal/launcher/stack"
)

// engines: the engine d does each job with, as a document's `jobs`.
func (d workerDefinition) engines() api.JobEngines {
	var jobs api.JobEngines
	slots := reflect.ValueOf(&jobs).Elem()
	for _, j := range d.jobs {
		j.job.slot(slots).Set(reflect.ValueOf(j.engine))
	}
	return jobs
}

// configToStart: the Inference document the knowledge base at root runs on, or
// would start on.
func configToStart(root string) string {
	if config := configForRealm(root); config != "" {
		return config
	}
	return defaultConfigName
}

// machineWorkerList: every worker this machine can run, `local` first and the
// others by name, each with the knowledge bases it serves or can. A knowledge
// base whose documents cannot be read is said, and has none here.
func machineWorkerList(u *UI) ([]api.MachineWorker, bool) {
	ss := LoadStackSet()
	if ss.refuseUnreadable(u) {
		return nil, false
	}
	pool, ok := readWorkerPoolDocument(u, true)
	if !ok {
		return nil, false
	}
	state, ok := keptWorkers(u)
	if !ok {
		return nil, false
	}
	machine, err := machineWorkers(pool)
	if err != nil {
		u.Fail("%v", err)
		return nil, false
	}
	workers := map[string]api.MachineWorker{}
	add := func(d workerDefinition, at ...api.WorkerKnowledgeBase) {
		w, listed := workers[d.name]
		if !listed {
			w = api.MachineWorker{Name: api.WorkerName(d.name), DefinedBy: api.MachineWorkerDefinedByKnowledgeBase, KnowledgeBases: []api.WorkerKnowledgeBase{}}
			if d.byMachine {
				w.DefinedBy = api.MachineWorkerDefinedByMachine
			}
		}
		w.KnowledgeBases = append(w.KnowledgeBases, at...)
		workers[d.name] = w
	}
	for _, d := range machine {
		add(d)
	}
	roots, warning := knownRoots(localStacks(ss))
	if warning != nil {
		u.Warn("%v", warning)
	}
	for _, r := range roots {
		if r.missing {
			u.Warn("%s is gone, so which workers it has cannot be read. If it is gone for good:  xynolog forget %s", r.path, r.path)
			continue
		}
		if r.identityErr != nil || r.did.IsZero() {
			continue // it cannot start, so no worker serves it
		}
		st, err := stack.Load(r.path, configToStart(r.path))
		var defs []workerDefinition
		if err == nil {
			defs, err = definedWorkers(r.path, st, pool)
		}
		if err != nil {
			u.Warn("Which workers %s has cannot be read: %v", r.path, err)
			continue
		}
		for _, d := range defs {
			if d.err != nil {
				u.Warn("What the worker %s does at %s cannot be read: %v", d.name, r.path, d.err)
			}
			root := r.path
			add(d, api.WorkerKnowledgeBase{Did: r.did, Root: &root, On: d.onAt(state, domainOf(r.did), st, startedBefore(root)), Jobs: d.engines()})
		}
	}
	for _, d := range machine {
		for _, kb := range state.Workers[d.name].Elsewhere {
			did, err := xynolog.KbDid(kb.Domain)
			if err != nil {
				u.Fail("%s: %v", workerStatePath(), err)
				return nil, false
			}
			add(d, api.WorkerKnowledgeBase{Did: did, On: true, Jobs: d.engines()})
		}
	}
	out := []api.MachineWorker{}
	for _, name := range workersInOrder(workers) {
		out = append(out, workers[name])
	}
	return out, true
}

// onAt: whether the worker is on at the knowledge base at domain, whose stack
// is st: what was said of it there (workerstate.go), else what onUnasked says.
func (d workerDefinition) onAt(state workerState, domain string, st *stack.Stack, startedBefore bool) bool {
	if on, said := state.said(domain, d.name); said {
		return on
	}
	return d.onUnasked(st, startedBefore)
}

// workerCalled: the worker called name among workers, or the refusal that says
// which there are.
func workerCalled(name string, workers []api.MachineWorker) (api.MachineWorker, error) {
	var names []string
	for _, w := range workers {
		if string(w.Name) == name {
			return w, nil
		}
		names = append(names, string(w.Name))
	}
	return api.MachineWorker{}, unknownWorker{name: name, where: "this machine", names: names}
}

// jobLines: what jobs has a worker do: each engine once, in the order of the
// jobs, with the jobs done with it.
func jobLines(jobs api.JobEngines) []string {
	type engine struct{ provider, model string }
	var order []engine
	with := map[engine][]string{}
	for _, j := range jobEngines(jobs) {
		e := engine{string(j.engine.Provider), j.engine.Model}
		if len(with[e]) == 0 {
			order = append(order, e)
		}
		with[e] = append(with[e], j.job.name)
	}
	var lines []string
	for _, e := range order {
		what := "every job"
		if len(with[e]) < len(engineJobs()) {
			what = joinNames(with[e])
		}
		lines = append(lines, fmt.Sprintf("%s with %s %s", what, e.provider, e.model))
	}
	return lines
}

// kbSets: the Inference documents of each knowledge base known here, by the
// name a worker of the set would have, each with one of them that has it.
func kbSets(ss *StackSet) map[string]string {
	sets := map[string]string{}
	roots, _ := knownRoots(localStacks(ss))
	for _, r := range roots {
		for _, name := range stack.InferenceNames(r.path) {
			if _, listed := sets[name]; !listed {
				sets[name] = r.path
			}
		}
	}
	return sets
}

// accountDomains: the knowledge bases at which this machine gave the worker
// name an account.
func (s workerState) accountDomains(name string) []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(s.KnowledgeBases)), func(domain string) bool {
		return s.KnowledgeBases[domain].Keys[name] == ""
	})
}
