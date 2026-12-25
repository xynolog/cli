package launcher

// workerstate.go — what the launcher keeps of this machine's workers
// (workerdefs.go says which there are): the knowledge bases each serves, the
// port each is published on, where somebody switched one on or off, and the
// key each was last registered with. It is shared, beside the workers' keys.
//
// A local knowledge base is put on a worker's list by its own start, as that
// start places it, and one somebody else runs by `xynolog worker kb add`.
// Nothing here is secret: a worker proves itself with its key (workerkey.go),
// and an engine names the variable holding its provider's key.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/xynolog/sdk/go/api"
)

// workerStateFile: where it is kept, under sharedStateDir.
const workerStateFile = "workers.json"

type workerState struct {
	// Workers: each worker that serves a knowledge base, by name.
	Workers map[string]servingWorker `json:"workers"`
	// KnowledgeBases: each local knowledge base that has had one, by domain.
	KnowledgeBases map[string]workedKB `json:"knowledgeBases"`
}

// servingWorker: the knowledge bases on one worker's list, each kind in the
// order of its domains, and the port its health is published on.
type servingWorker struct {
	Port      int        `json:"port"`
	Local     []servedKB `json:"local"`
	Elsewhere []servedKB `json:"elsewhere"`
}

// servedKB: a knowledge base as a worker reaches it: its entry in the worker's
// document. Engines are those its own document gives the worker; a worker of
// this machine's has none here, since its document gives them, the same at
// every knowledge base. TestAKeptKnowledgeBaseIsAWorkersEntryButItsEngines
// holds the rest to the entry.
type servedKB struct {
	Domain     string                                `json:"domain"`
	GatewayUrl string                                `json:"gatewayUrl"`
	Identity   api.WorkerKnowledgeBaseConfigIdentity `json:"identity"`
	Engines    []api.WorkerEngineConfig              `json:"engines,omitempty"`
}

// workedKB: what was said of the workers at one local knowledge base.
type workedKB struct {
	// On: each worker somebody switched on or off there, or its first start
	// switched on. One that is not here is where onUnasked says.
	On map[string]bool `json:"on"`
	// Keys: the thumbprint of the key each worker's account there was last
	// given by this machine, by which it knows the account for its own.
	Keys map[string]string `json:"keys"`
}

// errNowhereToKeepTheWorkers: there is no home, so nothing can be kept.
var errNowhereToKeepTheWorkers = errors.New("no home directory resolvable, so there is nowhere to keep which knowledge bases the workers serve")

// workerStatePath: where it is kept; "" when homeless.
func workerStatePath() string {
	d := sharedStateDir()
	if d == "" {
		return ""
	}
	return filepath.Join(d, workerStateFile)
}

// loadWorkerState: what is kept; nothing before anything was, and without a
// home, where nothing can have been. A file that cannot be read, or holds
// anything else, is refused by name.
func loadWorkerState() (workerState, error) {
	var state workerState
	p := workerStatePath()
	if p == "" {
		return state, nil
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&state); err != nil {
		return workerState{}, fmt.Errorf("%s does not hold which knowledge bases the workers serve: %v", p, err)
	}
	return state, nil
}

// keptWorkers: loadWorkerState for a command, which says why it cannot be read.
func keptWorkers(u *UI) (workerState, bool) {
	state, err := loadWorkerState()
	if err != nil {
		u.Refuse(api.ControlErrorCodeUnreadableState, "%v", err)
	}
	return state, err == nil
}

// changeWorkerState makes change of what is kept, and answers what is kept
// then. It holds the file's lock from the reading to the writing, so a change
// another command makes meanwhile is not lost. A change that fails keeps
// nothing.
func changeWorkerState(change func(*workerState) error) (workerState, error) {
	p := workerStatePath()
	if p == "" {
		return workerState{}, errNowhereToKeepTheWorkers
	}
	var state workerState
	var err error
	if lockErr := exclusively(p, func() {
		if state, err = loadWorkerState(); err != nil {
			return
		}
		if err = change(&state); err != nil {
			return
		}
		var b []byte
		if b, err = json.MarshalIndent(state, "", "  "); err == nil {
			err = writeOwnerOnly(p, append(b, '\n'))
		}
	}); lockErr != nil {
		return workerState{}, lockErr
	}
	return state, err
}

// said: whether the worker name was switched on at the knowledge base at
// domain, and whether anything was said of it there.
func (s *workerState) said(domain, name string) (on, said bool) {
	on, said = s.KnowledgeBases[domain].On[name]
	return on, said
}

// turn switches the worker name on or off at the knowledge base at domain.
func (s *workerState) turn(domain, name string, on bool) {
	kb := s.worked(domain)
	kb.On[name] = on
}

// registered: this machine gave the worker name's account at the knowledge
// base at domain the key of thumbprint.
func (s *workerState) registered(domain, name, thumbprint string) {
	kb := s.worked(domain)
	kb.Keys[name] = thumbprint
}

// worked: what is kept of the knowledge base at domain, made when nothing is.
func (s *workerState) worked(domain string) workedKB {
	if s.KnowledgeBases == nil {
		s.KnowledgeBases = map[string]workedKB{}
	}
	kb, kept := s.KnowledgeBases[domain]
	if !kept {
		kb = workedKB{On: map[string]bool{}, Keys: map[string]string{}}
		s.KnowledgeBases[domain] = kb
	}
	return kb
}

// serve puts the local knowledge base kb on the worker name's list, in place
// of what its domain had.
func (s *workerState) serve(name string, kb servedKB) {
	w := s.serving(name)
	w.Local, _ = withKB(w.Local, kb)
	s.Workers[name] = w
}

// add puts kb, which somebody else runs, on the worker name's list, and says
// whether it took the place of one of its domain.
func (s *workerState) add(name string, kb servedKB) (replaced bool) {
	w := s.serving(name)
	w.Elsewhere, replaced = withKB(w.Elsewhere, kb)
	s.Workers[name] = w
	return replaced
}

// drop takes the knowledge base at domain, which somebody else runs, off the
// worker name's list, and says whether it was on it.
func (s *workerState) drop(name, domain string) bool {
	w := s.Workers[name]
	kept := withoutKB(w.Elsewhere, domain)
	dropped := len(kept) < len(w.Elsewhere)
	w.Elsewhere = kept
	s.keep(name, w)
	return dropped
}

// take takes the local knowledge base at domain off the worker name's list.
func (s *workerState) take(name, domain string) {
	w := s.Workers[name]
	w.Local = withoutKB(w.Local, domain)
	s.keep(name, w)
}

// leave takes the local knowledge base at domain off every worker's list.
func (s *workerState) leave(domain string) {
	for name := range maps.Clone(s.Workers) {
		s.take(name, domain)
	}
}

// undefined: this machine's document says nothing of the worker name, so of
// its list only what a knowledge base's own documents give engines is left.
func (s *workerState) undefined(name string) {
	w := s.Workers[name]
	w.Local = slices.DeleteFunc(slices.Clone(w.Local), func(kb servedKB) bool { return len(kb.Engines) == 0 })
	w.Elsewhere = nil
	s.keep(name, w)
}

// serves: whether the worker name has the local knowledge base at domain on its
// list.
func (s workerState) serves(name, domain string) bool {
	return slices.ContainsFunc(s.Workers[name].Local, func(kb servedKB) bool { return kb.Domain == domain })
}

// remove: this machine has no worker name any more: it serves nothing and is
// on nowhere. Which key its accounts were given stays, by which each is known
// for this machine's, and locked, at its knowledge base's next start.
func (s *workerState) remove(name string) {
	delete(s.Workers, name)
	for _, kb := range s.KnowledgeBases {
		delete(kb.On, name)
	}
}

// clone: the lists of s, to change and compare. What was said of each worker
// is shared with s.
func (s workerState) clone() workerState {
	s.Workers = maps.Clone(s.Workers)
	return s
}

// displace takes off every worker's list each local knowledge base but
// domain's whose gateway is on gatewayPort, and says which: one port holds one
// gateway, and a start placing its own there holds it. A worker refuses for
// good a knowledge base that answers as another.
func (s *workerState) displace(domain string, gatewayPort int) []string {
	var displaced []string
	for _, w := range s.Workers {
		for _, kb := range w.Local {
			_, port := parseHostPort(kb.GatewayUrl)
			if kb.Domain != domain && port == gatewayPort && !slices.Contains(displaced, kb.Domain) {
				displaced = append(displaced, kb.Domain)
			}
		}
	}
	slices.Sort(displaced)
	for _, other := range displaced {
		s.leave(other)
	}
	return displaced
}

// canBeHere: the workers that can run with nothing recorded of them: `local`,
// which every knowledge base has, and each that serves one.
func (s workerState) canBeHere() []string {
	names := map[string]bool{localWorker: true}
	for name := range s.Workers {
		names[name] = true
	}
	return workersInOrder(names)
}

// port: where the worker name is published. `local` is where the catalog
// places the worker; each other keeps the port it was given.
func (s *workerState) port(name string) int {
	if name == localWorker {
		return xynologDescriptor("worker").ports[0].port
	}
	return s.Workers[name].Port
}

// serving: the worker name as it is kept, or as one that serves nothing yet,
// on a port of its own.
func (s *workerState) serving(name string) servingWorker {
	if w, kept := s.Workers[name]; kept {
		return w
	}
	if s.Workers == nil {
		s.Workers = map[string]servingWorker{}
	}
	if name == localWorker {
		return servingWorker{Port: s.port(name)}
	}
	taken := map[int]bool{}
	for w := range maps.Values(s.Workers) {
		taken[w.Port] = true
	}
	for i := 0; ; i++ {
		if port := workerPort(i); !taken[port] {
			return servingWorker{Port: port}
		}
	}
}

// workerPort: the ports the workers but `local` are given, in order: 24106 to
// 24109, 24116 to 24119, and on. Within each ten a knowledge base's block
// places its services on the numbers ending 1 to 5 (portStride), and the
// shared containers are on those ending 0.
func workerPort(i int) int {
	const first, each = 24106, 4
	return first + portStride*(i/each) + i%each
}

// keep keeps w as the worker name, unless it serves nothing.
func (s *workerState) keep(name string, w servingWorker) {
	if len(w.Local) == 0 && len(w.Elsewhere) == 0 {
		delete(s.Workers, name)
		return
	}
	s.Workers[name] = w
}

func withoutKB(list []servedKB, domain string) []servedKB {
	return slices.DeleteFunc(slices.Clone(list), func(kb servedKB) bool { return kb.Domain == domain })
}

func withKB(list []servedKB, kb servedKB) (with []servedKB, replaced bool) {
	with = append(withoutKB(list, kb.Domain), kb)
	slices.SortFunc(with, func(a, b servedKB) int { return cmp.Compare(a.Domain, b.Domain) })
	return with, len(with) == len(list)
}
