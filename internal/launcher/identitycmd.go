package launcher

// identitycmd.go — `xynolog identity sync`, `workers`, `grant` and `revoke`,
// the operator-facing half of identitysync.go and identitygrant.go, and the
// control API's methods that do the last three.
//
// Resolution mirrors `start`'s exactly, and deliberately: each must change the
// realm THIS root would create, and sync reconciles it against the credentials
// THIS root would inject. Deriving either differently is how a repair produces
// a realm that still does not match the next start.

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"

	"github.com/xynolog/cli/internal/launcher/stack"
)

const identityUsage = `Usage: xynolog identity sync [--root <path>] [--config <name>]
       xynolog identity workers [--root <path>] [--config <name>]
       xynolog identity grant <name> --key <file> [--root <path>] [--config <name>]
       xynolog identity revoke <name> [--root <path>] [--config <name>]

sync
  Reconcile a running realm against what this knowledge base needs. A realm is
  created by its FIRST start and never again, so one that predates a change
  goes on as it was made until it is reconciled:

    the accounts of the services, of this machine's workers, and of every
    worker let in by ` + "`identity grant`" + `: a client the realm lacks is created,
    and each token comes to say what it must. A service's carries the
    services' role, a worker's carries its own role alone and what the worker
    is called. The account of a worker of this machine's holds that worker's
    key, and is locked where the worker is off (` + "`xynolog worker list`" + `).

    the loopback redirect URIs and web origins that let the Browser move port,
    the implicit flow (off), and the access-token lifetime.

  Every ` + "`xynolog start`" + ` does the first by itself. The second is this
  command's alone.

  It reconciles CONFIGURATION ONLY: no secret is touched, no client is deleted,
  and no person's account is read or changed, so it is safe to run against a
  realm with real users. It is idempotent — run it again to confirm it worked.
  A token already issued says what it said until it expires, within the realm's
  access-token lifetime.

workers
  The workers other people run that this knowledge base lets in: what each is
  called here, the identity it acts under, and whether its account is locked.
  This machine's own are ` + "`xynolog worker list`" + `'s.

grant
  Let in a worker someone else runs, by its key: the public half that
  ` + "`xynolog worker key`" + ` prints on the worker's machine, as a JWK Set or
  a PEM, in <file>. <name> is what the worker is called here: one to forty
  lowercase letters, digits and inner hyphens. It creates one client,
  xynolog-worker-<name>, that proves itself with that key and carries a worker's
  role, and prints what the worker's owner needs: this knowledge base's domain,
  its client id, and where the gateway is, which names the issuer to sign in
  at, and the one ` + "`xynolog worker kb add`" + ` line that adds this knowledge base
  to their worker. None is secret. Granting the same key again changes nothing;
  another key under the same name replaces the old on the same client, so the
  worker keeps its account. A name one of this machine's own workers has is
  refused, unless the key is that worker's own.

revoke
  Delete the client granted as <name>, and no other. The worker's next sign-in
  is refused; a token it already holds stays good until it expires, within the
  realm's access-token lifetime. One of this machine's own workers is switched
  off instead: ` + "`xynolog worker kb remove`" + `.

Each needs Keycloak's bootstrap admin password, the same one ` + "`xynolog start`" + `
reports: $KC_BOOTSTRAP_ADMIN_PASSWORD, else the value persisted for this root.
None will generate one — a fresh password cannot open the realm an existing
database already holds.
`

func Identity(args []string) int {
	u := NewUI(false)
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Print(identityUsage)
		if len(args) == 0 {
			return 1
		}
		return 0
	}
	switch args[0] {
	case "sync":
		return identitySync(u, args[1:])
	case "workers":
		return identityWorkers(u, args[1:])
	case "grant":
		return identityGrant(u, args[1:])
	case "revoke":
		return identityRevoke(u, args[1:])
	}
	u.Fail("Unknown identity subcommand: %s", args[0])
	fmt.Fprint(os.Stderr, identityUsage)
	return 1
}

// adminRealm: the realm a root's launcher-run Keycloak holds, resolved as
// `start` resolves it, and what administering it takes.
type adminRealm struct {
	kb        kbRoot
	st        *stack.Stack
	rp        rolePlan
	realm     string
	base      string // Keycloak's root, as this machine reaches it
	adminPass string
}

// openAdminRealm resolves the realm of the knowledge base rootArg names, "" for
// the one this command stands in, on the config named, "" for the one its stack
// runs, else the one it would start on. elsewhere is what to do instead when the
// identity role is not launcher-run: its realm is somebody else's, and not this
// command's to change.
func openAdminRealm(u *UI, rootArg, configName, elsewhere string) (adminRealm, bool) {
	// Each reads the running stack for the config it started with; an
	// unreadable record would quietly substitute this root's sticky
	// preference, and change the realm of a config nothing runs.
	if LoadStackSet().refuseUnreadable(u) {
		return adminRealm{}, false
	}
	var root string
	var ident *kbIdentity
	var err error
	if rootArg != "" {
		root, ident, err = resolveRootArg(rootArg)
	} else {
		root, _, ident, err = resolveKBRoot()
	}
	if err != nil {
		refuseRoot(u, err)
		if !projectFileRefused(err) {
			fmt.Fprintln(os.Stderr, "  cd into a KB clone, or set XYNOLOG_ROOT / pass --root.")
		}
		return adminRealm{}, false
	}
	kb := kbRoot{dir: root, ident: ident}
	if err := os.Chdir(root); err != nil {
		u.Fail("Cannot enter KB root %s: %v", root, err)
		return adminRealm{}, false
	}

	// The RUNNING stack's config, else the sticky one: changing the realm of a
	// config the operator does not actually start with would change the wrong
	// realm — and asking only the sticky preference blocks the ordinary case,
	// since a bare `xynolog start` records no preference at all.
	if configName == "" {
		if rec := configForRealm(root); rec != "" {
			configName = rec
			u.Log("Config: %s", u.Dim(configName+" (the running stack's; override with --config)"))
		} else {
			u.Fail("Cannot tell which config this knowledge base runs, and none given — pass --config <name>.")
			return adminRealm{}, false
		}
	}
	st, err := stack.Load(root, configName)
	if err != nil {
		u.Fail("%v", err)
		return adminRealm{}, false
	}
	issuer, ok := issuerOf(u, st, true)
	if !ok {
		return adminRealm{}, false
	}
	vectors, ok := vectorStoreOf(u, st, true)
	if !ok {
		return adminRealm{}, false
	}
	plan, err := derivePlan(st, issuer, vectors, kb.key(), portBlockOf(root), nil)
	if err != nil {
		u.Fail("%v", err)
		return adminRealm{}, false
	}

	rp, ok := plan.Roles["identity"]
	if !ok || rp.Issuer == "" {
		u.Fail("This config declares no identity role, so there is no realm to change.")
		return adminRealm{}, false
	}
	if !mayConfigure(rp) {
		u.Fail("The identity role is not launcher-run, so its realm is not ours to change.")
		fmt.Fprintln(os.Stderr, "  "+elsewhere)
		return adminRealm{}, false
	}

	base, adminPass, source, ok := sharedKeycloakAdmin(u, LoadStackSet())
	if !ok {
		return adminRealm{}, false
	}
	u.Log("Keycloak admin password: %s", u.Dim(source))

	return adminRealm{
		kb:        kb,
		st:        st,
		rp:        rp,
		realm:     keycloakRealm(issuerPath(rp.Issuer)),
		base:      base,
		adminPass: adminPass,
	}, true
}

func identitySync(u *UI, args []string) int {
	var f identityFlags
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--root":
			if !flagValue(u, args, &i, &f.root) {
				return 1
			}
		case "--config":
			if !flagValue(u, args, &i, &f.config) {
				return 1
			}
		case "--help", "-h":
			fmt.Print(identityUsage)
			return 0
		default:
			u.Fail("Unknown argument: %s", args[i])
			return 1
		}
	}
	r, ok := openAdminRealm(u, f.root, f.config, "Create one client per service at your own issuer — see the AUTHENTICATION docs for the claims each needs.")
	if !ok {
		return 1
	}
	// The origins sync writes are the Browser's, at the port its document
	// names: where it runs, or where the next start runs it.
	browser, ok := readBrowserDocument(u, false)
	if !ok {
		return 1
	}
	pool, ok := readWorkerPoolDocument(u, false)
	if !ok {
		return 1
	}
	workers, err := workersAt(r.kb, r.st, pool, startedBefore(r.kb.dir), workerAsked{})
	if err != nil {
		refuseWorkers(u, err)
		return 1
	}
	accounts, ok := realmAccountsOf(&liveExec{u: u}, r.kb, workers)
	if !ok {
		return 1
	}
	u.Log("Reconciling realm %s at %s", u.Bold(r.realm), r.base)

	rep, err := syncRealm(r.base, r.realm, keycloakAdminUser, r.adminPass,
		r.kb.ident.resource(), r.rp.AccessTokenLifespan, browser.spec.Port, accounts)
	if err != nil {
		failAccounts(u, "Reconciling realm "+r.realm, err)
		return 1
	}
	if _, err := changeWorkerState(func(s *workerState) error {
		accounts.keepRegistered(s)
		return nil
	}); err != nil {
		u.Fail("Keeping which key each worker has at this realm: %v", err)
		return 1
	}

	for _, id := range rep.created {
		u.Log("  created %s", u.Bold(id))
	}
	for _, change := range rep.updated {
		u.Log("  updated %s", u.Bold(change))
	}
	if len(rep.created) == 0 && len(rep.updated) == 0 {
		u.Ok("identity — realm matches this knowledge base (%d clients checked)", len(rep.present))
		return 0
	}
	u.Ok("identity — %d created, %d updated, %d already correct",
		len(rep.created), len(rep.updated), len(rep.present))
	fmt.Fprintf(os.Stderr, "  A token already issued says what it said until it expires, within %d seconds.\n", r.rp.AccessTokenLifespan)
	fmt.Fprintln(os.Stderr, "  If a start was refused, run `xynolog start` again.")
	return 0
}

// admin signs in as the realm's bootstrap admin.
func (r adminRealm) admin(u *UI) (token string, ok bool) {
	token, err := adminToken(r.base, keycloakAdminUser, r.adminPass)
	if err != nil {
		u.Fail("%v", err)
		return "", false
	}
	return token, true
}

// control: w as the control API states a worker somebody else runs.
func (r adminRealm) control(w realmWorker) (api.IdentityWorker, error) {
	did, err := xynolog.AgentDid(r.kb.ident.domain(), w.subject)
	if err != nil {
		return api.IdentityWorker{}, err
	}
	return api.IdentityWorker{Name: api.WorkerName(w.name), Identity: did.String(), Enabled: w.enabled}, nil
}

// others: the workers other people run that r lets in, by name.
func (r adminRealm) others(u *UI, token string) (api.IdentityWorkersListResult, bool) {
	out := api.IdentityWorkersListResult{Workers: []api.IdentityWorker{}}
	workers, err := otherWorkers(u, r.base, r.realm, token, r.kb.ident.domain())
	if err != nil {
		u.Fail("%v", err)
		return out, false
	}
	for _, w := range workers {
		worker, err := r.control(w)
		if err != nil {
			u.Fail("%v", err)
			return out, false
		}
		out.Workers = append(out.Workers, worker)
	}
	return out, true
}

// listOtherWorkers: the workers other people run that the knowledge base lets
// in. The command and identity.workers.list are this.
func listOtherWorkers(u *UI, root, config string) (api.IdentityWorkersListResult, bool) {
	r, ok := openAdminRealm(u, root, config, "The workers let in are clients at your own issuer: look there.")
	if !ok {
		return api.IdentityWorkersListResult{}, false
	}
	token, ok := r.admin(u)
	if !ok {
		return api.IdentityWorkersListResult{}, false
	}
	return r.others(u, token)
}

// identityFlags: the root and the config an identity subcommand's options name,
// and its other arguments.
type identityFlags struct {
	root, config, key string
	positional        []string
}

func identityWorkers(u *UI, args []string) int {
	var f identityFlags
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--root":
			if !flagValue(u, args, &i, &f.root) {
				return 1
			}
		case "--config":
			if !flagValue(u, args, &i, &f.config) {
				return 1
			}
		case "--help", "-h":
			fmt.Print(identityUsage)
			return 0
		default:
			u.Fail("Unknown argument: %s", args[i])
			return 1
		}
	}
	list, ok := listOtherWorkers(u, f.root, f.config)
	if !ok {
		return 1
	}
	if len(list.Workers) == 0 {
		fmt.Fprintln(os.Stderr, "This knowledge base lets in no worker that somebody else runs (xynolog identity grant).")
		return 0
	}
	for _, w := range list.Workers {
		locked := ""
		if !w.Enabled {
			locked = "  (locked)"
		}
		fmt.Printf("%s%s\n  %s\n", w.Name, locked, w.Identity)
	}
	return 0
}

// flagValue reads the value after args[*i] into value, and steps past it.
func flagValue(u *UI, args []string, i *int, value *string) bool {
	if *i+1 >= len(args) {
		u.Fail("Missing value for %s", args[*i])
		return false
	}
	*i++
	*value = args[*i]
	return true
}

// grantOtherWorker lets in, as name, the worker whose key's public half key
// holds; where says what holds it. The command and identity.workers.grant are
// this.
func grantOtherWorker(u *UI, root, config, name, where string, key []byte) (api.IdentityWorkersGrantResult, syncReport, bool) {
	var none api.IdentityWorkersGrantResult
	if !workerName.MatchString(name) {
		u.Refuse(api.ControlErrorCodeInvalidParams, "%q is no worker's name: one to forty lowercase letters, digits and inner hyphens.", name)
		return none, syncReport{}, false
	}
	k, err := readGrantedKey(key)
	if err != nil {
		u.Refuse(api.ControlErrorCodeInvalidParams, "%s: %v", where, err)
		return none, syncReport{}, false
	}
	r, ok := openAdminRealm(u, root, config, "Register the worker at your own issuer: a client that authenticates with a signed JWT, holding the key "+where+" holds — see the AUTHENTICATION docs for the claims it needs.")
	if !ok {
		return none, syncReport{}, false
	}
	own, ok := r.refuseOwnName(u, name, k)
	if !ok {
		return none, syncReport{}, false
	}
	token, ok := r.admin(u)
	if !ok {
		return none, syncReport{}, false
	}
	if !own && !r.refuseOwnAccount(u, token, name) {
		return none, syncReport{}, false
	}
	rep, err := grantWorker(r.base, r.realm, token, r.kb.ident.resource(), name, k)
	if err != nil {
		u.Fail("%v", err)
		return none, rep, false
	}
	if own {
		if _, err := changeWorkerState(func(s *workerState) error {
			s.registered(r.kb.ident.domain(), name, k.thumbprint)
			return nil
		}); err != nil {
			u.Fail("Keeping which key the worker %s has at this realm: %v", name, err)
			return none, rep, false
		}
	}
	have, err := existingClients(r.base, r.realm, token)
	if err != nil {
		u.Fail("%v", err)
		return none, rep, false
	}
	c := have[workerClientID(name)]
	subject, err := accountSubject(r.base, r.realm, token, c)
	if err != nil {
		u.Fail("Reading the account of %s: %v", workerClientID(name), err)
		return none, rep, false
	}
	worker, err := r.control(realmWorker{name: name, subject: subject, enabled: c.enabled()})
	if err != nil {
		u.Fail("%v", err)
		return none, rep, false
	}
	return api.IdentityWorkersGrantResult{
		Worker: worker, Created: len(rep.created) > 0, Did: r.kb.ident.didWeb(),
		Gateway: r.st.KnowledgeBase.Spec.Gateway.PublicURL, ClientId: workerClientID(name),
	}, rep, true
}

// refuseOwnName refuses to give a name that one of this machine's workers has
// at r to another worker. own: k is that worker's own key, which gives its
// account back to it when the key there is one this machine no longer has.
func (r adminRealm) refuseOwnName(u *UI, name string, k registeredKey) (own, ok bool) {
	pool, ok := readWorkerPoolDocument(u, false)
	if !ok {
		return false, false
	}
	defs, err := definedWorkers(r.kb.dir, r.st, pool)
	if err != nil {
		u.Fail("%v", err)
		return false, false
	}
	if name != localWorker && !slices.ContainsFunc(defs, func(d workerDefinition) bool { return d.name == name }) {
		return false, true
	}
	mine, ok := keptWorkerKey(u, name)
	if !ok {
		return false, false
	}
	if mine.thumbprint != k.thumbprint {
		u.Refuse(api.ControlErrorCodeWorkerNameTaken, "%q is what this machine's own worker is called here, and this key is not its: give the other one another name.", name)
		return false, false
	}
	return true, true
}

// refuseOwnAccount refuses to give another worker the account that a worker of
// this machine's, since removed, still has at r under name: what that one did
// is recorded as its own.
func (r adminRealm) refuseOwnAccount(u *UI, token, name string) bool {
	have, err := existingClients(r.base, r.realm, token)
	if err != nil {
		u.Fail("%v", err)
		return false
	}
	mine, ok := machineAccounts(u, r.kb.ident.domain(), []string{name})
	if !ok {
		return false
	}
	if c, held := have[workerClientID(name)]; held && mine.ours(name, c.thumbprint()) {
		u.Refuse(api.ControlErrorCodeWorkerNameTaken, "%q is what a worker of this machine's was called here, and what it did is recorded as its own: give this one another name.", name)
		return false
	}
	return true
}

func identityGrant(u *UI, args []string) int {
	var f identityFlags
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--key":
			if !flagValue(u, args, &i, &f.key) {
				return 1
			}
		case "--root":
			if !flagValue(u, args, &i, &f.root) {
				return 1
			}
		case "--config":
			if !flagValue(u, args, &i, &f.config) {
				return 1
			}
		case "--help", "-h":
			fmt.Print(identityUsage)
			return 0
		default:
			if strings.HasPrefix(args[i], "-") {
				u.Fail("Unknown flag: %s", args[i])
				return 1
			}
			f.positional = append(f.positional, args[i])
		}
	}
	if len(f.positional) != 1 {
		u.Fail("grant takes one name, the worker's: xynolog identity grant <name> --key <file>")
		return 1
	}
	name := f.positional[0]
	if f.key == "" {
		u.Fail("grant needs --key <file>: the public key `xynolog worker key` prints on the worker's machine.")
		return 1
	}
	b, err := os.ReadFile(f.key)
	if err != nil {
		u.Fail("Reading %s: %v", f.key, err)
		return 1
	}
	granted, rep, ok := grantOtherWorker(u, f.root, f.config, name, f.key, b)
	if !ok {
		return 1
	}
	switch {
	case granted.Created:
		u.Ok("identity — granted %s", u.Bold(name))
	case len(rep.updated) > 0:
		u.Ok("identity — updated %s", u.Bold(rep.updated[0]))
	default:
		u.Ok("identity — %s is already granted this key", u.Bold(name))
	}
	domain := domainOf(granted.Did)
	fmt.Printf("  Identity:   %s\n", granted.Worker.Identity)
	fmt.Printf("  Domain:     %s\n", domain)
	fmt.Printf("  Client id:  %s\n", granted.ClientId)
	fmt.Printf("  Gateway:    %s\n", granted.Gateway)
	fmt.Printf("  On the worker's machine, where it is called %s too, else by its name there:\n", name)
	fmt.Printf("    xynolog worker kb add %s --worker %s --gateway %s --client-id %s\n", domain, name, granted.Gateway, granted.ClientId)
	// Not the issuer: the gateway names the one it trusts in its protected
	// resource metadata, and a second statement of it here could only be wrong.
	fmt.Fprintln(os.Stderr, "  Send these to whoever runs the worker. None is secret; the gateway names the issuer to sign in at.")
	if parsed, err := url.Parse(granted.Gateway); err != nil || loopbackHost(parsed.Hostname()) {
		u.Warn("The knowledge base's documents state the gateway at %s, which a worker on another machine cannot reach.", granted.Gateway)
	}
	return 0
}

// revokeOtherWorker takes back what a grant gave name, and answers the workers
// that remain. The command and identity.workers.revoke are this.
func revokeOtherWorker(u *UI, root, config, name string) (remain api.IdentityWorkersListResult, lifespan int, ok bool) {
	r, ok := openAdminRealm(u, root, config, "Delete the worker's client at your own issuer.")
	if !ok {
		return remain, 0, false
	}
	token, ok := r.admin(u)
	if !ok {
		return remain, 0, false
	}
	if remain, ok = r.others(u, token); !ok {
		return remain, 0, false
	}
	at := slices.IndexFunc(remain.Workers, func(w api.IdentityWorker) bool { return string(w.Name) == name })
	if at < 0 {
		u.Refuse(api.ControlErrorCodeUnknownWorker, "This knowledge base lets in no worker called %s that somebody else runs.", name)
		var names []string
		for _, w := range remain.Workers {
			names = append(names, string(w.Name))
		}
		if len(names) > 0 {
			fmt.Fprintf(os.Stderr, "  It lets in: %s\n", strings.Join(names, ", "))
		}
		fmt.Fprintf(os.Stderr, "  One of this machine's own is switched off:  xynolog worker kb remove --worker %s\n", name)
		return remain, 0, false
	}
	if _, err := revokeWorker(r.base, r.realm, token, name); err != nil {
		u.Fail("%v", err)
		return remain, 0, false
	}
	remain.Workers = slices.Delete(remain.Workers, at, at+1)
	return remain, r.rp.AccessTokenLifespan, true
}

func identityRevoke(u *UI, args []string) int {
	var f identityFlags
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--root":
			if !flagValue(u, args, &i, &f.root) {
				return 1
			}
		case "--config":
			if !flagValue(u, args, &i, &f.config) {
				return 1
			}
		case "--help", "-h":
			fmt.Print(identityUsage)
			return 0
		default:
			if strings.HasPrefix(args[i], "-") {
				u.Fail("Unknown flag: %s", args[i])
				return 1
			}
			f.positional = append(f.positional, args[i])
		}
	}
	if len(f.positional) != 1 {
		u.Fail("revoke takes one name, the worker's: xynolog identity revoke <name>")
		return 1
	}
	name := f.positional[0]
	_, lifespan, ok := revokeOtherWorker(u, f.root, f.config, name)
	if !ok {
		return 1
	}
	u.Ok("identity — revoked %s (deleted %s)", u.Bold(name), workerClientID(name))
	fmt.Fprintf(os.Stderr, "  A token it already holds stays good until it expires, within %ds.\n", lifespan)
	return 0
}
