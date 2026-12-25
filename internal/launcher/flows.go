package launcher

// flows.go — each launch sequence written ONCE, walked by an executor in
// live or plan mode. Effects (argv,
// ports, URLs, gate tries, record contents) exist only here: start cannot
// change what it does without --dry-run showing the same change. Decoration
// (say vs note) is deliberately one-sided per mode.

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/xynolog/cli/internal/launcher/stack"
	"github.com/xynolog/sdk/go/api"
)

type flowCtx struct {
	plan *launchPlan
	// stack: the knowledge base's documents the plan was derived from; nil
	// for a start that reads none (`--service browser`).
	stack   *stack.Stack
	opts    startOptions
	kb      kbRoot
	userEnv []string
	// restart: this is a start of some services (--service, --group), not a
	// full start. The flows
	// are the SAME flows either way — it changes only what the banner says,
	// which is the whole of what a single-service start does differently.
	restart bool
	// browser: the Browser's document, for the starts that read it
	// (startReadsBrowserDocument): what the Browser runs, and the port the
	// realm allows its sign-in from.
	browser browserDocument
}

// withDaemonCredentials adds the kept credentials of the daemons this plan
// runs to the start's resolved variables: the daemon starts with its own
// (daemonLaunchEnv), and each service is handed the ones its document names
// (envFor), or a token minted from one (vectorsTokenEnv). Loaded once, before
// anything is torn down or started, so a store the launcher holds no password
// for refuses first.
func withDaemonCredentials(x executor, fc flowCtx) (flowCtx, bool) {
	if fc.plan == nil {
		return fc, true
	}
	env := append([]string{}, fc.userEnv...)
	for _, role := range fc.plan.credentialedDaemons() {
		pw, ok := x.daemonCredential(fc.kb, role, fc.plan.machineKeeps(role))
		if !ok {
			return fc, false
		}
		if role == "messaging" {
			env = append(env, "--env", "NATS_USER="+brokerUser)
		}
		env = append(env, "--env", daemonCredentials[role].env+"="+pw)
	}
	fc.userEnv = env
	return fc, true
}

// userEnvVars: the NAME=value pairs of a start's resolved --env list.
func userEnvVars(userEnv []string) map[string]string {
	vars := map[string]string{}
	for i := 0; i+1 < len(userEnv); i += 2 {
		if userEnv[i] == "--env" {
			if name, value, ok := strings.Cut(userEnv[i+1], "="); ok {
				vars[name] = value
			}
		}
	}
	return vars
}

// daemonLaunchEnv: the credential a launcher-run daemon starts with, in the
// form that daemon reads — its kept password, or, for Keycloak, PostgreSQL's:
// kept when the launcher runs that PostgreSQL, read from the variable the
// Issuer document names when it does not.
func daemonLaunchEnv(fc flowCtx, role string, rp rolePlan) ([]string, error) {
	kept := func(role string) string {
		return userEnvVars(fc.userEnv)[daemonCredentials[role].env]
	}
	switch role {
	case "graph":
		return []string{"NEO4J_AUTH=" + rp.User + "/" + kept("graph")}, nil
	case "identity-store":
		return []string{"POSTGRES_PASSWORD=" + kept("identity-store")}, nil
	case "messaging":
		return []string{"NATS_USER=" + natsConfString(brokerUser), "NATS_PASSWORD=" + natsConfString(kept("messaging"))}, nil
	case "vectors":
		// Qdrant's own settings: the key, and access by the tokens minted
		// from it (vectorstokens.go).
		return []string{"QDRANT__SERVICE__API_KEY=" + kept("vectors"), "QDRANT__SERVICE__JWT_RBAC=true"}, nil
	case "identity":
		if rp.ExternalDBPassword == "" {
			return []string{"KC_DB_PASSWORD=" + kept("identity-store")}, nil
		}
		pw, err := userEnvValue("spec.database.external.password", rp.ExternalDBPassword, fc.userEnv)
		if err != nil {
			return nil, err
		}
		return []string{"KC_DB_PASSWORD=" + pw}, nil
	}
	return nil, nil
}

// envFor: the user variables svc is handed — the --env pairs of userEnv whose
// names its configuration document names (launchPlan.ServiceVars). userEnv
// itself keeps every resolved value: the launcher's own reads (the gateway's
// document, the remote-model check) need them.
func (fc flowCtx) envFor(svc string) []string {
	return fc.envOf(fc.plan.ServiceVars[svc])
}

// envOf: the --env pairs of userEnv that names names.
func (fc flowCtx) envOf(names []string) []string {
	var out []string
	for i := 0; i+1 < len(fc.userEnv); i += 2 {
		name, _, _ := strings.Cut(fc.userEnv[i+1], "=")
		if contains(names, name) {
			out = append(out, fc.userEnv[i], fc.userEnv[i+1])
		}
	}
	return out
}

// roleBanner and startBanner: the heading a role's flow prints, in the voice
// of the verb that reached it. Every flow announces itself — that is what
// makes a flow callable from both walks.
func roleBanner(fc flowCtx, title string) string {
	if fc.restart {
		return "Restarting " + title
	}
	return title
}

func startBanner(fc flowCtx, noun string) string {
	if fc.restart {
		return "Restarting " + noun
	}
	return "Starting " + noun
}

var depRoleTitles = map[string]string{
	"graph": "Graph", "vectors": "Vectors", "identity-store": "Identity store",
	"embedding": "Embedding", "messaging": "Messaging", "identity": "Identity",
}

// flowFullStart is THE full-start sequence: preflight → ports → staging →
// pulls → the shared traces and metrics (--observe) → its collector → the
// issuer (identity-store, identity and the realm) → messaging → gateway →
// graph → vectors → inference → embedding → archivist → librarian →
// dispatcher → sidecars → Browser.
//
// embedding follows inference deliberately: an ollama-typed embedding is
// served BY the Ollama inference just brought up, so probing it any earlier
// would dial a port nothing is listening on yet.
func flowFullStart(x executor, fc flowCtx) int {
	addr, ok := x.resolveAddr()
	if !ok {
		return 1
	}
	if fc, ok = withDaemonCredentials(x, fc); !ok {
		return 1
	}
	x.say(sayLog, "Host address: %s", x.dim(addr))

	// Before anything is torn down: a start whose images do not verify leaves
	// the running stack as it was.
	x.banner("Verifying Images")
	var services []string
	for _, svc := range stackServices {
		if fc.plan.runs(svc) {
			services = append(services, svc)
		}
	}
	// The workers' is verified with them, and pulled by their own flow, only
	// as one restarts.
	verified := services
	if len(fc.plan.Workers.runs) > 0 {
		verified = append(slices.Clone(services), "worker")
	}
	if !verifyStackImages(x, fc, verified) {
		return 1
	}

	x.banner("Preflight")
	// Crash evidence first: the runtime's log capture is the only copy of the
	// prior stack's story, and the stop+rm below deletes it.
	//
	// The sweep is this knowledge base's stack alone: another's runs under
	// names of its own. The shared containers are not in it — the
	// telemetry, the workers, the issuer, the shared Ollama and the Browser
	// serve every KB here, and each is kept or replaced from its own record
	// by its own flow (flowShared, flowIssuer, flowOllama, flowBrowser).
	prior := stackContainers(fc.kb.key())
	x.snapshotLogs(fc.kb, prior)
	x.say(sayLog, "Removing prior containers %s", x.dim(fmt.Sprintf("(stop+rm, %d names; exact commands: xynolog start --dry-run)", len(prior))))
	removed := 0
	for _, c := range prior {
		if x.stopRm(c) {
			removed++
		}
	}
	swept := x.sweepStray(prior)
	x.sweepStaging()
	// The settle is for the runtime to release what we just tore down. With
	// nothing removed there is nothing to settle.
	// The ports this start is about to claim — computed once and used twice:
	// waited on here because the sweep may have just released any of them,
	// then verified free below. Deriving the wait from a second, hand-rolled
	// list is how the two drift: one that misses the gateway, the sidecars or
	// Neo4j's aux port (exactly what a torn-down stack still holds), or
	// includes ports for roles bound to a REMOTE service, which this start
	// never binds.
	checks := planPortChecks(fc.plan, x.exposure(addr))
	if removed > 0 || swept {
		x.settle(portNumbers(checks)...)
	}
	if removed == 0 {
		x.say(sayOK, "No prior containers")
	} else {
		x.say(sayOK, "Removed %d prior container(s)", removed)
	}

	if !x.portChecks(checks) {
		return 1
	}
	x.say(sayOK, "Required ports are free")

	stage, ok := x.stageAll(fc, addr)
	if !ok {
		return 1
	}
	x.initStack(fc.kb, fc.opts.configName, addr, stage)
	x.recordPorts(checks)

	// Store stamps resolve HERE, before the first container run, so no clear
	// lands on a directory a container has already attached.
	if !x.resolveStoreStamps(fc) {
		return 1
	}

	x.banner("Pulling Images")
	pulled := false
	for _, svc := range services {
		if locallyBuilt(fc.plan.Images[svc]) {
			continue
		}
		if !x.pull(fc.plan.Images[svc]) {
			return 1
		}
		pulled = true
	}
	if pulled {
		x.say(sayOK, "Images pulled")
	}

	// --no-observe skips the backends, Jaeger and Prometheus, and leaves
	// running ones alone: they are shared.
	if fc.opts.observe {
		if code := flowTraces(x, fc, addr); code != 0 {
			return code
		}
		if code := flowMetrics(x, fc, addr); code != 0 {
			return code
		}
	}

	// The collector always runs. After Jaeger, so a first trace export has
	// somewhere to land.
	if code := flowCollector(x, fc, addr); code != 0 {
		return code
	}
	otel := otelArgs(addr)

	// The issuer and messaging — everything the Gateway itself needs — AHEAD
	// of the stores the actors use. The gateway dials no graph, vector or
	// embedding client, and no database of its own. What it does wait for is
	// the issuer whose keys it verifies tokens against, with the knowledge
	// base's realm in it, and the broker its signal plane dials (when [signal]
	// selects nats). It has the most ways to fail, so it precedes the stores.
	// Invariant: everything below needs the Gateway; nothing above it does.
	if code := flowIssuer(x, fc, addr); code != 0 {
		return code
	}
	// The broker (NATS: the dispatcher's JetStream queue, and the nats signal
	// driver when [signal] selects it) precedes the gateway for the signal
	// plane's sake; the dispatcher dials the same server later.
	if code := flowDepRole(x, "messaging", fc, addr); code != 0 {
		return code
	}

	if code := flowGateway(x, fc, addr, stage, otel); code != 0 {
		return code
	}

	// The stores the actors dial: each gates the Archivist/Librarian/sidecars
	// below; none gates the Gateway above.
	if code := flowDepRole(x, "graph", fc, addr); code != 0 {
		return code
	}
	if code := flowVectors(x, fc, addr, false); code != 0 {
		return code
	}
	if code := flowInferenceRole(x, fc, addr); code != 0 {
		return code
	}
	if code := flowDepRole(x, "embedding", fc, addr); code != 0 {
		return code
	}

	// The Archivist boots BEFORE the sidecars: as the owner of the record it
	// answers their boot-time bus requests (the smelter's reconcile opens
	// with browse:resources), and its /health only turns on after its bus
	// pumps attach — so gating here closes the startup race.
	if code := flowArchivist(x, fc, addr, stage, otel); code != 0 {
		return code
	}

	if code := flowLibrarian(x, fc, addr, stage, otel); code != 0 {
		return code
	}

	if code := flowDispatcher(x, fc, addr, stage, otel); code != 0 {
		return code
	}

	// The workers, from their lists as this start leaves them: after the
	// dispatcher, whose queue they claim from.
	if code := flowWorkers(x, fc, addr, otel); code != 0 {
		return code
	}

	// The weaver note: the graph projection is standalone-only — without the
	// weaver the graph stays empty and every gather 404s at the
	// buildKnowledgeGraph barrier.
	for _, sc := range sidecarSpecs {
		if code := flowSidecar(x, fc, sc, addr, stage, otel); code != 0 {
			return code
		}
	}

	// The Browser rides every start but belongs to no stack.
	return flowBrowser(x, addr, fc.browser, false)
}

// flowBrowser: the Browser is a MACHINE-LEVEL viewer, not a stack member,
// and runs what its document says. Any start ensures it; none churns it: a
// running Browser is kept when it runs the image this start would (image
// identity, not tag order — tags like :latest and :local are mutable) and its
// record says it was started with the port and memory its document names. It
// is restarted otherwise, and when the restart is explicit
// (--service browser).
func flowBrowser(x executor, addr string, doc browserDocument, forceRestart bool) int {
	// forceRestart IS the single-service case (`--service browser`), so it is
	// also what the heading should say.
	if forceRestart {
		x.banner("Restarting Browser")
	} else {
		x.banner("Browser")
	}
	// Verified first, so a running Browser is kept only when it runs the very
	// digest a release built, and a moved tag restarts it.
	desired := string(doc.spec.Image)
	if locallyBuilt(desired) {
		warnUnverified(x, []string{desired})
	} else {
		pinned, ok := x.verifyImage("browser", desired)
		if !ok {
			return 1
		}
		desired = pinned
	}
	x.note("browser: keep if running with image identity matching %s, recorded at %s with %s; else stop/rm + pull + run",
		desired, doc.endpoint(), doc.spec.Resources.Limits.Memory)
	x.note("(the Browser is not a stack member: xynolog stop --service browser stops it alone)")
	return x.either(func() bool {
		return !forceRestart && recordedAs(x.sharedRecord(sharedContainer("browser")), doc) && x.containerCurrent(sharedContainer("browser"), desired)
	},
		func() int {
			x.say(sayOK, "Browser already running on %s %s", doc.endpoint(),
				x.dim("(as its document says — left alone; xynolog stop --service browser stops it)"))
			return 0
		},
		func() int {
			// stop+rm, not stop: without --rm (kept for crash forensics) a
			// stopped container HOLDS its name — the next run --name fails
			// with "already exists" on every runtime (the same reason
			// stop.go always rm's).
			x.stopRm(sharedContainer("browser"))
			e := x.exposure(addr)
			browser := portNeed{doc.spec.Port, "Browser"}
			needs := append([]portNeed{browser}, e.containersSideNeed("browser", browser, xynologDescriptor("browser").defaultPort)...)
			x.settle(portNumbers(needs)...)
			for _, need := range needs {
				if !x.portCheck(need) {
					return 1
				}
			}
			if !locallyBuilt(desired) && !x.pull(desired) {
				return 1
			}
			args := browserArgs(e, doc, desired)
			id, ok := x.runDetached(args)
			if !ok {
				x.say(sayFail, "Browser failed to start.")
				return 1
			}
			d, ok := x.waitHTTP("Browser", sharedContainer("browser"), doc.endpoint(), 30)
			if !ok {
				x.dumpLogs(sharedContainer("browser"), "browser")
				return 1
			}
			x.say(sayOK, "Browser on %s %s", doc.endpoint(), x.dim("("+took(d)+")"))
			x.recordShared(ServiceState{Container: sharedContainer("browser"), ID: id, Image: desired,
				Endpoint: doc.endpoint(), Memory: doc.spec.Resources.Limits.Memory, Ports: portNumbers(needs)})
			return 0
		})
}

// recordedAs: whether the Browser's record says it was started on the port,
// and with the memory, its document names. No record says nothing, so a
// Browser running without one is restarted into one.
func recordedAs(rec *ServiceState, doc browserDocument) bool {
	return rec != nil && rec.Endpoint == doc.endpoint() && rec.Memory == doc.spec.Resources.Limits.Memory
}

// sharedRun: one of the containers the launcher runs for every knowledge base here — the
// telemetry's and each worker's — as this start would run it.
type sharedRun struct {
	role, driver string
	container    string
	label        string // what it is called: its role, and a worker's name
	alone        string // the flag and name that stop it alone
	health       string // where it answers
	needs        []portNeed
	ready        string // what is said once it answers
	// image: what it runs. memory: the ceiling it runs with, kept in its
	// record; none for the telemetry, which runs with no ceiling of ours.
	image, memory string
	// pull: pulled as it (re)starts, as a Xynolog image is, so it runs what
	// was verified.
	pull bool
	// file and config: the launcher's own config for it, written to file
	// only as it (re)starts; no file for one that reads none.
	file, config string
	args         func(e exposure, configPath string) []string
	// served: whether this start's stack records it as serving the role. No
	// stack keeps which workers serve it: workerstate.go does.
	served bool
}

// telemetryRun: the container of role, one of telemetryRoles, run by driver.
func telemetryRun(fc flowCtx, role, driver string, e exposure) sharedRun {
	return sharedRun{
		role: role, driver: driver, container: sharedContainer(role), label: role, alone: "--service " + role,
		health: healthEndpoint(role, driver, fc.plan, e), needs: stackPortNeeds(role),
		image: descriptorFor(role, driver).image, served: true,
	}
}

// flowShared: a container the launcher runs for every knowledge base here rather than for
// one stack (each record is shared, in StackSet.Shared): the
// telemetry — one collector takes every KB's signals, each labelled with the
// KB that sent it, with Jaeger and Prometheus behind it — and each worker,
// which serves every KB on its list. A start keeps a running one when its
// record says it runs under this start's runtime, answers where this start
// would probe it and has the memory this start would give it, its config file
// says what this start would write, and it runs the image this start would;
// `start --service` restarts it. Otherwise it is stopped wherever its record
// says it runs, and run afresh. Its caller says what it is (banner).
func flowShared(x executor, fc flowCtx, m sharedRun, addr string) int {
	d := descriptorFor(m.role, m.driver)
	name, health := m.container, m.health
	rec := x.sharedRecord(name)
	e := x.exposure(addr)
	memoryClause := ""
	if m.memory != "" {
		memoryClause = " with " + m.memory
	}
	configClause := ""
	if m.file != "" {
		configClause = ", its " + m.file + " is what this start writes,"
	}
	x.note("%s: keep %s if its record says %s under %s%s%s and it runs %s; else stop/rm it, then run it",
		m.label, name, health, x.rtName(), memoryClause, configClause, m.image)
	served := func() {
		if m.served {
			x.servedByShared(m.role, name, health, m.driver)
		}
	}
	return x.either(func() bool {
		return !fc.restart && rec != nil && rec.Runtime == x.rtName() && rec.Endpoint == health && rec.Memory == m.memory &&
			(m.file == "" || x.sharedConfigCurrent(m.file, m.config)) && x.containerCurrent(name, m.image)
	},
		func() int {
			x.say(sayOK, "%s — %s already running %s", m.label, d.display,
				x.dim("(kept: it serves every KB here; xynolog stop "+m.alone+" stops it)"))
			served()
			return 0
		},
		func() int {
			if x.stopShared(name, rec) {
				x.settle(portNumbers(m.needs)...)
			}
			if !x.portChecks(m.needs) {
				return 1
			}
			if m.pull && !locallyBuilt(m.image) && !x.pull(m.image) {
				return 1
			}
			path := ""
			if m.file != "" {
				var ok bool
				if path, ok = x.writeSharedConfig(m.file, m.config); !ok {
					return 1
				}
			}
			args := m.args(e, path)
			id, ok := x.runDetached(args)
			if !ok {
				x.say(sayFail, "%s (%s) failed to start.", m.label, d.display)
				return 1
			}
			waited, ok := x.waitHTTP(m.label+" ("+d.display+")", name, health, 30)
			if !ok {
				x.dumpLogs(name, m.role)
				return 1
			}
			x.say(sayOK, "%s — %s %s", m.label, m.ready, x.dim("("+took(waited)+")"))
			x.recordShared(ServiceState{Container: name, ID: id, Image: m.image, Endpoint: health, Memory: m.memory, Ports: portNumbers(m.needs)})
			served()
			return 0
		})
}

func flowTraces(x executor, fc flowCtx, addr string) int {
	x.banner(roleBanner(fc, "Traces (Jaeger)"))
	run := telemetryRun(fc, "traces", "jaeger", x.exposure(addr))
	run.ready = "Jaeger UI on " + run.health
	run.args = func(e exposure, _ string) []string { return tracesArgs(e) }
	return flowShared(x, fc, run, addr)
}

func flowMetrics(x executor, fc flowCtx, addr string) int {
	x.banner(roleBanner(fc, "Metrics (Prometheus)"))
	run := telemetryRun(fc, "metrics", "prometheus", x.exposure(addr))
	run.ready = "Prometheus on http://localhost:9090"
	run.file, run.config = "prometheus.yml", prometheusConfig(addr)
	run.args = prometheusArgs
	return flowShared(x, fc, run, addr)
}

// flowCollector: its traces go to Jaeger when Jaeger answers by now — the
// one rule, whether a full start ran Jaeger just before it, --no-observe
// left a running one alone, or `--service collector` finds one.
func flowCollector(x executor, fc flowCtx, addr string) int {
	x.banner(roleBanner(fc, "Telemetry (OTel Collector)"))
	traces := x.tracesUp(healthEndpoint("traces", "jaeger", fc.plan, x.exposure(addr)))
	run := telemetryRun(fc, "collector", "otel", x.exposure(addr))
	run.ready = fmt.Sprintf("OTLP on %s:4318, metrics on %s", addr, run.health)
	run.file, run.config = "collector.yaml", collectorConfig(addr, traces)
	run.args = collectorArgs
	return flowShared(x, fc, run, addr)
}

// flowWorkers: what this start does with the machine's workers (workersPlan).
// This knowledge base goes on the list of each worker that is on here, as this
// start places it, and off every other's; a local one whose gateway's port this
// start takes goes off them all. A worker that then serves nothing is stopped,
// and each other this start is of runs as its list and the documents say, kept
// or restarted as every shared container is (flowShared): so it restarts only
// when what it serves, or how it runs, changes.
func flowWorkers(x executor, fc flowCtx, addr string, otel []string) int {
	w := fc.plan.Workers
	title := "Workers"
	if w.asked.name != "" {
		title = "Worker " + w.asked.name
	}
	banner := roleBanner(fc, title)
	if w.asked.turn == turnOff {
		banner = "Switching off worker " + w.asked.name
	}
	x.banner(banner)
	entries := map[string]servedKB{}
	p := placementOf(fc, x.exposure(addr))
	for _, d := range w.on {
		entry, err := workerEntry(p, w.domain, d)
		if err != nil {
			x.say(sayFail, "Writing what the worker %s serves: %v", d.name, err)
			return 1
		}
		entries[d.name] = entry
	}
	if len(w.on) == 0 {
		why, at := "every worker is off at this knowledge base", "xynolog worker kb add --worker "+localWorker
		if len(jobEngines(fc.stack.Inference.Spec.Engines.Jobs)) == 0 {
			why, at = "no job has an engine", "give one an engine in "+jobEnginesAt(fc.plan.Inference)
		}
		x.say(sayLog, "workers — %s, so none serves it %s", why, x.dim("("+at+")"))
		x.note("workers: %s, so none serves it (%s)", why, at)
	}
	if w.idle != "" {
		x.say(sayLog, "workers — %s does nothing here: the stack starts on its set, whose jobs are %s's", w.idle, localWorker)
		x.note("workers: %s does nothing here: the stack starts on its set, whose jobs are %s's", w.idle, localWorker)
	}
	for _, domain := range w.displaced {
		x.say(sayWarn, "workers — %s leaves their lists: this start's gateway takes the port its gateway was on", domain)
		x.note("workers: %s leaves their lists — this start's gateway takes the port its gateway was on", domain)
	}
	state, ok := x.keepWorkers(func(s *workerState) { w.change(s, entries) })
	if !ok {
		return 1
	}
	for _, container := range x.recordedWorkers() {
		name := workerIn(container)
		if _, serves := state.Workers[name]; serves || !w.concerns(name) {
			continue
		}
		x.note("worker %s: serves no knowledge base — stop/rm %s wherever its record says it runs", name, container)
		// Its port may be the next one's: a worker with no name had `local`'s.
		if rec := x.sharedRecord(container); x.stopShared(container, rec) {
			x.settle(rec.Ports...)
			x.say(sayOK, "%s — serves no knowledge base; stopped", container)
		}
		x.forgetShared(container)
	}
	for _, name := range w.runs {
		if code := flowWorker(x, fc, name, state, addr, otel); code != 0 {
			return code
		}
	}
	return 0
}

// flowWorker: the worker name, serving what state has on its list.
func flowWorker(x executor, fc flowCtx, name string, state workerState, addr string, otel []string) int {
	w := fc.plan.Workers
	serving, serves := state.Workers[name]
	if !serves {
		return 0 // another start took its last knowledge base off since this one was planned
	}
	vars := w.secretsOf(name)
	for _, k := range w.keysNamed(name, serving) {
		if !contains(vars, k.name) {
			x.say(sayFail, "The worker %s was given another knowledge base while this start ran, and it needs %s. Start again.", name, k.name)
			return 1
		}
	}
	var provided []api.WorkerEngineConfig
	if d, defined := w.byMachine(name); defined {
		var err error
		if provided, err = workerEngines(placementOf(fc, x.exposure(addr)), d); err != nil {
			x.say(sayFail, "Writing the document of the worker %s: %v", name, err)
			return 1
		}
	}
	doc, err := workerDocument(serving, provided, fc.plan.Worker)
	if err != nil {
		x.say(sayFail, "Writing the document of the worker %s: %v", name, err)
		return 1
	}
	key, ok := x.workerKey(name)
	if !ok {
		return 1
	}
	var domains []string
	for _, kb := range slices.Concat(serving.Local, serving.Elsewhere) {
		domains = append(domains, kb.Domain)
	}
	image, memory := fc.plan.Images["worker"], fc.plan.Memory["worker"]
	return flowShared(x, fc, sharedRun{
		role: "worker", driver: driverXynolog, container: workerContainer(name), label: "worker " + name, alone: "--worker " + name,
		health: workerEndpoint(x.exposure(addr), serving.Port), needs: []portNeed{workerPortNeed(name, serving.Port)},
		image: image, memory: memory, pull: true,
		ready: "serves " + strings.Join(domains, ", "),
		file:  workerDocumentFile(name), config: string(doc),
		args: func(e exposure, path string) []string {
			return workerArgs(name, path, e, serving.Port, key.private, image, memory, fc.envOf(vars), otel)
		},
	}, addr)
}

// flowDepRole: the uniform dependency-role shape for messaging / graph /
// vectors / embedding, presence-dispatched, and for the identity store and the
// issuer that are somebody else's or absent. The shared issuer the launcher
// runs is flowIssuer's.
func flowDepRole(x executor, role string, fc flowCtx, addr string) int {
	rp := fc.plan.Roles[role]
	// An embedding that OWNS the local Ollama (all-remote bindings — nothing
	// else runs it) is the same host-process dance inference runs when the
	// bindings are ollama-typed; only the owning role differs.
	if role == "embedding" && rp.Presence == presenceHostPreferred {
		return flowOllama(x, fc, "embedding", rp, addr)
	}
	disp := driverDisplay(role, rp.Driver)
	x.banner(roleBanner(fc, depRoleTitles[role]+" ("+disp+")"))
	switch rp.Presence {
	case presenceLauncher:
		// Persistent state rides the run argv: roles in stateStores mount
		// their per-root dir.
		extra, ok := x.stateMounts(role, storeAt(role, fc.plan), rp.Image, fc.kb)
		if !ok {
			return 1
		}
		// An authenticated broker needs its authorization block; the plan already
		// points `-c` at the fixed path, so all that is left is putting the file
		// there. The file holds no secret — the credentials arrive as the
		// daemon's environment, like every other service credential here.
		if role == "messaging" && len(rp.CmdExtra) > 0 {
			conf, ok := x.stageNatsConf(natsConf())
			if !ok {
				return 1
			}
			extra = append(extra, "-v", conf+":"+natsConfPath+":ro")
		}
		creds, err := daemonLaunchEnv(fc, role, rp)
		if err != nil {
			x.say(sayFail, "%v", err)
			return 1
		}
		rp.Env = append(append([]string{}, rp.Env...), creds...)
		// A Neo4j the launcher runs keeps the knowledge base's graph in the
		// database its DID names, which Neo4j makes when it first starts.
		if role == "graph" {
			rp.Env = append(rp.Env, neo4jDatabaseVar+"="+graphDatabase(fc.kb.ident.didWeb().String()))
		}
		args := providedRunArgs(x.exposure(addr), fc.plan, rp, fc.kb.key(), extra...)
		id, ok := x.runDetached(args)
		if !ok {
			x.say(sayFail, "%s (%s) failed to start.", role, disp)
			return 1
		}
		switch role {
		case "graph":
			aux := fc.plan.AuxPorts("graph")[0].port
			d, ok := x.waitHTTP("graph ("+disp+")", roleContainer("graph", fc.kb.key()), healthEndpoint(role, rp.Driver, fc.plan, x.exposure(addr)), 30)
			if !ok {
				x.dumpLogs(roleContainer("graph", fc.kb.key()), "graph")
				return 1
			}
			x.say(sayOK, "graph — bolt://localhost:%d (browser: http://localhost:%d) %s", rp.Port, aux, x.dim("("+took(d)+")"))
			x.record(role, id, rp.Image, providedLauncher, healthEndpoint(role, rp.Driver, fc.plan, x.exposure(addr)), rp.Driver)
		case "vectors":
			d, ok := x.waitHTTP("vectors ("+disp+")", roleContainer("vectors", fc.kb.key()), healthEndpoint(role, rp.Driver, fc.plan, x.exposure(addr)), 15)
			if !ok {
				x.dumpLogs(roleContainer("vectors", fc.kb.key()), "vectors")
				return 1
			}
			x.say(sayOK, "vectors — http://localhost:%d %s", rp.Port, x.dim("("+took(d)+")"))
			x.record(role, id, rp.Image, providedLauncher, healthEndpoint(role, rp.Driver, fc.plan, x.exposure(addr)), rp.Driver)
		case "messaging":
			// Same two-phase wait as Postgres: TCP up, then reachable on
			// the container path the gateway will dial.
			d, ok := x.waitTCP("NATS", x.exposure(addr).probeHost(role, descriptorFor(role, rp.Driver).defaultPort), addr, rp.Port, 15)
			if !ok {
				x.dumpLogs(roleContainer("messaging", fc.kb.key()), "messaging")
				return 1
			}
			x.say(sayOK, "messaging — %s on port %d %s", disp, rp.Port, x.dim("("+took(d)+")"))
			x.record(role, id, rp.Image, providedLauncher, healthEndpoint(role, rp.Driver, fc.plan, x.exposure(addr)), rp.Driver)
		}
	case presenceAbsent:
		x.say(sayLog, "%s — not configured; skipping", role)
		x.note("%s: not referenced by the config — nothing to launch", role)
		x.record(role, "", "", providedNone, "", "")
	case presenceHostPreferred:
		x.note("%s: host process at localhost:%d — verify reachability, launch nothing", role, rp.Port)
		if !x.probeTCP(role, rp) {
			return 1
		}
		x.record(role, "", "", providedExternal, externalEndpoint(role, rp), rp.Driver)
	case presenceExternal:
		x.note("%s: externally provided at %s — verify reachability, launch nothing", role, net.JoinHostPort(rp.Address, strconv.Itoa(rp.Port)))
		if !x.probeTCP(role, rp) {
			return 1
		}
		// An issuer someone ELSE runs gets the same preflight as one the
		// launcher starts, and needs it more: a launcher-run realm is created
		// from the launcher's own document and is correct by construction,
		// while an external one had its clients created by hand. Reachability
		// alone says nothing about whether the six service accounts grant a
		// usable token, or whether anybody can sign in.
		if role == "identity" {
			accounts, ok := realmAccountsOf(x, fc.kb, fc.plan.Workers)
			if !ok {
				return 1
			}
			if !x.preflightIdentity(placementOf(fc, x.exposure(addr)).issuer(), fc.kb.ident.resource(), accounts, 0, fc.browser.spec.Port, realmElsewhere) {
				return 1
			}
		}
		// A role sharing another's Ollama reports how that Ollama is
		// provided, not a flat "external" — same process, same answer.
		switch shared := x.recorded(rp.SharesOllamaWith); shared.Provided {
		case "":
			x.record(role, "", "", providedExternal, externalEndpoint(role, rp), rp.Driver)
		case providedShared:
			x.servedByShared(role, shared.Container, externalEndpoint(role, rp), rp.Driver)
		default:
			x.record(role, "", "", shared.Provided, externalEndpoint(role, rp), rp.Driver)
		}
	}
	return 0
}

// saasBase reconstructs the https origin from a SaaS provider's address
// (remoteProviderAddress). Port 443 is the real world; any other port is a
// test or proxy endpoint, spoken plainly.
func saasBase(host string, port int) string {
	at := net.JoinHostPort(host, strconv.Itoa(port))
	if port == 443 {
		return "https://" + strings.TrimSuffix(at, ":443")
	}
	return "http://" + at
}

// envValue digs VAR=value out of the resolved user env.
func envValue(env []string, name string) string {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, name+"="); ok {
			return v
		}
	}
	return ""
}

// externalEndpoint: the status probe for a role somebody else runs. The
// PATH is the driver's and comes from the descriptor; what stays here is the
// policy about the remote SERVICE — a SaaS API answers nothing a
// credential-free probe may read, so reachability is all this can honestly
// assert, and that is a TCP dial.
func externalEndpoint(role string, rp rolePlan) string {
	at := net.JoinHostPort(rp.Address, strconv.Itoa(rp.Port))
	dial := "tcp:" + at
	probe := "http://" + at + descriptorFor(role, rp.Driver).health.path
	switch role {
	case "embedding", "inference":
		// Only an Ollama answers Ollama's version endpoint; Voyage and
		// Anthropic are HTTPS SaaS whose APIs need a key.
		if rp.Driver == "ollama" {
			return probe
		}
		return dial
	case "vectors":
		return probe
	default: // graph, identity-store, identity: not an unauthenticated HTTP route
		return dial
	}
}

// flowInferenceRole: presence dispatch for inference (the host-process
// dance lives in flowOllama).
func flowInferenceRole(x executor, fc flowCtx, addr string) int {
	rp := fc.plan.Roles["inference"]
	switch rp.Presence {
	case presenceHostPreferred:
		return flowOllama(x, fc, "inference", rp, addr)
	case presenceExternal:
		x.banner("Inference (" + driverDisplay("inference", rp.Driver) + ")")
		if rp.Driver != "ollama" {
			// Remote SaaS (Anthropic): nothing to launch, and a start-time
			// TCP dial proves nothing a job won't discover — the API key is
			// the real gate. Recorded so status carries the honest row.
			x.say(sayLog, "inference — %s is remote SaaS; nothing to launch", driverDisplay("inference", rp.Driver))
			x.note("inference: remote SaaS (%s) at %s — nothing to launch or probe", rp.Driver, net.JoinHostPort(rp.Address, strconv.Itoa(rp.Port)))
			x.record("inference", "", "", providedExternal, externalEndpoint("inference", rp), rp.Driver)
			// One free GET while the key is in hand: /v1/models metadata,
			// and — the actionable part — whether each configured model is
			// LISTED for this key. anthropic only; other SaaS providers can
			// join when their driver knows a models endpoint.
			if rp.Driver == "anthropic" {
				key := ""
				if rp.APIKey != "" {
					var err error
					if key, err = userEnvValue(fc.plan.Inference+" spec.providers.anthropic.apiKey", rp.APIKey, fc.userEnv); err != nil {
						x.say(sayFail, "%v", err)
						return 1
					}
				}
				x.verifyRemoteModels("inference", saasBase(rp.Address, rp.Port), key, servedBy(rp.Models, "anthropic"))
			}
			return 0
		}
		x.note("inference: externally provided at %s — verify reachability, launch nothing", net.JoinHostPort(rp.Address, strconv.Itoa(rp.Port)))
		if !x.probeTCP("inference", rp) {
			return 1
		}
		x.record("inference", "", "", providedExternal, externalEndpoint("inference", rp), rp.Driver)
	case presenceAbsent:
		x.banner("Inference")
		x.say(sayLog, "inference — not referenced by the config; skipping")
		x.note("inference: not referenced by the config — nothing to launch")
		x.record("inference", "", "", providedNone, "", "")
	}
	return 0
}

// flowOllama: the shared Ollama, which runs outside every stack (its
// record is shared, in StackSet.Shared) and serves every KB whose engines
// name Ollama. A start keeps the running one when its record says it is
// published where this start would publish it, under this start's runtime,
// with the model cache --ollama-cache asks for (any, when it asks none), and
// it runs the image this start would. `start --service` restarts it, as
// `--service browser` restarts the Browser. Otherwise: host-Ollama reuse when
// serving and reachable from containers; else the xynolog-ollama container
// with the model-cache choice. role names the role this stack records it
// under — "inference" when the engines run through Ollama, "embedding" when
// Ollama exists solely to serve embeddings (all-remote engines).
func flowOllama(x executor, fc flowCtx, role string, rp rolePlan, addr string) int {
	title := "Inference"
	if role != "inference" {
		title = depRoleTitles[role]
	}
	x.banner(roleBanner(fc, title+" ("+driverDisplay(role, rp.Driver)+")"))
	rec := x.sharedRecord(sharedContainer("inference"))
	health := healthEndpoint(role, rp.Driver, fc.plan, x.exposure(addr))
	base := fmt.Sprintf("http://%s:%d", x.exposure(addr).probeHost(role, rp.Port), rp.Port)
	asked := ollamaCacheAsked(fc.opts.ollamaCache)
	x.note("ollama: keep the shared Ollama if its record says %s under %s%s and it runs %s; else stop/rm it, then reuse a host Ollama or run the container",
		base, x.rtName(), cacheClause(asked), rp.Image)
	return x.either(func() bool {
		return !fc.restart && ollamaRecordedAs(rec, x.rtName(), base, asked) && x.containerCurrent(sharedContainer("inference"), rp.Image)
	},
		func() int {
			x.say(sayOK, "%s — the shared Ollama already running on %s %s", role, base,
				x.dim("(kept: it serves every KB here; xynolog stop --service "+role+" stops it)"))
			x.servedByShared(role, sharedContainer("inference"), health, rp.Driver)
			x.ensureModels(base, fc.plan.OllamaModels)
			return 0
		},
		func() int {
			// The shared container goes BEFORE the probe: a
			// xynolog-ollama left running publishes the same port and answers
			// the same /api/version, so probing first would take it for a
			// host install. It goes wherever it runs — its record may name
			// another runtime — and with no record, by name under this one.
			if x.stopShared(sharedContainer("inference"), rec) {
				x.settle(rp.Port)
			}
			x.note("probe: host Ollama at http://localhost:%d/api/version", rp.Port)
			x.note(`if present — probe: %s run --rm %s sh -c "wget -q -O- http://%s:%d/api/version" — and use it`, x.rtName(), probeImage, addr, rp.Port)
			return x.either(probeHostOllama(rp.Port),
				func() int {
					if !x.hostOllamaReachable(addr, rp.Port) {
						return 1
					}
					x.say(sayOK, "%s — using host Ollama at http://localhost:%d", role, rp.Port)
					x.forgetShared(sharedContainer("inference"))
					x.record(role, "", "", providedHost, healthEndpoint(role, rp.Driver, fc.plan, exposure{}), rp.Driver)
					x.ensureModels(fmt.Sprintf("http://localhost:%d", rp.Port), fc.plan.OllamaModels)
					return 0
				},
				func() int {
					x.say(sayLog, "No host Ollama detected — starting container...")
					need := portNeed{rp.Port, "Ollama"}
					if !x.portCheck(need) {
						return 1
					}
					volume := x.ollamaVolume(fc.opts)
					// The container is xynolog-ollama whichever role this
					// stack records it under — the process is the same.
					args := ollamaRunArgs(x.exposure(addr), rp, "-v", volume+":/root/.ollama")
					id, ok := x.runDetached(args)
					if !ok {
						x.say(sayFail, "Ollama container failed to start.")
						return 1
					}
					d, ok := x.waitHTTP(role+" (Ollama)", sharedContainer("inference"), health, 30)
					if !ok {
						x.dumpLogs(sharedContainer("inference"), role)
						return 1
					}
					x.say(sayOK, "%s — Ollama container on %s (24 GB memory) %s", role, base, x.dim("("+took(d)+")"))
					x.recordShared(ServiceState{Container: sharedContainer("inference"), ID: id, Image: rp.Image,
						Endpoint: base, Cache: volume, Ports: portNumbers([]portNeed{need})})
					x.servedByShared(role, sharedContainer("inference"), health, rp.Driver)
					x.ensureModels(base, fc.plan.OllamaModels)
					return 0
				})
		})
}

// ollamaRecordedAs: whether the shared Ollama record says it was started
// where this start would publish it (base), under its runtime rt, and on the
// model cache asked for, when one is. No record says nothing, so an Ollama
// running without one is restarted into one.
func ollamaRecordedAs(rec *ServiceState, rt, base, asked string) bool {
	return rec != nil && rec.Runtime == rt && rec.Endpoint == base && (asked == "" || rec.Cache == asked)
}

// cacheClause: the plan note's words for the cache a start asks for.
func cacheClause(asked string) string {
	if asked == "" {
		return ""
	}
	return " on the model cache " + asked
}

// flowGateway: run + host-side health gate + container-gateway reachability
// gate (the sidecars dial addr:port and fatally exit if their first gateway
// fetch fails — host health alone doesn't prove the path they need).
func flowGateway(x executor, fc flowCtx, addr, stage string, otel []string) int {
	port := fc.plan.GatewayPort
	x.banner(startBanner(fc, "Gateway"))
	x.say(sayLog, "http://localhost:%d", port)
	jwt, ok := x.jwtSecret(fc.kb)
	if !ok {
		return 1
	}
	// The gateway's one state mount is its own store, for its supervisor's
	// events log (gatewayArgs). No image stamps it. It mounts neither the
	// Archivist's state tree nor the anchored-text store: no store is mounted
	// by two containers.
	extra, ok := x.stateMountsUnstamped("gateway", fc.kb)
	if !ok {
		return 1
	}
	gatewayClientSecret, ok := x.serviceClientSecret(fc.kb, "gateway")
	if !ok {
		return 1
	}
	bArgs := gatewayArgs(fc.kb.key(), stage, x.exposure(addr), gatewayClientSecret, jwt, fc.plan.Images["gateway"], fc.plan.Memory["gateway"], port, fc.envFor("gateway"), otel, extra...)
	id, ok := x.runDetached(bArgs)
	if !ok {
		x.say(sayFail, "Gateway failed to start.")
		return 1
	}
	x.say(sayLog, "Waiting for gateway health...")
	d, ok := x.waitHTTP("Gateway", roleContainer("gateway", fc.kb.key()), healthEndpoint("gateway", driverXynolog, fc.plan, x.exposure(addr)), 120)
	if !ok {
		x.dumpLogs(roleContainer("gateway", fc.kb.key()), "gateway")
		return 1
	}
	x.say(sayOK, "Gateway healthy %s", x.dim("("+took(d)+")"))
	if !x.gatewayReachable(addr, x.exposure(addr).containersPort("gateway", port, port)) {
		return 1
	}
	x.record("gateway", id, fc.plan.Images["gateway"], providedLauncher, healthEndpoint("gateway", driverXynolog, fc.plan, x.exposure(addr)), driverXynolog)
	return 0
}

func flowSidecar(x executor, fc flowCtx, sc sidecarSpec, addr, stage string, otel []string) int {
	spec := xynologDescriptor(sc.svc)
	x.banner(startBanner(fc, sc.noun))
	// No sidecar mounts a store: the Smelter keeps its anchored text on the
	// Archivist's surface, and the Weaver keeps nothing. Each reads its own
	// configuration document, staged for it, and proves itself with the
	// root's secret for it.
	var args []string
	switch sc.svc {
	case "smelter":
		clientSecret, ok := x.serviceClientSecret(fc.kb, sc.svc)
		if !ok {
			return 1
		}
		vectorsEnv, err := vectorsTokenEnv(fc, sc.svc)
		if err != nil {
			x.say(sayFail, "%v", err)
			return 1
		}
		args = smelterArgs(fc.kb.key(), stage, x.exposure(addr), fc.plan.servicePort(sc.svc), clientSecret, fc.plan.Images[sc.svc], fc.plan.Memory[sc.svc], fc.envFor(sc.svc), otel, vectorsEnv)
	case "weaver":
		clientSecret, ok := x.serviceClientSecret(fc.kb, sc.svc)
		if !ok {
			return 1
		}
		args = weaverArgs(fc.kb.key(), stage, x.exposure(addr), fc.plan.servicePort(sc.svc), clientSecret, fc.plan.Images[sc.svc], fc.plan.Memory[sc.svc], fc.envFor(sc.svc), otel)
	}
	id, ok := x.runDetached(args)
	if !ok {
		x.say(sayFail, "%s failed to start.", sc.label)
		return 1
	}
	d, ok := x.waitHTTP(sc.label, spec.containerName(fc.kb.key()), healthEndpoint(sc.svc, driverXynolog, fc.plan, x.exposure(addr)), 30)
	if !ok {
		x.dumpLogs(spec.containerName(fc.kb.key()), sc.svc)
		return 1
	}
	x.say(sayOK, "%s healthy (http://%s:%d) %s", sc.label, x.exposure(addr).probeHost(sc.svc, spec.ports[0].port), fc.plan.servicePort(sc.svc), x.dim("("+took(d)+")"))
	x.record(sc.svc, id, fc.plan.Images[sc.svc], providedLauncher, healthEndpoint(sc.svc, driverXynolog, fc.plan, x.exposure(addr)), driverXynolog)
	return 0
}

// flowArchivist: the Archivist starts right after the gateway and BEFORE
// the sidecars — it is the ONLY holder of the record (the gateway
// constructs no actors; this service owns event appends, the projection
// rebuild, and the git index, whose single writer it is), so the sidecars'
// boot-time bus requests are answered here and must find the pumps attached.
func flowArchivist(x executor, fc flowCtx, addr, stage string, otel []string) int {
	x.banner(startBanner(fc, "Archivist"))
	// The anchored-text store is the Archivist's alone and no image stamps
	// it; the state tree it stamps, as the projection writer.
	extra, ok := x.stateMountsUnstamped("anchored-text", fc.kb)
	if !ok {
		return 1
	}
	state, ok := x.stateMounts("state", stateStores["state"], fc.plan.Images["archivist"], fc.kb)
	if !ok {
		return 1
	}
	extra = append(extra, state...)
	clientSecret, ok := x.serviceClientSecret(fc.kb, "archivist")
	if !ok {
		return 1
	}
	args := archivistArgs(fc.kb.key(), x.val(fc.kb.dir, "<kb-root>"), stage, x.exposure(addr), fc.plan.servicePort("archivist"), clientSecret, fc.plan.Images["archivist"], fc.plan.Memory["archivist"], fc.envFor("archivist"), otel, extra...)
	id, ok := x.runDetached(args)
	if !ok {
		x.say(sayFail, "Archivist failed to start.")
		return 1
	}
	d, ok := x.waitHTTP("Archivist", roleContainer("archivist", fc.kb.key()), healthEndpoint("archivist", driverXynolog, fc.plan, x.exposure(addr)), 30)
	if !ok {
		x.dumpLogs(roleContainer("archivist", fc.kb.key()), "archivist")
		return 1
	}
	x.say(sayOK, "Archivist healthy (http://%s:%d) %s", x.exposure(addr).probeHost("archivist", xynologDescriptor("archivist").ports[0].port), fc.plan.servicePort("archivist"), x.dim("("+took(d)+")"))
	x.record("archivist", id, fc.plan.Images["archivist"], providedLauncher, healthEndpoint("archivist", driverXynolog, fc.plan, x.exposure(addr)), driverXynolog)
	return 0
}

// flowLibrarian: the Librarian (search, match and gather) starts with the
// core services, BEFORE the sidecars: no sidecar boot path is known to ask
// match:*, but health-after-pumps plus this ordering makes the question moot
// rather than racy. It reads everything and writes nothing durable, and reads
// its own configuration document, staged for it — see librarianArgs.
func flowLibrarian(x executor, fc flowCtx, addr, stage string, otel []string) int {
	x.banner(startBanner(fc, "Librarian"))
	// Its own store, for its supervisor's events log; no image stamps it. It
	// reads the views on the bus, not from the Archivist's state tree.
	state, ok := x.stateMountsUnstamped("librarian", fc.kb)
	if !ok {
		return 1
	}
	clientSecret, ok := x.serviceClientSecret(fc.kb, "librarian")
	if !ok {
		return 1
	}
	vectorsEnv, err := vectorsTokenEnv(fc, "librarian")
	if err != nil {
		x.say(sayFail, "%v", err)
		return 1
	}
	args := librarianArgs(fc.kb.key(), stage, x.exposure(addr), fc.plan.servicePort("librarian"), clientSecret, fc.plan.Images["librarian"], fc.plan.Memory["librarian"], fc.envFor("librarian"), otel, vectorsEnv, state...)
	id, ok := x.runDetached(args)
	if !ok {
		x.say(sayFail, "Librarian failed to start.")
		return 1
	}
	d, ok := x.waitHTTP("Librarian", roleContainer("librarian", fc.kb.key()), healthEndpoint("librarian", driverXynolog, fc.plan, x.exposure(addr)), 30)
	if !ok {
		x.dumpLogs(roleContainer("librarian", fc.kb.key()), "librarian")
		return 1
	}
	x.say(sayOK, "Librarian healthy (http://%s:%d) %s", x.exposure(addr).probeHost("librarian", xynologDescriptor("librarian").ports[0].port), fc.plan.servicePort("librarian"), x.dim("("+took(d)+")"))
	x.record("librarian", id, fc.plan.Images["librarian"], providedLauncher, healthEndpoint("librarian", driverXynolog, fc.plan, x.exposure(addr)), driverXynolog)
	return 0
}

// flowDispatcher: the Dispatcher owns the job queue and answers job:* lifecycle
// commands. It mounts nothing but its configuration document
// (dispatcherdoc.go): its entity-type and tag-schema reads are asked of the
// Archivist over the bus, and its queue is JetStream, which holds no state tree
// here. It dials the gateway for its token and the plane; it is a CONTROL PLANE
// and touches no bytes, so it never reads from the Archivist. Started after the
// Librarian — health-after-pumps makes ordering against other sidecars moot
// rather than racy.
func flowDispatcher(x executor, fc flowCtx, addr, stage string, otel []string) int {
	x.banner(startBanner(fc, "Dispatcher"))
	clientSecret, ok := x.serviceClientSecret(fc.kb, "dispatcher")
	if !ok {
		return 1
	}
	args := dispatcherArgs(fc.kb.key(), stage, x.exposure(addr), fc.plan.servicePort("dispatcher"), clientSecret, fc.plan.Images["dispatcher"], fc.plan.Memory["dispatcher"], fc.envFor("dispatcher"), otel)
	id, ok := x.runDetached(args)
	if !ok {
		x.say(sayFail, "Dispatcher failed to start.")
		return 1
	}
	d, ok := x.waitHTTP("Dispatcher", roleContainer("dispatcher", fc.kb.key()), healthEndpoint("dispatcher", driverXynolog, fc.plan, x.exposure(addr)), 30)
	if !ok {
		x.dumpLogs(roleContainer("dispatcher", fc.kb.key()), "dispatcher")
		return 1
	}
	x.say(sayOK, "Dispatcher healthy (http://%s:%d) %s", x.exposure(addr).probeHost("dispatcher", xynologDescriptor("dispatcher").ports[0].port), fc.plan.servicePort("dispatcher"), x.dim("("+took(d)+")"))
	x.record("dispatcher", id, fc.plan.Images["dispatcher"], providedLauncher, healthEndpoint("dispatcher", driverXynolog, fc.plan, x.exposure(addr)), driverXynolog)
	return 0
}

// flowServices: `start --service` and `start --group` — each service the start
// runs, in start order, as a start of it alone runs it. The refusals that touch
// no container come first, for every one of them, so a start refused leaves
// what runs as it was.
func flowServices(x executor, fc flowCtx) int {
	fc, ok := withDaemonCredentials(x, fc)
	if !ok {
		return 1
	}
	var images []string
	for _, m := range fc.opts.starts {
		if isConfigConsumer(m.role) || m.role == "worker" && len(fc.plan.Workers.runs) > 0 {
			images = append(images, m.role)
		}
	}
	// An image of Xynolog's, a stack service's or the workers', is verified
	// before its container is touched, so a refusal leaves the running one as
	// it was.
	if len(images) > 0 && !verifyStackImages(x, fc, images) {
		return 1
	}
	for _, m := range fc.opts.starts {
		if m.because != "" {
			x.say(sayLog, "%s starts too: the %s needs it", m.role, m.because)
			x.note("%s starts too: the %s needs it", m.role, m.because)
		}
		if code := flowService(x, fc, m); code != 0 {
			return code
		}
	}
	return 0
}

// flowService: one service of a start of some — the no-op presence gate, the
// service's own teardown/ports/pull, secret rejoin + OTel detection + fresh
// staging for config consumers, then the service's launch and gate. The
// shared issuer is restarted when the start names it, and kept when it only
// starts because something needs it.
func flowService(x executor, fc flowCtx, m groupMember) int {
	svc := m.role
	if rp, nothing := nothingToLaunch(fc.plan, svc); nothing {
		if rp.Presence == presenceExternal {
			at := net.JoinHostPort(rp.Address, strconv.Itoa(rp.Port))
			x.say(sayWarn, "%s is externally provided per %s (%s); nothing to launch.", svc, roleDocument(fc.stack, svc), at)
			x.note("%s: externally provided at %s — verify reachability, launch nothing", svc, at)
			return 0
		}
		x.say(sayWarn, "%s is not referenced by the knowledge base's documents; nothing to launch.", svc)
		x.note("%s: not referenced by the documents — nothing to launch", svc)
		return 0
	}

	// The machine's containers are handled entirely by their own flows (their
	// own stop, ports and run) — and their ports must NEVER enter the STACK's
	// recorded claims: stop verifies stack-port release while the machine's
	// containers deliberately keep running on theirs.
	if !contains(sharedRoles, svc) && fc.plan.Roles[svc].Presence != presenceShared {
		ports := servicePortNeeds(svc, fc.plan, fc.browser, x.exposure(""))
		if x.stopRm(roleContainer(svc, fc.kb.key())) {
			x.say(sayLog, "Removed prior %s container", svc)
			x.settle(portNumbers(ports)...)
		}
		if !x.portChecks(ports) {
			return 1
		}
		x.recordPorts(ports)
	}

	addr := ""
	if serviceNeedsAddr(svc, x.exposure("")) {
		var ok bool
		if addr, ok = x.resolveAddr(); !ok {
			return 1
		}
		x.say(sayLog, "Host address: %s", x.dim(addr))
	}

	if isConfigConsumer(svc) {
		if img := fc.plan.Images[svc]; !locallyBuilt(img) && !x.pull(img) {
			return 1
		}
	}

	var otel []string
	if isConfigConsumer(svc) {
		otel = x.otelDetect(addr)
	}
	stage := ""
	if isConfigConsumer(svc) {
		var ok bool
		if stage, ok = x.stageOne(svc, fc, addr); !ok {
			return 1
		}
	}

	switch svc {
	case "collector":
		if code := flowCollector(x, fc, addr); code != 0 {
			return code
		}
	case "metrics":
		if code := flowMetrics(x, fc, addr); code != 0 {
			return code
		}
	case "traces":
		if code := flowTraces(x, fc, addr); code != 0 {
			return code
		}
	case "graph", "messaging":
		// The same flow a full start walks — one implementation, so a
		// dependency started alone cannot differ from one started with the
		// stack.
		if code := flowDepRole(x, svc, fc, addr); code != 0 {
			return code
		}
	case "vectors":
		// The machine's Qdrant is restarted when the start names it alone, and
		// kept when it starts because something, or the knowledge base's
		// group, needs it: it serves every knowledge base naming it.
		if code := flowVectors(x, fc, addr, m.because == "" && fc.opts.group.name == ""); code != 0 {
			return code
		}
	case "identity-store":
		// The launcher runs one only for the shared issuer (nothingToLaunch):
		// its PostgreSQL alone, while its Keycloak goes on, as `--service
		// identity` restarts the Keycloak alone.
		if code, _ := flowIssuerStore(x, fc, addr, m.because == ""); code != 0 {
			return code
		}
	case "identity":
		password, ok := x.identityAdminPassword()
		if !ok {
			return 1
		}
		if code := flowIssuerServer(x, fc, addr, password, m.because == ""); code != 0 {
			return code
		}
		if code := flowRealm(x, fc, addr, password); code != 0 {
			return code
		}
	case "inference":
		if code := flowInferenceRole(x, fc, addr); code != 0 {
			return code
		}
	case "embedding":
		// An external role has nothing to start — the same reason `--service
		// embedding` still verifies and reports: status is the whole of what
		// the launcher can do for it.
		if code := flowDepRole(x, "embedding", fc, addr); code != 0 {
			return code
		}
	case "gateway":
		if code := flowGateway(x, fc, addr, stage, otel); code != 0 {
			return code
		}
	case "archivist":
		if code := flowArchivist(x, fc, addr, stage, otel); code != 0 {
			return code
		}
	case "librarian":
		if code := flowLibrarian(x, fc, addr, stage, otel); code != 0 {
			return code
		}
	case "dispatcher":
		if code := flowDispatcher(x, fc, addr, stage, otel); code != 0 {
			return code
		}
	case "worker":
		if fc.plan.Workers.asked.turn == turnOff {
			// It stops working here, and its account is locked whether or not
			// the first went well.
			stopped := flowWorkers(x, fc, addr, x.otelDetect(addr))
			if code := flowAccounts(x, fc, addr); code != 0 {
				return code
			}
			if stopped != 0 {
				return stopped
			}
			break
		}
		// A worker works where its account lets it in, so the realm's accounts
		// come first: made, unlocked or locked as the workers are now.
		if code := flowAccounts(x, fc, addr); code != 0 {
			return code
		}
		if code := flowWorkers(x, fc, addr, x.otelDetect(addr)); code != 0 {
			return code
		}
	case "smelter", "weaver":
		for _, sc := range sidecarSpecs {
			if sc.svc == svc {
				if code := flowSidecar(x, fc, sc, addr, stage, otel); code != 0 {
					return code
				}
			}
		}
	case "browser":
		// Explicit --service browser is the one deliberate restart:
		// forceRestart bypasses keep-if-current.
		if code := flowBrowser(x, addr, fc.browser, true); code != 0 {
			return code
		}
	}
	return 0
}

// nothingToLaunch: whether `start --service svc` is a no-op — a dependency the
// documents hand to somebody else, or do not reference. ONE decider for the
// flow's gate and the summary that follows it. Never one of Xynolog's own
// services: a start of workers that would run none is refused before anything
// runs (workersPlan.errNoWorker), not passed over.
func nothingToLaunch(plan *launchPlan, svc string) (rolePlan, bool) {
	if plan == nil {
		return rolePlan{}, false
	}
	rp, planned := plan.Roles[svc]
	if !planned || rp.Driver == driverXynolog {
		return rolePlan{}, false
	}
	return rp, rp.Presence == presenceExternal || rp.Presence == presenceAbsent
}

// servicePortNeeds: one service's must-be-free ports. Claims follow the
// plan for config-owned ports (dependency roles, gateway), and the Browser's
// document for its port, and each worker its own; the static role table covers only the launcher-fiat
// ports (sidecars, traces), where the plan publishes them. A port a person and
// the containers both dial claims its containers' side too (e).
func servicePortNeeds(svc string, plan *launchPlan, browser browserDocument, e exposure) []portNeed {
	ports := plan.portNeeds(svc)
	switch {
	case svc == "browser":
		need := portNeed{browser.spec.Port, "Browser"}
		ports = append([]portNeed{need}, e.containersSideNeed("browser", need, xynologDescriptor("browser").defaultPort)...)
	case svc == "gateway" && plan != nil:
		gateway := portNeed{plan.GatewayPort, "Gateway"}
		ports = append([]portNeed{gateway}, e.containersSideNeed("gateway", gateway, plan.GatewayPort)...)
	case svc == "worker" && plan != nil:
		ports = plan.Workers.needs
	case plan != nil:
		if needs := rolePortNeeds(plan, svc, e); needs != nil {
			ports = needs
		}
	}
	return ports
}

// portNumbers strips a port-need list to bare numbers, for settle.
func portNumbers(needs []portNeed) []int {
	out := make([]int, 0, len(needs))
	for _, n := range needs {
		out = append(out, n.port)
	}
	return out
}
