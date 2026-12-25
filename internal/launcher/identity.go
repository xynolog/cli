package launcher

// identity.go — the launched Keycloak's shape beyond its plan row: the issuer
// URL's parts, the realm a start creates in it, and the run-time extras
// (database, admin password) a `run -d` needs that derivePlan cannot know.

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	xynolog "github.com/xynolog/sdk/go"
)

const (
	keycloakAdminUser = "admin"

	// rolesClaim: where a token carries its account's roles, a FLAT array.
	// Flat and vendor-neutral by design — the gateway's verification path
	// names no Keycloak structure, so an operator federating another issuer
	// maps their own groups into the same claim.
	rolesClaim = "roles"

	// serviceRole: carried by the account of each of the stack's own services,
	// and by no worker's.
	serviceRole = "xynolog-service"

	// workerRole: the one role a worker's account carries, by which the
	// dispatcher admits its job:claim. The role and not the client's id, so a
	// worker somebody else runs claims by the same grant.
	workerRole = "xynolog-worker"

	// kindClaim, agentKind: the claim that marks an agent's account, and what
	// it holds there. Every service's account and every worker's carries it;
	// a person's never does. It is a kind, not a role: roles are capabilities,
	// granted to people and agents alike, so none can say which an account is.
	// The realm stamps it, so it is the issuer's word, checked as the token is.
	kindClaim = "kind"
	agentKind = "agent"

	// nameClaim: OpenID Connect's own claim for what somebody is called. The
	// gateway tells the record what a worker is called by it, as it does for a
	// person.
	nameClaim = "name"

	// keycloakAccessTokenLifespan: how long an access token the realm mints
	// stays valid, in seconds.
	//
	// This is the revocation window for every person using the knowledge base.
	// Xynolog holds no per-user admission flag: disabling an account here stops
	// the realm minting and stops it refreshing, but a token already in someone's
	// hand keeps working until it expires. That expiry is this number.
	//
	// Pinned rather than left to Keycloak's default so the window is a decision
	// somebody made and can read back, not a value that moves with a Keycloak
	// upgrade. `xynolog init` writes it into the KnowledgeBase document's
	// spec.issuer.shared.accessTokenLifespan, where a knowledge base that wants
	// a different one changes it.
	keycloakAccessTokenLifespan = 300
)

// xynologRoles: every role Xynolog gives a meaning to. Protocol states them,
// with rolesClaim, kindClaim and agentKind, in tables/principals/roles.json.
var xynologRoles = []string{serviceRole, workerRole}

// splitIssuer: the host, port and path of an issuer URL, as a document states
// one.
func splitIssuer(issuer string) (host string, port int, path string, err error) {
	rest, ok := strings.CutPrefix(issuer, "http://")
	if !ok {
		if rest, ok = strings.CutPrefix(issuer, "https://"); !ok {
			return "", 0, "", fmt.Errorf("must start with http:// or https://")
		}
	}
	authority, p, _ := strings.Cut(rest, "/")
	host, port = parseHostPort(authority)
	if host == "" {
		return "", 0, "", fmt.Errorf("names no host")
	}
	return host, port, "/" + p, nil
}

func issuerPath(issuer string) string {
	_, _, path, err := splitIssuer(issuer)
	if err != nil {
		return "/"
	}
	return path
}

// keycloakRealm: the realm named by an issuer path of the shape
// /realms/<realm>; "" for any other path.
func keycloakRealm(path string) string {
	realm, ok := strings.CutPrefix(path, "/realms/")
	if !ok || realm == "" || strings.Contains(realm, "/") {
		return ""
	}
	return realm
}

// identityEndpoint: the issuer as reachable from this host — the realm's
// root, which Keycloak serves only once the realm exists — where e publishes
// it.
func identityEndpoint(rp rolePlan, e exposure) string {
	return fmt.Sprintf("http://%s:%d%s", e.probeHost("identity", descriptorFor("identity", rp.Driver).defaultPort), rp.Port, issuerPath(rp.Issuer))
}

// keycloakBase: the origin of the Keycloak the launcher runs on port, where
// the launcher reaches it for its waits and its administration — the issuer's
// own address, or Keycloak behind the issuer proxy under `network lan`
// (exposure.keycloakAt).
func keycloakBase(e exposure, port int) string {
	host, p := e.keycloakAt(port)
	return fmt.Sprintf("http://%s:%d", host, p)
}

// keycloakHealthPath: where below its origin the shared Keycloak answers
// once the server is up, whatever realms it holds.
var keycloakHealthPath = descriptorFor("identity", "keycloak").health.path

// sharedKeycloakBase: the shared Keycloak's origin, as the start that ran it
// recorded it (its health endpoint, keycloakHealthPath below the origin), for
// a command that administers it outside a start; "" when no record says it
// runs.
func sharedKeycloakBase(ss *StackSet) string {
	rec := ss.Shared[sharedContainer("identity")]
	if rec == nil {
		return ""
	}
	return strings.TrimSuffix(rec.Endpoint, keycloakHealthPath)
}

// sharedKeycloakAdmin: the shared Keycloak's origin and its bootstrap admin's
// password, with where the password was read, or a refusal that says which is
// missing.
func sharedKeycloakAdmin(u *UI, ss *StackSet) (base, password, source string, ok bool) {
	if base = sharedKeycloakBase(ss); base == "" {
		u.Fail("The shared Keycloak is not running, so its admin API cannot be reached.")
		fmt.Fprintln(os.Stderr, "  Start a knowledge base that names it (spec.issuer.shared):  xynolog start")
		return "", "", "", false
	}
	if password, source, ok = keycloakAdminPassword(u); !ok {
		return "", "", "", false
	}
	if password == "" {
		u.Fail("No bootstrap admin password is kept for the shared Keycloak, so the admin API cannot be reached.")
		fmt.Fprintln(os.Stderr, "  It is written on a successful `xynolog start`; export KC_BOOTSTRAP_ADMIN_PASSWORD if the realm was created elsewhere.")
		return "", "", "", false
	}
	return base, password, source, true
}

// secretClients: the realm's view of `stackServices`, every one of which
// proves itself with a secret — every process that PRESENTS a token to
// another Xynolog service, and so needs an account, but a worker, which
// proves itself with a key of its own (workerkey.go). The Browser
// presents none: it is a viewer, and the only one of ours without an account.
//
// The gateway is among them. "It verifies tokens, it never presents one" is
// true of the agent exchange and false in general: the gateway dials the
// Archivist for content, events and the working tree's branch, and has to
// prove who it is like anyone else.
//
// Sorted: the rendered realm document is compared against a golden, and
// alphabetical is the stable presentation for a list a human reads in a JSON
// file.
var secretClients = func() []string {
	out := slices.Clone(stackServices)
	sort.Strings(out)
	return out
}()

// serviceClientID: the realm client id for one service's account. A worker's is
// its name's (workerClientID).
func serviceClientID(svc string) string { return "xynolog-" + svc }

// accountRoles: the roles svc's account carries, and it carries no other of
// xynologRoles. The ONE statement of which account holds which: the realm
// document stamps it, a start brings an older realm to it, and the preflight
// asks a minted token for each and for none besides.
func accountRoles(svc string) []string {
	if svc == "worker" {
		return []string{workerRole}
	}
	return []string{serviceRole}
}

// rolesOfOthers: the roles of xynologRoles that svc's account does not carry.
func rolesOfOthers(svc string) []string {
	return slices.DeleteFunc(slices.Clone(xynologRoles), func(role string) bool {
		return slices.Contains(accountRoles(svc), role)
	})
}

// The mappers that stamp an account's claims, under the names the admin API
// lists them by. A realm's first start gave its mappers these names, and by
// them a later one finds them, so they do not change.
const (
	serviceRoleMapperName = "xynolog service role"
	agentKindMapperName   = "xynolog agent kind"
	workerNameMapperName  = "xynolog worker name"
)

// stampedClaim: one claim the realm puts into an account's token, whatever
// the account's owner says of itself: a hardcoded-claim mapper on its client.
type stampedClaim struct {
	mapper   string // the mapper's name
	claim    string
	value    string // as the mapper holds it, read by jsonType
	jsonType string // Keycloak's: String, or JSON
}

// rendered: the mapper, as the realm document and the admin API take it.
func (c stampedClaim) rendered() map[string]any {
	return map[string]any{
		"name":            c.mapper,
		"protocol":        "openid-connect",
		"protocolMapper":  hardcodedClaimMapper,
		"consentRequired": false,
		"config": map[string]string{
			"claim.name":         c.claim,
			"claim.value":        c.value,
			"jsonType.label":     c.jsonType,
			"access.token.claim": "true",
			"id.token.claim":     "false",
		},
	}
}

// shown: value, a claim's of c's type, as a person reads it.
func (c stampedClaim) shown(value string) string {
	if c.jsonType == "String" {
		return strconv.Quote(value)
	}
	return value
}

const hardcodedClaimMapper = "oidc-hardcoded-claim-mapper"

// accountClaims: what the token of svc's account says of it — its roles, and
// that it is an agent's. An operator creating the client IS the assertion that
// this process is what the client says, and a hardcoded claim says so without
// a realm role to create and assign beside it.
func accountClaims(svc string) []stampedClaim {
	roles, _ := json.Marshal(accountRoles(svc))
	return []stampedClaim{
		{serviceRoleMapperName, rolesClaim, string(roles), "JSON"},
		{agentKindMapperName, kindClaim, agentKind, "String"},
	}
}

// workerClaims: what the token of the worker name says of it, what it is
// called included. A knowledge base's issuer decides that, and a worker says
// no name of its own.
func workerClaims(name string) []stampedClaim {
	return append(accountClaims("worker"), stampedClaim{workerNameMapperName, nameClaim, workerClientID(name), "String"})
}

// serviceAccountClient: a confidential client that can obtain a token for
// ITSELF (the client-credentials grant) and nothing else — no browser flow, no
// password grant, no user behind it.
func serviceAccountClient(svc, secret, audience string) map[string]any {
	return accountClient(serviceClientID(svc), "Xynolog "+svc, map[string]any{"secret": secret}, audience, accountClaims(svc))
}

// accountClient: a confidential client that obtains a token for itself and
// nothing else, proving itself as proof says (a secret, or a key: workerClient).
// Its mappers stamp the audience the public clients' tokens carry too, which
// the gateway checks, and claims.
func accountClient(clientID, name string, proof map[string]any, audience string, claims []stampedClaim) map[string]any {
	mappers := []map[string]any{{
		"name":            "gateway audience",
		"protocol":        "openid-connect",
		"protocolMapper":  "oidc-audience-mapper",
		"consentRequired": false,
		"config": map[string]string{
			"included.custom.audience": audience,
			"access.token.claim":       "true",
			"id.token.claim":           "false",
		},
	}}
	for _, c := range claims {
		mappers = append(mappers, c.rendered())
	}
	client := map[string]any{
		"clientId":                  clientID,
		"name":                      name,
		"enabled":                   true,
		"protocol":                  "openid-connect",
		"publicClient":              false,
		"serviceAccountsEnabled":    true,
		"standardFlowEnabled":       false,
		"implicitFlowEnabled":       false,
		"directAccessGrantsEnabled": false,
		"protocolMappers":           mappers,
	}
	for k, v := range proof {
		client[k] = v
	}
	return client
}

// natsConfPath: where the staged broker config is mounted. Fixed, so the plan
// can name it without knowing where the launcher staged the file.
const natsConfPath = "/etc/nats/xynolog.conf"

// natsConf: the broker's authorization block, and the largest message it takes.
//
// It carries NO credential — only the two variable NAMES, which nats-server
// interpolates from its own environment. That is what lets the values travel
// the way every other service credential here does (the graph role hands neo4j
// NEO4J_AUTH, the identity-store role hands postgres POSTGRES_PASSWORD) instead of
// on argv, where every process listing would carry them.
//
// nats-server reads no credential from the environment by itself, which is why
// this file has to exist at all.
//
// max_payload is 8 MiB, twice the largest emit the gateway takes
// (`x-xynolog-limits.maxBodyBytes` of POST /bus/emit), so a frame and the
// envelope it is published in always fit. The broker's default is 1 MiB, and a
// broker that takes less than the gateway refuses the publish of an emit the
// gateway accepted.
func natsConf() []byte {
	return []byte(`# Rendered by the Xynolog launcher. Contains no secret: the values are
# interpolated from this daemon's own environment at startup.
authorization {
  user: $NATS_USER
  password: $NATS_PASSWORD
}
max_payload: 8388608
`)
}

// natsConfString: text as a string of nats-server's config syntax — the form
// each variable natsConf names has to hold.
//
// nats-server does not take a variable's value as text. It parses the value as
// the config value it would be if written in the file, and a bare value is a
// number wherever the lexer can read one: `7e` is seven exa, so a bare hex
// password beginning `7e1` stops the daemon at startup. Quoted, any text is a
// string; `\` and `"` are the only characters that mean something inside the
// quotes.
//
// The quotes go on the value because they cannot go on the reference: only a
// bare `$NAME` is interpolated, and `password: "$NATS_PASSWORD"` makes that
// literal text the password.
func natsConfString(text string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(text) + `"`
}

// browserClient / cliClient: the two PUBLIC registrations, rendered once so
// the realm's creation and `xynolog identity sync` cannot disagree about them: a
// second copy for sync would be a mirror of the realm document, and the
// loopback rule below is exactly the kind of detail a second copy loses.
//
// The Browser is registered at loopback alone. A person on another machine
// runs their own Browser, at their own loopback, which these entries match
// too (LOCAL-ONLY-STACK D3): no Browser is ever reached at a network address.
func browserClient(audience string, browserPort int) map[string]any {
	c := publicClient(xynolog.BrowserClientID, "Xynolog Browser", audience)
	c["standardFlowEnabled"] = true
	c["redirectUris"] = loopbackRedirectUris()
	c["webOrigins"] = loopbackWebOrigins(browserPort)
	c["attributes"] = map[string]string{
		"pkce.code.challenge.method": "S256",
		"post.logout.redirect.uris":  "+",
	}
	return c
}

// loopbackWebOrigins: the Browser's CORS origins. They carry the PORT, which is
// the opposite of what its redirect URIs do — and deliberately so.
//
// The two are matched by different rules. A redirect URI is matched under RFC
// 8252 §7.3, where a portless loopback entry accepts any port. A web origin is
// matched EXACTLY: Keycloak compares the request's `Origin` header against this
// list verbatim, and an origin that is not in it gets 403 `Invalid origin` with
// no `Access-Control-Allow-Origin` header at all.
//
// That is why `webOrigins: ["+"]` — "derive these from the redirect URIs" — is
// wrong here. It couples the two, so making the loopback redirects portless
// (which the redirect leg needs) silently reduces the CORS set to
// `http://localhost` on port 80, and the Browser's real origin is in no set at
// all. The SPA does its PKCE token exchange client-side, cross-origin to the
// issuer, so that POST is rejected and sign-in dies as `error=Verification`.
//
// The port is the one the Browser's document names, so editing it moves the
// origin. A realm is created once and pins the port it was created with; `xynolog
// identity sync` adds the document's when absent, which is what makes a move
// repairable. It removes nothing: an origin somebody added is theirs.
func loopbackWebOrigins(browserPort int) []string {
	return []string{
		fmt.Sprintf("http://localhost:%d", browserPort),
		fmt.Sprintf("http://127.0.0.1:%d", browserPort),
	}
}

// loopbackRedirectUris: the Browser's redirect URIs. They carry NO PORT, which
// is what makes any port match.
//
// RFC 8252 §7.3 requires an authorization server to accept any port on a
// loopback redirect, because only software already on the user's machine can
// bind one — the port carries no security meaning there. Keycloak honours
// that rule, but only when the registered URI omits the port: pinning
// `localhost:3000` opts back out of it, and a Browser document naming another
// port then produces a healthy stack nobody can sign in to.
//
// This rule governs the REDIRECT leg only; loopbackWebOrigins states the
// opposite for CORS origins and says why. `xynolog identity sync` adds these
// when absent rather than replacing the list: removing nothing is what makes
// sync safe to run against a realm someone has customised.
func loopbackRedirectUris() []string {
	return []string{"http://localhost/*", "http://127.0.0.1/*"}
}

func cliClient(audience string) map[string]any {
	c := publicClient(xynolog.ScriptClientID, "Xynolog launcher", audience)
	c["standardFlowEnabled"] = false
	c["attributes"] = map[string]string{
		"oauth2.device.authorization.grant.enabled": "true",
	}
	return c
}

// keycloakRealmJSON renders the realm a start creates when Keycloak does not
// hold it (ensureRealm): the realm itself, two public clients — the Browser's
// (authorization code with PKCE) and the launcher's (the device grant) — and an
// account for each of secretClients and for each worker that is on, every
// one with an audience mapper that stamps audience, the KB's resource
// identifier, into every access token: the value the gateway's verifier checks.
//
// A realm Keycloak holds is not created again, so one that predates a change to
// this function keeps the settings it was created with, but for its accounts:
// every start brings those up to date (reconcileAccounts). `xynolog identity
// sync` reconciles the redirect URIs, the web origins, the implicit flow and
// the lifetime too, and the rest is a console or admin-API job.
func keycloakRealmJSON(realm, audience string, browserPort, accessTokenLifespan int, accounts realmAccounts) []byte {
	browser := browserClient(audience, browserPort)
	cli := cliClient(audience)
	clients := []map[string]any{browser, cli}
	// Ordered by `secretClients`, not by map iteration: the rendered document
	// is compared against a golden, and Go randomises map order.
	for _, svc := range secretClients {
		clients = append(clients, serviceAccountClient(svc, accounts.secrets[svc], audience))
	}
	for _, w := range accounts.on() {
		clients = append(clients, workerClient(w.name, w.key.registeredKey, audience))
	}
	doc := map[string]any{
		"realm":               realm,
		"enabled":             true,
		"sslRequired":         "none",
		"accessTokenLifespan": accessTokenLifespan,
		"clients":             clients,
		"components": map[string]any{
			"org.keycloak.userprofile.UserProfileProvider": []map[string]any{{
				"providerId":    "declarative-user-profile",
				"subComponents": map[string]any{},
				"config": map[string]any{
					"kc.user.profile.config": []string{keycloakUserProfile()},
				},
			}},
		},
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		panic(err)
	}
	return append(b, '\n')
}

// keycloakUserProfile: the realm's declarative user profile, rendered as the
// JSON string Keycloak stores for it.
//
// `firstName` and `lastName` are required, so a person an administrator created
// an account for NAMES THEMSELVES at first login — Keycloak collects both before
// it lets them through. That is deliberate: Keycloak composes the `name` claim
// from these two — the display name the gateway carries and the Browser shows.
// Identity is the DID, built from the claim spec.issuer.subjectClaim names; a name
// never is. The alternative is an administrator typing one string that
// something then has to split, and splitting a display name on a space gets
// "Mary Jane" and "van der Berg" wrong. Nobody here is willing to guess, so
// the person says.
//
// This is Keycloak's own default written out. It is
// pinned for the reason keycloakAccessTokenLifespan is: inherited, the first-run
// experience moves with a Keycloak upgrade and differs on any other issuer, with
// no line to read back. An operator federating a different issuer owes Xynolog
// the `subjectClaim` claim and an `email` — the gateway refuses a token lacking
// either, or carrying `email_verified` false.
func keycloakUserProfile() string {
	attribute := func(name string, required bool, validations map[string]any) map[string]any {
		a := map[string]any{
			"name":        name,
			"displayName": "${" + name + "}",
			"validations": validations,
			"permissions": map[string][]string{
				"view": {"admin", "user"},
				"edit": {"admin", "user"},
			},
			"multivalued": false,
		}
		if required {
			a["required"] = map[string][]string{"roles": {"user"}}
		}
		return a
	}
	personName := map[string]any{
		"length":                            map[string]int{"max": 255},
		"person-name-prohibited-characters": map[string]any{},
	}
	// encoding/json sorts map keys, so this renders identically every call —
	// which the realm golden depends on.
	doc := map[string]any{"attributes": []map[string]any{
		attribute("username", false, map[string]any{
			"length":                         map[string]int{"min": 3, "max": 255},
			"username-prohibited-characters": map[string]any{},
			"up-username-not-idn-homograph":  map[string]any{},
		}),
		attribute("email", true, map[string]any{
			"email":  map[string]any{},
			"length": map[string]int{"max": 255},
		}),
		attribute("firstName", true, personName),
		attribute("lastName", true, personName),
	}}
	b, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// publicClient: the shape both of Xynolog's clients share — public (no
// secret, PKCE or device grant), no implicit or password grants, and the
// gateway audience stamped into access tokens.
func publicClient(clientID, name, audience string) map[string]any {
	return map[string]any{
		"clientId":                  clientID,
		"name":                      name,
		"enabled":                   true,
		"protocol":                  "openid-connect",
		"publicClient":              true,
		"implicitFlowEnabled":       false,
		"directAccessGrantsEnabled": false,
		"protocolMappers": []map[string]any{{
			"name":            "gateway audience",
			"protocol":        "openid-connect",
			"protocolMapper":  "oidc-audience-mapper",
			"consentRequired": false,
			"config": map[string]string{
				"included.custom.audience": audience,
				"access.token.claim":       "true",
				"id.token.claim":           "false",
			},
		}},
	}
}

// masterRealmOverHTTP: the kcadm command, run inside the Keycloak container,
// that lets the master realm's admin answer plain HTTP from any address. One-shot
// authentication (--no-config) as the bootstrap admin, whose password kcadm reads
// from KC_CLI_PASSWORD.
func masterRealmOverHTTP() []string {
	return []string{
		"/opt/keycloak/bin/kcadm.sh", "update", "realms/master", "-s", "sslRequired=NONE",
		"--no-config", "--server", fmt.Sprintf("http://localhost:%d", descriptorFor("identity", "keycloak").ports[0].port),
		"--realm", "master", "--user", keycloakAdminUser,
	}
}

// realmAccounts: Xynolog's own accounts at the realm of the knowledge base at
// domain, and what each proves itself with: the root's secret for each of
// secretClients, and for a worker its key.
type realmAccounts struct {
	domain  string
	secrets map[string]string
	workers []workerAccount
	// registered: the thumbprint of the key each worker's account there was
	// last given by this machine, by the worker's name.
	registered map[string]string
}

// workerAccount: one of this machine's workers, as the realm is to know it.
type workerAccount struct {
	name string
	key  workerKey
	// on: it is on at the knowledge base. One that is off is here for its key
	// alone, by which its account is known.
	on bool
}

// on: the workers that are on there.
func (a realmAccounts) on() []workerAccount {
	return slices.DeleteFunc(slices.Clone(a.workers), func(w workerAccount) bool { return !w.on })
}

// keepRegistered keeps, of each worker that is on, the key its account there
// now holds.
func (a realmAccounts) keepRegistered(s *workerState) {
	for _, w := range a.on() {
		s.registered(a.domain, w.name, w.key.thumbprint)
	}
}

// ours: whether an account called for the worker name, holding the key of
// thumbprint, is this machine's worker's. Its name does not say: another
// machine may call its worker so too.
func (a realmAccounts) ours(name, thumbprint string) bool {
	return thumbprint != "" && (a.registered[name] == thumbprint ||
		slices.ContainsFunc(a.workers, func(w workerAccount) bool { return w.name == name && w.key.thumbprint == thumbprint }))
}

// realmAccountsOf: every service's credential, and the key of each worker of w.
// Resolved once per start — the realm's creation needs them, and so does the
// preflight that checks the realm honoured them. An account of `local` may
// predate the record of who was given which key, so its key is read, where it
// is kept, when it is off too.
func realmAccountsOf(x keeper, kb kbRoot, w workersPlan) (realmAccounts, bool) {
	accounts := realmAccounts{domain: w.domain, secrets: map[string]string{}, registered: w.registered}
	for _, svc := range secretClients {
		secret, ok := x.serviceClientSecret(kb, svc)
		if !ok {
			return realmAccounts{}, false
		}
		accounts.secrets[svc] = secret
	}
	for _, d := range w.on {
		key, ok := x.workerKey(d.name)
		if !ok {
			return realmAccounts{}, false
		}
		accounts.workers = append(accounts.workers, workerAccount{name: d.name, key: key, on: true})
	}
	if !w.isOn(localWorker) {
		key, ok := x.keptWorkerKey(localWorker)
		if !ok {
			return realmAccounts{}, false
		}
		if key.thumbprint != "" {
			accounts.workers = append(accounts.workers, workerAccount{name: localWorker, key: key})
		}
	}
	return accounts, true
}
