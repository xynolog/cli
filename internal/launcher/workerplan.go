package launcher

// workerplan.go — what a start does with the machine's workers: which are on
// at its knowledge base, whose lists change, and which it runs. All of it is
// decided before anything runs, so a start that cannot do it is refused with
// the machine as it was; flowWorkers then does it.

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/xynolog/cli/internal/launcher/stack"
	"github.com/xynolog/sdk/go/api"
)

// workerAsked: what a start was asked of one worker.
type workerAsked struct {
	// name: the one worker the start is of; "" for a start of every worker.
	name string
	// turn: what becomes of it at the knowledge base first: switched on, off,
	// or left as it is.
	turn workerTurn
}

type workerTurn int

const (
	turnNone workerTurn = iota
	turnOn
	turnOff
)

// workersPlan: a start's part in the machine's workers.
type workersPlan struct {
	domain string
	asked  workerAsked
	// on: each worker that is on at the knowledge base, its own `local` first.
	on []workerDefinition
	// turns: what this start says of a worker there, and keeps (keepTurns):
	// what it was asked, and the machine's workers a first start switches on.
	turns map[string]bool
	// idle: a set somebody switched on, and the stack starts on it: its jobs
	// are `local`'s, so the worker of its name has none there.
	idle string
	// machine: every worker this machine provides, which may serve another
	// knowledge base whatever this one says.
	machine []workerDefinition
	// registered: the key each worker's account there was last given here.
	registered map[string]string

	// gatewayPort: where this start places the gateway for containers. A start
	// of one worker moves no gateway, and has none (0).
	gatewayPort int
	// displaced: the local knowledge bases whose gateway's port it takes.
	displaced []string
	// runs: the workers it runs, or keeps running, `local` first, and needs
	// the port of each.
	runs  []string
	needs []portNeed
	// keyNames: for each of runs, the variables its document names, each with
	// who names it.
	keyNames map[string][]namedKey
}

// namedKey: a variable holding a provider's key, and who names it, for the
// refusal of one that is not set.
type namedKey struct {
	name string
	// by: the document, and the worker or knowledge base in it. remedy: how to
	// do without the key.
	by, remedy string
}

// workersAt: the workers of the knowledge base kb, started on st's Inference
// document, as its documents, this machine's and what was said of each there
// leave them. startedBefore: whether one of its starts passed its refusals.
func workersAt(kb kbRoot, st *stack.Stack, pool workerPoolDocument, startedBefore bool, asked workerAsked) (workersPlan, error) {
	state, err := loadWorkerState()
	if err != nil {
		return workersPlan{}, err
	}
	defs, err := definedWorkers(kb.dir, st, pool)
	if err != nil {
		return workersPlan{}, err
	}
	if asked.name != "" && !slices.ContainsFunc(defs, func(d workerDefinition) bool { return d.name == asked.name }) {
		var names []string
		for _, d := range defs {
			names = append(names, d.name)
		}
		return workersPlan{}, unknownWorker{name: asked.name, where: "this knowledge base", names: names}
	}
	w := workersPlan{domain: kb.ident.domain(), asked: asked, turns: map[string]bool{}}
	w.registered = state.KnowledgeBases[w.domain].Keys
	for _, d := range defs {
		if d.byMachine {
			w.machine = append(w.machine, d)
		}
		on := d.onAt(state, w.domain, st, startedBefore)
		if on && d.byMachine {
			w.turns[d.name] = true
		}
		if d.name == asked.name && asked.turn != turnNone {
			on = asked.turn == turnOn
			w.turns[d.name] = on
		}
		if !on {
			continue
		}
		if d.err != nil {
			return workersPlan{}, d.err
		}
		w.on = append(w.on, d)
	}
	if set := st.Inference.Metadata.Name; set != localWorker {
		if on, _ := state.said(w.domain, set); on {
			w.idle = set
		}
	}
	return w, nil
}

// place completes the plan where this start places its gateway: whose lists
// change, and which workers run. It refuses a knowledge base that a worker
// already serves as one somebody else runs.
func (w *workersPlan) place(gatewayPort int) error {
	if w.asked.name == "" {
		w.gatewayPort = gatewayPort
	}
	before, err := loadWorkerState()
	if err != nil {
		return err
	}
	for _, name := range workersInOrder(before.Workers) {
		if slices.ContainsFunc(before.Workers[name].Elsewhere, func(kb servedKB) bool { return kb.Domain == w.domain }) {
			return fmt.Errorf("the worker %s serves %s as a knowledge base somebody else runs, and it is the one this start runs: remove it (xynolog worker kb remove %s --worker %s)", name, w.domain, w.domain, name)
		}
	}
	// The addresses are the start's to know, and decide nothing here.
	entries := map[string]servedKB{}
	for _, d := range w.on {
		entries[d.name] = servedKB{Domain: w.domain}
	}
	after := before.clone()
	w.displaced = w.change(&after, entries)
	w.keyNames = map[string][]namedKey{}
	for _, name := range workersInOrder(after.Workers) {
		serving := after.Workers[name]
		_, on := entries[name]
		changed := !reflect.DeepEqual(serving, before.Workers[name])
		if w.asked.name == "" && (on || changed || len(serving.Elsewhere) > 0) || w.asked.name == name {
			w.runs = append(w.runs, name)
			w.needs = append(w.needs, workerPortNeed(name, serving.Port))
			w.keyNames[name] = w.keysNamed(name, serving)
		}
	}
	return nil
}

// change makes of state what this start leaves it: its knowledge base on the
// list of each worker that is on, as entries have it, and off every other's;
// off all of them, each local one whose gateway's port it takes, which it
// answers; and no worker of this machine's that its document says nothing of.
// A start of one worker changes that one's list alone.
func (w workersPlan) change(state *workerState, entries map[string]servedKB) (displaced []string) {
	if w.gatewayPort != 0 {
		displaced = state.displace(w.domain, w.gatewayPort)
	}
	for name := range maps.Clone(state.Workers) {
		if !w.concerns(name) {
			continue
		}
		if _, on := entries[name]; !on {
			state.take(name, w.domain)
		}
		if _, defined := w.byMachine(name); !defined {
			state.undefined(name)
		}
	}
	for _, d := range w.on {
		if w.concerns(d.name) {
			state.serve(d.name, entries[d.name])
		}
	}
	return displaced
}

// concerns: whether this start is of the worker name.
func (w workersPlan) concerns(name string) bool {
	return w.asked.name == "" || w.asked.name == name
}

// byMachine: the worker name as this machine's document defines it.
func (w workersPlan) byMachine(name string) (workerDefinition, bool) {
	i := slices.IndexFunc(w.machine, func(d workerDefinition) bool { return d.name == name })
	if i < 0 {
		return workerDefinition{}, false
	}
	return w.machine[i], true
}

// isOn: whether the worker name is on at the knowledge base.
func (w workersPlan) isOn(name string) bool {
	return slices.ContainsFunc(w.on, func(d workerDefinition) bool { return d.name == name })
}

// keysNamed: the variables the document of the worker name will name when it
// serves serving, each once.
func (w workersPlan) keysNamed(name string, serving servingWorker) []namedKey {
	var keys []namedKey
	add := func(variable, by, remedy string) {
		if variable != "" && !slices.ContainsFunc(keys, func(k namedKey) bool { return k.name == variable }) {
			keys = append(keys, namedKey{name: variable, by: by, remedy: remedy})
		}
	}
	defs := w.on
	if d, defined := w.byMachine(name); defined {
		defs = []workerDefinition{d}
	}
	for _, d := range defs {
		if d.name != name {
			continue
		}
		remedy := "Or switch the worker off here:  xynolog worker kb remove --worker " + name
		if !w.isOn(name) {
			remedy = "Or remove the worker:  xynolog worker remove " + name
		}
		for _, j := range d.jobs {
			if key := d.providers[j.engine.Provider].ApiKey; key != nil {
				add(key.FromEnv, fmt.Sprintf("the worker %s, by %s,", name, d.document), remedy)
			}
		}
	}
	for _, kb := range serving.Local {
		for _, e := range kb.Engines {
			if e.ApiKeyEnv != nil {
				add(*e.ApiKeyEnv, fmt.Sprintf("%s, which the worker %s serves too,", kb.Domain, name),
					fmt.Sprintf("Or switch the worker off there:  xynolog worker kb remove --worker %s --root <its folder>", name))
			}
		}
	}
	return keys
}

// secrets: the variables the documents of the workers this start runs name.
func (w workersPlan) secrets() []string {
	var names []string
	for _, worker := range w.runs {
		for _, k := range w.keyNames[worker] {
			if !contains(names, k.name) {
				names = append(names, k.name)
			}
		}
	}
	return names
}

// secretsOf: the variables the worker name is handed: the ones its own
// document names, and no other's.
func (w workersPlan) secretsOf(name string) []string {
	var names []string
	for _, k := range w.keyNames[name] {
		names = append(names, k.name)
	}
	return names
}

// namer: who among the workers this start runs names the variable, for the
// refusal of one that is not set.
func (w workersPlan) namer(variable string) (namedKey, bool) {
	for _, worker := range w.runs {
		for _, k := range w.keyNames[worker] {
			if k.name == variable {
				return k, true
			}
		}
	}
	return namedKey{}, false
}

// keepTurns keeps what this start says of a worker at its knowledge base, once
// nothing refuses the start and before anything runs: so a first start that
// then fails has still been the first.
func (w workersPlan) keepTurns() error {
	if len(w.turns) == 0 {
		return nil
	}
	_, err := changeWorkerState(func(s *workerState) error {
		for name, on := range w.turns {
			s.turn(w.domain, name, on)
		}
		return nil
	})
	return err
}

// runsNone: whether a start of workers has none to run here, and was not asked
// to switch one off.
func (w workersPlan) runsNone() bool {
	if w.asked.name != "" {
		return w.asked.turn != turnOff && !w.isOn(w.asked.name)
	}
	return len(w.on) == 0
}

// errNoWorker: the refusal of a start of workers that would run none.
func (w workersPlan) errNoWorker(st *stack.Stack) error {
	if w.asked.name != "" {
		return fmt.Errorf("the worker %s is off at this knowledge base: switch it on (xynolog worker kb add --worker %s)", w.asked.name, w.asked.name)
	}
	if len(jobEngines(st.Inference.Spec.Engines.Jobs)) == 0 {
		return errNoJobEngine(st.Files.Inference)
	}
	return fmt.Errorf("every worker is off at this knowledge base: switch one on (xynolog worker kb add --worker %s)", localWorker)
}

// unknownWorker: a name that is no worker's of where — a knowledge base, or
// this machine — whose workers are names.
type unknownWorker struct {
	name, where string
	names       []string
}

func (e unknownWorker) Error() string {
	if len(e.names) == 0 {
		return fmt.Sprintf("There is no worker %q: %s has none.", e.name, e.where)
	}
	return fmt.Sprintf("There is no worker %q: %s has %s.", e.name, e.where, joinNames(e.names))
}

// refuseWorkers says why a command cannot go on with the workers.
func refuseWorkers(u *UI, err error) {
	var unknown unknownWorker
	if errors.As(err, &unknown) {
		u.Refuse(api.ControlErrorCodeUnknownWorker, "%v", err)
		return
	}
	u.Fail("%v", err)
}

// workersInOrder: the workers of byName, `local` first and the others by name.
func workersInOrder[V any](byName map[string]V) []string {
	names := slices.Sorted(maps.Keys(byName))
	if i := slices.Index(names, localWorker); i > 0 {
		names = slices.Insert(slices.Delete(names, i, i+1), 0, localWorker)
	}
	return names
}
