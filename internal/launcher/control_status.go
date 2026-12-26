package launcher

// control_status.go — what xynolog status reports, as the control API states
// it: the same rows the report prints (readRow, issuerServerRow,
// machineServedRow), read once and stated as data.

import (
	"net/url"
	"strings"
	"time"

	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"
)

// statusSnapshot: each knowledge base of views and of codespaces, and the
// services they share.
func statusSnapshot(ss *StackSet, answers *runtimeAnswers, views []stackView, cwd kbRoot, codespaces []*StackState) api.StatusSnapshotResult {
	published := publishedKBs(ss)
	tokens := LoadTokens()
	out := api.StatusSnapshotResult{KnowledgeBases: []api.KnowledgeBaseStatus{}, Shared: sharedStatuses(views, ss, answers)}
	for _, v := range views {
		if v.st == nil && v.key == "" {
			continue // no knowledge base: only the shared services are asked of
		}
		out.KnowledgeBases = append(out.KnowledgeBases, knowledgeBaseStatus(v, ss, cwd, published, tokens))
	}
	for _, c := range codespaces {
		out.KnowledgeBases = append(out.KnowledgeBases, codespaceStatus(c, codespaceStack(ss, c.Codespace.Repo) != nil, published, tokens))
	}
	return out
}

// knowledgeBaseStatus: v's knowledge base, and each of its own services, group
// by group, then the issuer it signs in at. A view no stack is recorded for is
// cwd's, discovered by its containers' names.
func knowledgeBaseStatus(v stackView, ss *StackSet, cwd kbRoot, published []publishedKB, tokens map[string]xynolog.SignIn) api.KnowledgeBaseStatus {
	kb := api.KnowledgeBaseStatus{Name: v.name, Key: v.key, Recorded: v.st != nil,
		Placement: api.KbPlacementLocal, Services: []api.ServiceStatus{}}
	st := v.st
	root := cwd.dir
	if st != nil {
		root = st.KBRoot
	}
	kb.Root = stated(root)
	kb.StartsUnder = stated(api.Runtime(startRuntime(ss, v.key)))
	if root != "" {
		ident, err := readKBIdentity(root)
		if err != nil {
			kb.IdentityError = stated(err.Error())
		}
		if ident != nil {
			kb.Did, kb.SiteName = stated(ident.didWeb()), stated(ident.SiteName)
		}
	}
	if st != nil {
		// The record's identity is what was started.
		kb.Did = stated(st.KBDid)
		kb.Runtime = stated(api.Runtime(st.Runtime))
		if base, err := GatewayBase(st); err == nil {
			kb.Gateway = &base
		}
		if ref, configured, err := storeSettingFor(v.key); err == nil {
			kb.SecretStore = stated(custodyStoreNamed(v.key, ref, configured).describe())
		}
		kb.Lan = stated(st.LanAddr)
		_, kb.Starting = startInProgress(v.key)
		kb.Session = sessionOf(StackKey(st), kb.Gateway, tokens)
		kb.Kb = publishedEntry(published, st)
	}

	healthy := true
	for _, g := range serviceGroups {
		if g.shared() {
			continue
		}
		for _, role := range g.roles {
			r := readRow(v, role, ss.Shared)
			healthy = healthy && (!r.counted("") || r.healthy)
			kb.Services = append(kb.Services, serviceStatus(r, g.name, r.counted(""), nil))
		}
	}
	issuer := readRow(v, "identity", ss.Shared)
	healthy = healthy && (!issuer.counted("") || issuer.healthy)
	signsIn := serviceStatus(issuer, groupOf("identity"), issuer.counted(""), nil)
	if issuer.rec != nil && issuer.rec.Provided == providedShared {
		signsIn.Realm = stated(keycloakRealm(issuerPath(issuer.probe)))
	}
	kb.Services = append(kb.Services, signsIn)
	kb.Healthy = healthy
	if st != nil && !st.KBDid.IsZero() {
		kb.Workload = workloadStatus(v, st.KBDid.String(), kb.Services, collectorReadout(v.at))
	}
	return kb
}

// workloadStatus: the same knowledge-base-scoped Collector readings
// xynolog status prints under Gateway and Dispatcher. Missing Prometheus
// series stay absent; a scrape that has not reported is not a zero.
func workloadStatus(v stackView, did string, services []api.ServiceStatus, readout *lazyBody) *api.WorkloadStatus {
	hasGateway := serviceHealthy(services, "gateway")
	hasDispatcher := serviceHealthy(services, "dispatcher")
	if !hasGateway && !hasDispatcher {
		return nil
	}
	body := readout.get()
	var out api.WorkloadStatus
	if hasGateway {
		if claims, capacity, ok := ledgerOccupancy(body, did); ok {
			out.Ledger = &api.WorkloadStatusLedger{Claims: claims, Capacity: capacity}
		}
	}
	if hasDispatcher {
		pending, running, ok := queueDepth(body, did)
		if ok {
			queue := &api.WorkloadStatusQueue{Pending: pending, Running: running}
			if completed, failed, found := jobsConcluded(body, did); found {
				queue.Completed = &completed
				queue.Failed = &failed
			}
			out.Queue = queue
		}
	}
	if out.Ledger == nil && out.Queue == nil {
		return nil
	}
	return &out
}

func serviceHealthy(services []api.ServiceStatus, role string) bool {
	for _, service := range services {
		if service.Role == api.ServiceRole(role) {
			return service.Healthy
		}
	}
	return false
}

// codespaceStatus: a codespace's knowledge base, as this machine reaches it
// through its forward. Its services are its own launcher's to report.
func codespaceStatus(c *StackState, recorded bool, published []publishedKB, tokens map[string]xynolog.SignIn) api.KnowledgeBaseStatus {
	repo := c.Codespace.Repo
	kb := api.KnowledgeBaseStatus{Name: repo, Key: StackKey(c), Recorded: recorded,
		Placement: api.KbPlacementCodespace, Repo: &repo, Did: stated(c.KBDid), Services: []api.ServiceStatus{}}
	if base, err := CodespaceBase(c); err == nil {
		kb.Gateway = &base
		kb.Healthy = httpOK(base + "/api/health")
	}
	kb.Session = sessionOf(StackKey(c), kb.Gateway, tokens)
	kb.Kb = publishedEntry(published, c)
	return kb
}

// publishedEntry: st's entry among published, nil when it has none.
func publishedEntry(published []publishedKB, st *StackState) *api.DiscoveredKB {
	for _, p := range published {
		if p.stack == st {
			kb := p.kb
			return &kb
		}
	}
	return nil
}

// publishedKB: a knowledge base at its address on this machine, as status
// states it, and the stack it is of.
type publishedKB struct {
	stack *StackState
	kb    api.DiscoveredKB
}

// publishedKBs: the knowledge bases of ss that have an address on this
// machine and an identity, each with the stack it is of. Endpoints and
// identity only, never a secret or credential.
func publishedKBs(ss *StackSet) []publishedKB {
	opt := func(v string) *string {
		if v == "" {
			return nil
		}
		return &v
	}
	// AT MOST ONE ENTRY PER ADDRESS. An entry is a promise about what lives at
	// a `host:port`, and only one process can bind a port — so two entries
	// claiming one address means at most one promise is true. A consumer
	// cannot repair that from the outside: it has an address, and an address
	// cannot say which KB is which. With two entries claiming
	// localhost:4000, it would show the user's own KB under the other repo's
	// name.
	//
	// The local stacks are published first and win their addresses: each
	// `start` verified its port was free, refused one another local stack
	// claims, and its containers bound it, which is the strongest claim
	// available here. A codespace forward must then prove it still exists.
	// `did` is REQUIRED in the schema, so an entry without one cannot be
	// published at all. `start` refuses a KB that declares no site.domain,
	// which is where a user gets a fix-it they can act on; these guards are
	// the last resort that keeps an answer its schema refuses from being
	// built if a record without one is in the set.
	claimed := map[int]bool{}
	var kbs []publishedKB
	roots := loadRoots().Roots
	for _, st := range localStacks(ss) {
		if st.KBDid.IsZero() {
			continue
		}
		e := api.DiscoveredKB{Host: "localhost", Port: 4000, Placement: api.KbPlacementLocal,
			Did: st.KBDid, ManagedBy: "xynolog-launcher"}
		// The gateway endpoint carries the real port when the config moved it.
		if b, ok := st.Services["gateway"]; ok {
			if p := portFromEndpoint(b.Endpoint); p != 0 {
				e.Port = p
			}
		}
		if claimed[e.Port] {
			continue // a stale record of a port another local stack holds
		}
		// The site name the start recorded on the root's row, as the did is
		// the one it recorded on the stack: what was started, not what the
		// tree says now.
		for _, r := range roots {
			if r.Path == st.KBRoot && r.SiteName != "" {
				e.SiteName = opt(r.SiteName)
			}
		}
		claimed[e.Port] = true
		kbs = append(kbs, publishedKB{stack: st, kb: e})
	}
	for _, c := range codespaceStacks(ss) {
		if c.Codespace.ForwardPort == 0 {
			continue // no local endpoint to offer
		}
		if c.KBDid.IsZero() {
			// A remote KB the launcher cannot identify. Unlike the local case
			// there is no config here to fix, so this cannot be a refusal and
			// the entry is dropped. Whether a start should warn about it, or
			// refuse after all, is an open question.
			continue
		}
		// A forward that is not running is an address nothing answers.
		// dropCollidingForwards zeroes the PID when it kills a forward the
		// local stack needs but KEEPS the port, so the record that resolved a
		// collision is exactly the one that must not be republished as live.
		// forwardProcAlive, not forwardAlive: the question is whether OUR
		// forward still exists, and dialing the port would answer "yes" for
		// whoever else took it — the confusion this whole rule exists to end.
		if !forwardProcAlive(c.Codespace.ForwardPID) {
			continue
		}
		if claimed[c.Codespace.ForwardPort] {
			continue // someone with a better claim already published it
		}
		claimed[c.Codespace.ForwardPort] = true
		kbs = append(kbs, publishedKB{stack: c, kb: api.DiscoveredKB{
			Host: "localhost", Port: c.Codespace.ForwardPort, Placement: api.KbPlacementCodespace,
			Repo: opt(c.Codespace.Repo), Did: c.KBDid, ManagedBy: "xynolog-launcher",
		}})
	}
	return kbs
}

// portFromEndpoint digs the port out of a recorded health endpoint
// (http://localhost:4000/api/health, tcp:localhost:5432).
func portFromEndpoint(ep string) int {
	ep = strings.TrimPrefix(ep, "http://")
	ep = strings.TrimPrefix(ep, "https://")
	ep = strings.TrimPrefix(ep, "tcp:")
	if i := strings.IndexByte(ep, '/'); i >= 0 {
		ep = ep[:i]
	}
	if i := strings.LastIndexByte(ep, ':'); i >= 0 {
		n := 0
		for _, r := range ep[i+1:] {
			if r < '0' || r > '9' {
				return 0
			}
			n = n*10 + int(r-'0')
		}
		return n
	}
	return 0
}

// sessionOf: the launcher's stored sign-in for the stack key, as the gateway
// at base judges its token; unverified when there is no base to ask.
func sessionOf(key string, base *string, tokens map[string]xynolog.SignIn) *api.Session {
	held, ok := tokens[key]
	if !ok {
		return &api.Session{State: api.SessionStateNone}
	}
	state := api.SessionStateUnverified
	if base != nil {
		state = storedTokenState(*base, held.Token)
	}
	return &api.Session{State: state, Email: stated(held.Email)}
}

// sharedStatuses: the services the knowledge bases of views share, group by
// group, each once, then each the machine serves for the knowledge bases that
// name it. A shared container that runs no role of this launcher's
// (unplacedShared) is no service the API names, so only the printed report
// shows it.
func sharedStatuses(views []stackView, ss *StackSet, answers *runtimeAnswers) []api.ServiceStatus {
	out := []api.ServiceStatus{}
	for _, g := range serviceGroups {
		if !g.shared() {
			continue
		}
		for _, role := range g.roles {
			if role == "identity" {
				r, serves := issuerServerRow(ss, answers, views)
				out = append(out, serviceStatus(r, g.name, len(serves) > 0, serves))
				continue
			}
			rows, unconfigured := sharedRowsOf(role, views, ss)
			if len(rows) == 0 && unconfigured != nil {
				out = append(out, serviceStatus(*unconfigured, g.name, false, nil))
			}
			for _, s := range rows {
				var serves []string
				for _, v := range s.views {
					if v.name != "" {
						serves = append(serves, v.name)
					}
				}
				out = append(out, serviceStatus(s.row, g.name, s.row.counted(""), serves))
			}
		}
	}
	for _, role := range machineServedRoles {
		r, serves := machineServedRow(ss, answers, views, role)
		if len(serves) == 0 && r.rec == nil {
			continue
		}
		out = append(out, serviceStatus(r, groupOf(role), len(serves) > 0, serves))
	}
	return out
}

// groupOf: the group role belongs to.
func groupOf(role string) api.ServiceGroup {
	for _, g := range serviceGroups {
		if contains(g.roles, role) {
			return g.name
		}
	}
	panic(role + " belongs to no group of serviceGroups")
}

// serviceStatus: r, a row of group, as the control API states a service.
// counted: whether its health is its knowledge base's; serves: the knowledge
// bases a shared service serves.
func serviceStatus(r statusRow, group api.ServiceGroup, counted bool, serves []string) api.ServiceStatus {
	s := api.ServiceStatus{Role: api.ServiceRole(r.role), Group: group, Product: stated(r.product), Healthy: r.healthy, Counted: counted, Serves: listed(serves)}
	if r.unconfigured {
		s.State = "not-configured"
		return s
	}
	if r.rt != "—" {
		s.RunsOn = stated(r.rt)
	}
	switch {
	case r.unknown:
		s.State = api.ServiceStatusStateUnknown
	case r.word == "running" || r.word == "reachable" || r.word == "unreachable" || r.word == "absent":
		s.State = api.ServiceStatusState(r.word)
	default:
		s.State = "stopped"
		s.ContainerState = stated(r.word)
	}
	if s.State == api.ServiceStatusStateRunning || s.State == api.ServiceStatusStateStopped {
		s.Container = containerOf(r)
	}
	s.Probe = stated(r.probe)
	s.Page = pageOf(r)
	return s
}

// containerOf: the container r's service runs in, as the launcher recorded it
// when it started it; nil with no record of one. A record with no image is of
// a service whose container a start has replaced (forgetContainer), and one
// with no memory was written by an earlier launcher.
func containerOf(r statusRow) *api.ServiceContainer {
	c := r.container
	if c == nil || c.Image == "" || c.Memory == "" {
		return nil
	}
	return &api.ServiceContainer{Name: c.Container, Image: api.Image(c.Image),
		Memory: api.MemoryLimit(c.Memory), StartedAt: c.StartedAt.UTC().Format(time.RFC3339)}
}

// pageOf: the page a person opens of r's service — its descriptor's page, on
// the port its health is asked at — when it has one and it answers.
func pageOf(r statusRow) *string {
	driver := probeDriver(r.role)
	if r.rec != nil && r.rec.Driver != "" {
		driver = r.rec.Driver
	}
	page := descriptorFor(r.role, driver).page
	if page == "" || !r.healthy || !strings.HasPrefix(r.probe, "http") {
		return nil
	}
	at, err := url.Parse(r.probe)
	if err != nil {
		return nil
	}
	at.Path, at.RawQuery = page, ""
	return stated(at.String())
}
