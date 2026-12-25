package launcher

// workercmd.go — `xynolog worker`: this machine's workers. `list` says which
// there are and where each is on; `add` and `remove` change the ones this
// machine provides, in its worker document; `kb add` and `kb remove` switch one
// on or off for a knowledge base; `key` prints the public half of one's key,
// for an issuer the launcher does not run. The control API's workers.* methods
// are the same functions.

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"

	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"

	"github.com/xynolog/cli/internal/launcher/stack"
)

const workerUsage = `Usage: xynolog worker list
       xynolog worker add <name> --inference anthropic|ollama [--model <id>]
       xynolog worker remove <name>
       xynolog worker kb add --worker <name> [--root <path>]
       xynolog worker kb add <domain> --worker <name> --gateway <url> --client-id <id>
       xynolog worker kb remove --worker <name> [--root <path> | <domain>]
       xynolog worker key --worker <name> [--pem]

A worker does the jobs a knowledge base's people ask for, with the models it
has. Each has a name, a key and a container of its own, and an account of its
own at every knowledge base it serves.

  local          every knowledge base's own worker: it does the jobs of the set
                 the stack starts on, with that set's models
  <a set's name> a knowledge base's worker for another of its sets of models
                 (.xynolog/stack/inference/<name>.yaml), beside local
  <your name>    a worker this machine provides, with the same models at every
                 knowledge base: xynolog worker add

list
  Every worker this machine can run: the knowledge bases each serves or can,
  whether it is on there, and what it does each job with.

add
  Add a worker this machine provides, with a key of its own. It does every job
  with one model: --model's, else the one xynolog init would choose for the
  provider. Its models are in this machine's worker document, which is yours to
  edit: xynolog settings worker --path. A knowledge base that starts for the
  first time switches it on when its own documents name the same provider;
  everywhere else it is off until xynolog worker kb add.

remove
  Remove a worker this machine provides. It is stopped, its accounts at the
  knowledge bases here are locked, and its key is destroyed. What it did stays
  in each record under its name.

kb add
  Switch a worker on for a knowledge base here: the one you stand in, or
  --root's. Where its stack runs, the worker gets its account and starts work
  now; where it does not, at its next start.

  With a <domain>, have a worker this machine provides serve a knowledge base
  somebody else runs: where its gateway is, and the client its operator granted
  the worker's key on. The operator's ` + "`xynolog identity grant`" + ` prints this
  line. The gateway names the issuer to sign in at, and add asks it now: one
  that cannot be reached, or names no issuer, adds nothing. Adding a domain
  again replaces it. The worker serves it from the next xynolog start.

kb remove
  Switch a worker off for a knowledge base here. It stops work there, and its
  account there is locked: now where the stack runs, else before its next start
  lets anybody in. At an issuer somebody else runs, its account is theirs to
  lock. Switched on again, it is the same worker, and what it did there is still
  its own. With a <domain>, stop serving a knowledge base somebody else runs;
  the grant there stays until its operator revokes it.

key
  Print the public half of the key a worker signs its sign-ins with, made on
  first use. The private half is never printed. A knowledge base the launcher
  runs is given it by its start. For an issuer you run yourself, create a
  confidential client for the worker that authenticates with a signed JWT,
  enable its client-credentials grant, and register this key on it. For a
  knowledge base somebody else runs, send it to its operator, who grants it
  (` + "`xynolog identity grant`" + `).

  Printed as a JWK Set, which carries the key id each of the worker's
  assertions names (the key's RFC 7638 thumbprint). With --pem, the key as a PEM
  SubjectPublicKeyInfo, and the key id on stderr: an issuer given the PEM must
  be given the key id as well.
`

func Worker(args []string) int {
	u := NewUI(false)
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Print(workerUsage)
		if len(args) == 0 {
			return 1
		}
		return 0
	}
	switch args[0] {
	case "list":
		return workerList(u, args[1:])
	case "add":
		return workerAdd(u, args[1:])
	case "remove":
		return workerRemove(u, args[1:])
	case "kb":
		return workerKB(u, args[1:])
	case "key":
		return workerKeyVerb(u, args[1:])
	}
	u.Fail("Unknown worker subcommand: %s", args[0])
	fmt.Fprint(os.Stderr, workerUsage)
	return 1
}

func workerKB(u *UI, args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "add":
			return workerKBAdd(u, args[1:])
		case "remove":
			return workerKBRemove(u, args[1:])
		}
	}
	u.Fail("worker kb takes add or remove")
	fmt.Fprint(os.Stderr, workerUsage)
	return 1
}

func workerList(u *UI, args []string) int {
	for _, arg := range args {
		switch arg {
		case "--help", "-h":
			fmt.Print(workerUsage)
			return 0
		default:
			u.Fail("Unknown argument: %s", arg)
			return 1
		}
	}
	workers, ok := machineWorkerList(u)
	if !ok {
		return 1
	}
	state, ok := keptWorkers(u)
	if !ok {
		return 1
	}
	if len(workers) == 0 {
		fmt.Fprintln(os.Stderr, "This machine has no worker: no knowledge base here gives a job a model, and none was added (xynolog worker add).")
		return 0
	}
	for i, w := range workers {
		if i > 0 {
			fmt.Println()
		}
		whose := "each knowledge base's own models"
		if w.DefinedBy == api.MachineWorkerDefinedByMachine {
			whose = "this machine's models"
		}
		fmt.Printf("%s %s\n", u.Bold(string(w.Name)), u.Dim("("+whose+")"))
		if len(w.KnowledgeBases) == 0 {
			fmt.Printf("  %s\n", u.Dim("(no knowledge base here has started)"))
		}
		for _, kb := range w.KnowledgeBases {
			printWorkerKB(u, kb, state.Workers[string(w.Name)])
		}
	}
	return 0
}

// printWorkerKB: one knowledge base of a worker's: whether it is on there, what
// it does, and, where it serves it, how it reaches it and as whom.
func printWorkerKB(u *UI, kb api.WorkerKnowledgeBase, serving servingWorker) {
	mark, word := u.Dim("–"), "off"
	if kb.On {
		mark, word = u.Wrap(AnsiGreen, "✓"), "on"
	}
	fmt.Printf("  %s %-3s  %s\n", mark, word, kb.Did)
	field := func(label, value string) { fmt.Printf("           %-10s %s\n", label, value) }
	served := serving.Local
	if kb.Root != nil {
		field("clone", *kb.Root)
	} else {
		field("clone", u.Dim("somebody else runs it"))
		served = serving.Elsewhere
	}
	for _, line := range jobLines(kb.Jobs) {
		field("does", line)
	}
	at := slices.IndexFunc(served, func(s servedKB) bool { return s.Domain == domainOf(kb.Did) })
	if !kb.On || at < 0 {
		return
	}
	field("gateway", served[at].GatewayUrl)
	field("issuer", served[at].Identity.Issuer)
	field("client id", served[at].Identity.ClientId)
}

// addWorker adds the worker name to those this machine provides, doing every
// job with one model of the provider inference. The command and workers.add are
// this.
func addWorker(u *UI, name, inference, model string) (api.MachineWorker, bool) {
	var none api.MachineWorker
	if name == localWorker {
		u.Refuse(api.ControlErrorCodeWorkerNameTaken, "%v.", checkWorkerName(name))
		return none, false
	}
	if err := checkWorkerName(name); err != nil {
		u.Refuse(api.ControlErrorCodeInvalidParams, "%v.", err)
		return none, false
	}
	ss := LoadStackSet()
	if ss.refuseUnreadable(u) {
		return none, false
	}
	pool, ok := readWorkerPoolDocument(u, false)
	if !ok {
		return none, false
	}
	taken := func(pool workerPoolDocument) bool {
		return pool.spec.Workers != nil && slices.ContainsFunc(*pool.spec.Workers, func(w api.WorkerPoolSpecWorkersItem) bool { return string(w.Name) == name })
	}
	if taken(pool) {
		u.Refuse(api.ControlErrorCodeWorkerNameTaken, "This machine has a worker called %s already (per %s).", name, pool.path)
		return none, false
	}
	if root, set := kbSets(ss)[name]; set {
		u.Refuse(api.ControlErrorCodeWorkerNameTaken, "%s has a set of models called %s, which is what its worker for them is called: give this machine's another name.", root, name)
		return none, false
	}
	switch api.InferenceProvider(inference) {
	case api.InferenceProviderAnthropic:
		if model, ok = resolveAnthropicModel(u, anthropicAPI, resolvedSecretValue(u, "ANTHROPIC_API_KEY"), model); !ok {
			return none, false
		}
	case api.InferenceProviderOllama:
		if model == "" {
			model = defaultOllamaModel
		}
		if !validateOllamaModel(u, localOllama, ollamaModelRegistry, model) {
			return none, false
		}
	}
	providers, err := oneProvider(inference, anthropicAPI)
	if err != nil {
		u.Refuse(api.ControlErrorCodeInvalidParams, "%v.", err)
		return none, false
	}
	worker := api.WorkerPoolSpecWorkersItem{Name: api.WorkerName(name), Providers: providers}
	everyJob(&worker.Jobs, api.Engine{Provider: api.InferenceProvider(inference), Model: model})
	if _, ok := loadOrCreateWorkerKey(u, name); !ok {
		return none, false
	}
	if err := changeWorkerPool(func(text []byte) ([]byte, error) { return stack.AddItem(text, "workers", worker) }); err != nil {
		u.Fail("Adding the worker %s to this machine's document: %v", name, err)
		return none, false
	}
	return listedWorker(u, name)
}

// changeWorkerPool makes edit of this machine's worker document, which there
// is, and keeps the comments a person wrote in it.
func changeWorkerPool(edit func(text []byte) ([]byte, error)) error {
	path := workerPoolDocumentPath()
	var err error
	if lockErr := exclusively(path, func() {
		var text []byte
		if text, err = os.ReadFile(path); err != nil {
			return
		}
		if text, err = edit(text); err != nil {
			return
		}
		_, err = writeStateHomeDocument[api.WorkerPool](path, "WorkerPool", text, false)
	}); lockErr != nil {
		return lockErr
	}
	return err
}

// refuseUnnamedWorker: whether the record names a worker with no name, the one
// a launcher that ran one worker for every knowledge base started, so a command
// that is of one worker by its name is refused, and it was said. A start of a
// stack replaces it by the workers that are on.
func refuseUnnamedWorker(u *UI, ss *StackSet) bool {
	if ss.Shared[workerContainer("")] == nil {
		return false
	}
	u.Fail("The worker here is the one an older launcher ran, which has no name, so nothing can be done with one worker yet.")
	fmt.Fprintln(os.Stderr, "  A start of the knowledge base replaces it:  xynolog start")
	return true
}

// listedWorker: the worker name as machineWorkerList has it.
func listedWorker(u *UI, name string) (api.MachineWorker, bool) {
	workers, ok := machineWorkerList(u)
	if !ok {
		return api.MachineWorker{}, false
	}
	w, err := workerCalled(name, workers)
	if err != nil {
		refuseWorkers(u, err)
		return api.MachineWorker{}, false
	}
	return w, true
}

func workerAdd(u *UI, args []string) int {
	inference, model := "", ""
	var positional []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--inference":
			if !flagValue(u, args, &i, &inference) {
				return 1
			}
		case "--model":
			if !flagValue(u, args, &i, &model) {
				return 1
			}
		case "--help", "-h":
			fmt.Print(workerUsage)
			return 0
		default:
			if strings.HasPrefix(args[i], "-") {
				u.Fail("Unknown flag: %s", args[i])
				return 1
			}
			positional = append(positional, args[i])
		}
	}
	if len(positional) != 1 || inference == "" {
		u.Fail("add takes one name and a provider: xynolog worker add <name> --inference anthropic|ollama")
		return 1
	}
	w, ok := addWorker(u, positional[0], inference, model)
	if !ok {
		return 1
	}
	u.Ok("worker — added %s %s", u.Bold(string(w.Name)), u.Dim("(its models are in "+workerPoolDocumentPath()+")"))
	fmt.Fprintf(os.Stderr, "  Switch it on for a knowledge base:  xynolog worker kb add --worker %s\n", w.Name)
	return 0
}

// removeWorker removes the worker name, one this machine provides, and answers
// those that remain. Its document goes last, so one that could not be stopped
// or locked is still there to remove again. The command and workers.remove are
// this.
func removeWorker(u *UI, name string) ([]api.MachineWorker, bool) {
	w, ok := listedWorker(u, name)
	if !ok {
		return nil, false
	}
	if w.DefinedBy != api.MachineWorkerDefinedByMachine {
		u.Refuse(api.ControlErrorCodeInvalidRequest, "The worker %s is a knowledge base's own, by its documents, and this machine did not add it.", name)
		fmt.Fprintf(os.Stderr, "  Switch it off there:  xynolog worker kb remove --worker %s\n", name)
		return nil, false
	}
	ss, container := LoadStackSet(), workerContainer(name)
	if stopSharedService(u, installedRuntimes(), container, ss) {
		u.Ok("%s stopped", sharedNoun(container))
	}
	state, ok := keptWorkers(u)
	if !ok {
		return nil, false
	}
	if !lockAccounts(u, ss, name, state) {
		return nil, false
	}
	if !sharedCustody().remove(u, custodyWorkerKey(name)) {
		return nil, false
	}
	for _, kb := range state.Workers[name].Elsewhere {
		u.Log("%s, which somebody else runs, still has an account for it: its operator takes it out (xynolog identity revoke).", kb.Domain)
	}
	if _, err := changeWorkerState(func(s *workerState) error {
		s.remove(name)
		return nil
	}); err != nil {
		u.Fail("Keeping that the worker %s is gone: %v", name, err)
		return nil, false
	}
	if err := changeWorkerPool(func(text []byte) ([]byte, error) { return stack.RemoveItem(text, "workers", name) }); err != nil {
		u.Fail("Taking the worker %s out of this machine's document: %v", name, err)
		return nil, false
	}
	return machineWorkerList(u)
}

// lockAccounts locks the account of the worker name at each knowledge base
// here that this machine gave it one, stack running or not, when the Keycloak
// that keeps them runs. When it does not, nobody signs in at it, and each
// knowledge base's next start locks it first.
func lockAccounts(u *UI, ss *StackSet, name string, state workerState) bool {
	domains := state.accountDomains(name)
	if len(domains) == 0 {
		return true
	}
	if sharedKeycloakBase(ss) == "" {
		u.Log("Its accounts at %s are locked at their next start: the shared Keycloak is not running.", joinNames(domains))
		return true
	}
	base, password, _, ok := sharedKeycloakAdmin(u, ss)
	if !ok {
		return false
	}
	token, err := adminToken(base, keycloakAdminUser, password)
	if err != nil {
		u.Fail("Locking the accounts of the worker %s: %v", name, err)
		return false
	}
	for _, domain := range domains {
		if err := lockAt(u, base, token, domain, name); err != nil {
			u.Fail("Locking the account of the worker %s at %s: %v", name, domain, err)
			return false
		}
	}
	return true
}

// lockAt locks the account of the worker name at the knowledge base at domain,
// where its realm has one that is this machine's.
func lockAt(u *UI, base, token, domain, name string) error {
	did, err := xynolog.KbDid(domain)
	if err != nil {
		return err
	}
	realm := rootKey(did, "")
	held, err := realmHeld(base, realm)
	if err != nil || !held {
		return err
	}
	have, err := existingClients(base, realm, token)
	if err != nil {
		return err
	}
	mine, ok := machineAccounts(u, domain, []string{name})
	if !ok {
		return fmt.Errorf("which account there is this machine's cannot be told")
	}
	id := workerClientID(name)
	c, has := have[id]
	if !has || !mine.ours(name, c.thumbprint()) {
		return nil
	}
	return lockAccount(base, realm, token, id, c, &syncReport{})
}

func workerRemove(u *UI, args []string) int {
	var positional []string
	for _, arg := range args {
		switch arg {
		case "--help", "-h":
			fmt.Print(workerUsage)
			return 0
		default:
			if strings.HasPrefix(arg, "-") {
				u.Fail("Unknown flag: %s", arg)
				return 1
			}
			positional = append(positional, arg)
		}
	}
	if len(positional) != 1 {
		u.Fail("remove takes one name, the worker's: xynolog worker remove <name>")
		return 1
	}
	if _, ok := removeWorker(u, positional[0]); !ok {
		return 1
	}
	u.Ok("worker — removed %s", u.Bold(positional[0]))
	return 0
}

// switchWorker switches the worker name on or off for the knowledge base at
// root, "" for the one this command stands in. Where its stack runs, a start of
// that one worker does it now; where it does not, it is kept for the next
// start. The commands, workers.give and workers.withdraw are this.
func switchWorker(u *UI, name, root string, on bool) (api.MachineWorker, bool) {
	var none api.MachineWorker
	ss := LoadStackSet()
	if ss.refuseUnreadable(u) {
		return none, false
	}
	var kb kbRoot
	var err error
	if root != "" {
		kb.dir, kb.ident, err = resolveRootArg(root)
	} else {
		kb.dir, _, kb.ident, err = resolveKBRoot()
	}
	if err != nil {
		refuseRoot(u, err)
		return none, false
	}
	if kb.ident.domain() == "" {
		u.Fail("%s declares no did:web identity, so no worker can serve it.", kb.dir)
		return none, false
	}
	asked := workerAsked{name: name, turn: turnOff}
	if on {
		asked.turn = turnOn
	}
	config := configToStart(kb.dir)
	if localStack(ss, kb.key()) != nil {
		opts, _, _ := parseStart([]string{"--worker", name, "--root", kb.dir, "--config", config})
		opts.worker = asked
		code := start(u, opts)
		releaseStartLock()
		if code != 0 {
			return none, false
		}
		return listedWorker(u, name)
	}
	st, err := stack.Load(kb.dir, config)
	if err != nil {
		u.Fail("%v", err)
		return none, false
	}
	pool, ok := readWorkerPoolDocument(u, true)
	if !ok {
		return none, false
	}
	if _, err := workersAt(kb, st, pool, startedBefore(kb.dir), asked); err != nil {
		refuseWorkers(u, err)
		return none, false
	}
	if _, err := changeWorkerState(func(s *workerState) error {
		s.turn(kb.ident.domain(), name, on)
		if !on {
			s.take(name, kb.ident.domain())
		}
		return nil
	}); err != nil {
		u.Fail("Keeping whether the worker %s is on: %v", name, err)
		return none, false
	}
	registerRootUse(kb, false, "")
	if external := st.KnowledgeBase.Spec.Issuer.External; external != nil && !on {
		u.Warn("%s", accountLeftOpen(name, external.Url))
	}
	return listedWorker(u, name)
}

func workerKBAdd(u *UI, args []string) int {
	worker, root, gateway, clientID := "", "", "", ""
	var positional []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--worker":
			if !flagValue(u, args, &i, &worker) {
				return 1
			}
		case "--root":
			if !flagValue(u, args, &i, &root) {
				return 1
			}
		case "--gateway":
			if !flagValue(u, args, &i, &gateway) {
				return 1
			}
		case "--client-id":
			if !flagValue(u, args, &i, &clientID) {
				return 1
			}
		case "--help", "-h":
			fmt.Print(workerUsage)
			return 0
		default:
			if strings.HasPrefix(args[i], "-") {
				u.Fail("Unknown flag: %s", args[i])
				return 1
			}
			positional = append(positional, args[i])
		}
	}
	switch {
	case worker == "":
		u.Fail("Say which worker: --worker <name> (xynolog worker list).")
		return 1
	case len(positional) == 0 && gateway == "" && clientID == "":
		if _, ok := switchWorker(u, worker, root, true); !ok {
			return 1
		}
		u.Ok("worker — %s is on", u.Bold(worker))
		return 0
	case len(positional) != 1 || root != "" || gateway == "" || clientID == "":
		u.Fail("For a knowledge base somebody else runs, add takes its domain, --gateway <url> and --client-id <id>, as `xynolog identity grant` printed them there; for one here, --root <path> or neither.")
		return 1
	}
	return serveElsewhere(u, worker, positional[0], gateway, clientID)
}

// serveElsewhere has the worker name, one this machine provides, serve the
// knowledge base at domain, which somebody else runs.
func serveElsewhere(u *UI, name, domain, gateway, clientID string) int {
	did, err := xynolog.KbDid(domain)
	if err != nil {
		u.Fail("%q is not a knowledge base's domain: %v", domain, err)
		return 1
	}
	w, ok := listedWorker(u, name)
	if !ok {
		return 1
	}
	if w.DefinedBy != api.MachineWorkerDefinedByMachine {
		u.Fail("The worker %s has the models a knowledge base's own documents give it, and one somebody else runs gives it none.", name)
		fmt.Fprintln(os.Stderr, "  Use one this machine provides:  xynolog worker add <name> --inference <provider>")
		return 1
	}
	if at := slices.IndexFunc(w.KnowledgeBases, func(kb api.WorkerKnowledgeBase) bool { return kb.Root != nil && kb.Did == did }); at >= 0 {
		u.Fail("%s is a knowledge base of this machine's: switch the worker on there (xynolog worker kb add --worker %s --root %s).", domain, name, *w.KnowledgeBases[at].Root)
		return 1
	}
	issuer, err := advertisedIssuer(gateway)
	if err != nil {
		u.Fail("%v", err)
		fmt.Fprintln(os.Stderr, "  Nothing is added: the worker signs in at the issuer the gateway names.")
		return 1
	}
	kb := servedKB{Domain: domain, GatewayUrl: gateway, Identity: api.WorkerKnowledgeBaseConfigIdentity{Issuer: issuer, ClientId: clientID}}
	replaced := false
	if _, err := changeWorkerState(func(s *workerState) error {
		replaced = s.add(name, kb)
		return nil
	}); err != nil {
		u.Fail("Keeping what the worker %s serves: %v", name, err)
		return 1
	}
	if replaced {
		u.Ok("worker — %s: replaced %s, which was added already", u.Bold(name), domain)
	} else {
		u.Ok("worker — %s: added %s", u.Bold(name), domain)
	}
	fmt.Printf("  Issuer:     %s\n", issuer)
	fmt.Fprintln(os.Stderr, "  The next `xynolog start` serves it.")
	return 0
}

func workerKBRemove(u *UI, args []string) int {
	worker, root := "", ""
	var positional []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--worker":
			if !flagValue(u, args, &i, &worker) {
				return 1
			}
		case "--root":
			if !flagValue(u, args, &i, &root) {
				return 1
			}
		case "--help", "-h":
			fmt.Print(workerUsage)
			return 0
		default:
			if strings.HasPrefix(args[i], "-") {
				u.Fail("Unknown flag: %s", args[i])
				return 1
			}
			positional = append(positional, args[i])
		}
	}
	switch {
	case worker == "":
		u.Fail("Say which worker: --worker <name> (xynolog worker list).")
		return 1
	case len(positional) == 0:
		if _, ok := switchWorker(u, worker, root, false); !ok {
			return 1
		}
		u.Ok("worker — %s is off", u.Bold(worker))
		return 0
	case len(positional) != 1 || root != "":
		u.Fail("remove takes one knowledge base: a domain, for one somebody else runs, or --root <path>.")
		return 1
	}
	domain, dropped := positional[0], false
	if _, err := changeWorkerState(func(s *workerState) error {
		dropped = s.drop(worker, domain)
		return nil
	}); err != nil {
		u.Fail("Keeping what the worker %s serves: %v", worker, err)
		return 1
	}
	if !dropped {
		u.Fail("The worker %s serves no knowledge base %s that somebody else runs.", worker, domain)
		fmt.Fprintf(os.Stderr, "  One of this machine's is switched off by its folder:  xynolog worker kb remove --worker %s --root <path>\n", worker)
		return 1
	}
	u.Ok("worker — %s: removed %s", u.Bold(worker), domain)
	fmt.Fprintln(os.Stderr, "  It stops serving it at the next `xynolog start`; its grant there stays until its operator revokes it.")
	return 0
}

func workerKeyVerb(u *UI, args []string) int {
	worker, asPEM := "", false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--worker":
			if !flagValue(u, args, &i, &worker) {
				return 1
			}
		case "--pem":
			asPEM = true
		case "--help", "-h":
			fmt.Print(workerUsage)
			return 0
		default:
			u.Fail("Unknown argument: %s", args[i])
			return 1
		}
	}
	if worker == "" {
		u.Fail("Say whose key: --worker <name> (xynolog worker list).")
		return 1
	}
	// `local` is every knowledge base's own, whether or not one has started.
	if worker != localWorker {
		if _, ok := listedWorker(u, worker); !ok {
			return 1
		}
	}
	k, ok := loadOrCreateWorkerKey(u, worker)
	if !ok {
		return 1
	}
	if asPEM {
		public, err := x509.MarshalPKIXPublicKey(&k.signer.PublicKey)
		if err != nil {
			u.Fail("%v", err)
			return 1
		}
		fmt.Print(string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})))
		fmt.Fprintf(os.Stderr, "key id: %s\n", k.thumbprint)
		return 0
	}
	fmt.Println(workerKeySet(k))
	return 0
}

// workerKeySet: the key's public half as a JWK Set of one key, named by its
// thumbprint and for RS256 signatures only.
func workerKeySet(k workerKey) string {
	pub := k.signer.PublicKey
	b, _ := json.MarshalIndent(map[string]any{"keys": []map[string]string{{
		"kty": "RSA",
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		"kid": k.thumbprint,
		"alg": "RS256",
		"use": "sig",
	}}}, "", "  ")
	return string(b)
}
