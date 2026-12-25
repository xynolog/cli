package launcher

// The identity role: the issuer the knowledge base trusts. An Issuer document
// is a Keycloak the launcher runs, with its realm on the PostgreSQL that
// document names; spec.issuer.external is an issuer somebody else runs —
// verified, never launched. What the schemas cannot state is refused by the
// plan, naming the document and the field.

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
	"github.com/xynolog/cli/internal/launcher/stack"
	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"
)

// trustExternalIssuer: st trusting an issuer somebody else runs, and so not
// the shared one, nor the PostgreSQL it keeps its realms in.
func trustExternalIssuer(st *stack.Stack, typ, url string) {
	st.KnowledgeBase.Spec.Issuer.Shared = nil
	st.KnowledgeBase.Spec.Issuer.External = &api.StackKnowledgeBaseSpecIssuerExternal{Type: typ, Url: url}
}

func TestDerivePlanIdentityKeycloakProvided(t *testing.T) {
	plan := mustPlan(t, fixtureStack(t, "anthropic"))
	checkRole(t, plan, "identity", rolePlan{
		Presence: presenceLauncher, Driver: "keycloak",
		Image: "quay.io/keycloak/keycloak:26.7.4@sha256:82a77884f3af238beab1e7afd63b5f530e1b5c0590bd7aa60b40a40463e29b2c", Memory: "1G", Port: 8080,
		Env: []string{"KC_DB=postgres", "KC_DB_USERNAME=postgres", "KC_BOOTSTRAP_ADMIN_USERNAME=admin"},
	})
	rp := plan.Roles["identity"]
	if rp.Issuer != "http://localhost:8080/realms/example.github.io-test-kb" {
		t.Errorf("issuer not carried on the plan: %+v", rp)
	}
	if got := identityEndpoint(rp, exposure{}); got != "http://localhost:8080/realms/example.github.io-test-kb" {
		t.Errorf("endpoint: got %q", got)
	}
}

// Each knowledge base has a realm of its own, named by its key: two knowledge
// bases planned and placed alike have issuers that differ in the realm alone.
func TestEachKnowledgeBaseHasARealmOfItsOwn(t *testing.T) {
	issuers := map[string]string{}
	for _, key := range []string{fixtureKB(t).key(), rootKey(kbDid("did:web:owner.github.io:other-kb"), "")} {
		st := fixtureStack(t, "anthropic")
		plan, err := derivePlan(st, issuerFor(t, st), vectorStoreFor(t, st), key, 0, localDefinition(st))
		if err != nil {
			t.Fatal(err)
		}
		issuers[key] = placement{st: st, plan: plan, rt: "container", addr: "192.168.64.1"}.issuer()
	}
	want := map[string]string{
		"example.github.io-test-kb": "http://192.168.64.1:8080/realms/example.github.io-test-kb",
		"owner.github.io-other-kb":  "http://192.168.64.1:8080/realms/owner.github.io-other-kb",
	}
	if !maps.Equal(issuers, want) {
		t.Errorf("issuers by key = %v, want %v", issuers, want)
	}
}

// An issuer somebody else runs is verified at the address its URL names, and
// the PostgreSQL a Keycloak of the launcher's would keep its realm on is not
// part of the stack.
func TestDerivePlanIdentityOIDCExternal(t *testing.T) {
	st := fixtureStack(t, "anthropic")
	trustExternalIssuer(st, "oidc", "https://login.example.com/realms/acme")
	plan := mustPlan(t, st)
	checkRole(t, plan, "identity", rolePlan{
		Presence: presenceExternal, Driver: "oidc", Address: "login.example.com", Port: 443,
	})
	if got := plan.Roles["identity"].Issuer; got != "https://login.example.com/realms/acme" {
		t.Errorf("issuer %q, want the URL the KnowledgeBase states", got)
	}
	if got := plan.Roles["identity-store"].Presence; got != presenceAbsent {
		t.Errorf("trusting somebody else's issuer, the identity store is %s, want absent", got)
	}
}

func TestDerivePlanIdentityRefusals(t *testing.T) {
	cases := []struct {
		name  string
		state func(st *stack.Stack)
		file  func(st *stack.Stack) string
		want  []string
	}{
		{"an external issuer of an unknown type",
			func(st *stack.Stack) { trustExternalIssuer(st, "foo", "https://login.example.com/realms/acme") },
			func(st *stack.Stack) string { return st.Files.KnowledgeBase },
			[]string{"spec.issuer.external.type", `"foo"`, `"keycloak"`, `"oidc"`}},
		{"an external issuer without a scheme",
			func(st *stack.Stack) { trustExternalIssuer(st, "oidc", "login.example.com") },
			func(st *stack.Stack) string { return st.Files.KnowledgeBase },
			[]string{"spec.issuer.external.url", `"login.example.com"`, "http://"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := fixtureStack(t, "anthropic")
			file := c.file(st)
			c.state(st)
			mustRefuse(t, st, append([]string{file + ": "}, c.want...)...)
		})
	}
	t.Run("an issuer's document of a type the launcher does not run", func(t *testing.T) {
		issuer := fixtureIssuer(t)
		issuer.spec.Type = "authentik"
		mustRefuseWith(t, fixtureStack(t, "anthropic"), issuer, issuer.path+": ", "spec.type", `"authentik"`, `"keycloak"`)
	})
}

func TestKeycloakRealmJSONRegistersTheGateway(t *testing.T) {
	doc := string(keycloakRealmJSON("xynolog", "https://example.github.io/my-kb", 3000, keycloakAccessTokenLifespan, realmAccounts{}))
	// The gateway verifies tokens, and in the agent exchange never presents
	// one — but it dials the Archivist for content, events and the working
	// tree's branch, and proves who it is like any caller.
	if !strings.Contains(doc, `"clientId": "xynolog-gateway"`) {
		t.Error("realm document has no service account for the gateway, which dials the Archivist")
	}
}

func TestKeycloakRealmJSON(t *testing.T) {
	doc := string(keycloakRealmJSON("xynolog", "https://example.github.io/my-kb", 3000, keycloakAccessTokenLifespan,
		realmAccounts{secrets: map[string]string{"archivist": "archivist-secret", "weaver": "weaver-secret"}}))
	for _, want := range []string{
		`"realm": "xynolog"`,
		`"clientId": "` + xynolog.BrowserClientID + `"`,
		`"publicClient": true`,
		`"pkce.code.challenge.method": "S256"`,
		// Loopback carries NO port, which lets the Browser's document name
		// any port: RFC 8252 §7.3 has the issuer accept any port on a
		// loopback redirect, and Keycloak honours that only when the
		// registered URI omits it.
		`"http://localhost/*"`,
		`"http://127.0.0.1/*"`,
		`"included.custom.audience": "https://example.github.io/my-kb"`,
		`"clientId": "` + xynolog.ScriptClientID + `"`,
		`"oauth2.device.authorization.grant.enabled": "true"`,
		// The revocation window for every person on this knowledge base: Xynolog
		// keeps no admission flag of its own, so a disabled account's token stays
		// good until it expires. A realm created without this would take whatever
		// Keycloak defaults to that release.
		`"accessTokenLifespan": 300`,
		// Each service signs in as its own account, so each needs a
		// confidential client of its own. A shared one would be a static
		// secret wearing a realm's clothes.
		`"clientId": "xynolog-archivist"`,
		`"clientId": "xynolog-weaver"`,
		`"serviceAccountsEnabled": true`,
		`"secret": "archivist-secret"`,
		// The gateway reads a FLAT roles array; Keycloak's nested realm_access
		// shape is deliberately not what this stamps.
		`"claim.name": "roles"`,
		`"claim.value": "[\"xynolog-service\"]"`,
		// The realm declares its own user profile rather than inheriting
		// Keycloak's. firstName and lastName are required, so a person an
		// administrator created an account for names themselves at first
		// sign-in — and the `name` claim every event carries is one they chose.
		// Inherited, this moves with a Keycloak upgrade and has no line to read.
		`"declarative-user-profile"`,
		`\"name\":\"firstName\"`,
		`\"name\":\"lastName\"`,
		`\"required\":{\"roles\":[\"user\"]}`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("realm document missing %s", want)
		}
	}
}

// The roles, the claim a token carries them in, and the claim that marks an
// agent's account with what it holds are Protocol's, which its table states.
// The launcher states them once, and a role Protocol gains or loses fails here.
func TestTheRolesAreTheOnesProtocolStates(t *testing.T) {
	text, err := os.ReadFile(harness.ProtocolSpec(t, "principals", "roles.json"))
	if err != nil {
		t.Fatal(err)
	}
	var table api.PrincipalsRoles
	if err := json.Unmarshal(text, &table); err != nil {
		t.Fatal(err)
	}
	var roles []string
	for _, r := range table.Roles {
		roles = append(roles, r.Role)
	}
	if !slices.Equal(slices.Sorted(slices.Values(xynologRoles)), slices.Sorted(slices.Values(roles))) {
		t.Errorf("the launcher knows the roles %q, and Protocol states %q", xynologRoles, roles)
	}
	if rolesClaim != table.RolesClaim || kindClaim != table.KindClaim || agentKind != table.AgentKind {
		t.Errorf("the launcher stamps %q, and %q in %q; Protocol states %q, and %q in %q",
			rolesClaim, agentKind, kindClaim, table.RolesClaim, table.AgentKind, table.KindClaim)
	}
}

// An account carries its own role and no other: a service's the services', a
// worker's the worker's. A worker's account says what the worker is called
// too, since nothing else says it to a knowledge base; a service is called
// what its account is.
func TestEachAccountCarriesItsOwnRoleAlone(t *testing.T) {
	var doc struct {
		Clients []map[string]any `json:"clients"`
	}
	if err := json.Unmarshal(keycloakRealmJSON("xynolog", "aud", 3000, keycloakAccessTokenLifespan, realmAccounts{workers: testWorkers()}), &doc); err != nil {
		t.Fatal(err)
	}
	service := map[string]any{"roles": `["xynolog-service"]`, "kind": "agent"}
	want := map[string]map[string]any{
		// A person's token never says it is an agent's.
		xynolog.BrowserClientID: {},
		xynolog.ScriptClientID:  {},
		"xynolog-worker-local":  {"roles": `["xynolog-worker"]`, "kind": "agent", "name": "xynolog-worker-local"},
	}
	for _, svc := range secretClients {
		want[serviceClientID(svc)] = service
	}
	for _, c := range doc.Clients {
		id := c["clientId"].(string)
		stamped := map[string]any{}
		for _, m := range mappersOf(c) {
			config, _ := m.(map[string]any)["config"].(map[string]any)
			claim, ok := config["claim.name"].(string)
			if !ok {
				continue
			}
			stamped[claim] = config["claim.value"]
			if json := config["jsonType.label"] == "JSON"; json != (claim == "roles") {
				t.Errorf("%s stamps %s as %v", id, claim, config["jsonType.label"])
			}
		}
		expected, ok := want[id]
		if !ok {
			t.Errorf("the realm holds %s, which is nobody's", id)
			continue
		}
		if !maps.Equal(stamped, expected) {
			t.Errorf("%s's token says %v, want %v", id, stamped, expected)
		}
		delete(want, id)
	}
	for id := range want {
		t.Errorf("the realm holds no %s", id)
	}
}

// accessTokenLifespan sets the revocation window of the realm the launcher
// creates. Only the launcher reads it, because only a realm the launcher
// creates has a lifespan Xynolog sets; it is the knowledge base's, as its
// realm is.
func TestDerivePlanIdentityAccessTokenLifespan(t *testing.T) {
	st := fixtureStack(t, "anthropic")
	st.KnowledgeBase.Spec.Issuer.Shared.AccessTokenLifespan = 60
	plan := mustPlan(t, st)
	if got := plan.Roles["identity"].AccessTokenLifespan; got != 60 {
		t.Errorf("configured lifespan not carried on the plan: got %d, want 60", got)
	}
	doc := string(keycloakRealmJSON("xynolog", "aud", 3000, plan.Roles["identity"].AccessTokenLifespan, realmAccounts{}))
	if !strings.Contains(doc, `"accessTokenLifespan": 60`) {
		t.Error("the realm document did not take the configured lifespan")
	}
}

// The browser client's web origins name the Browser's port. Keycloak derives a
// client's CORS origins from `webOrigins`, and matches them EXACTLY — unlike
// redirect URIs, where RFC 8252 §7.3 makes a portless loopback entry match any
// port. `"+"` means "derive them from the redirect URIs", so the portless
// entries that let the Browser's document name any port would yield
// `http://localhost` (port 80) and leave the Browser's real origin,
// `http://localhost:3000`, in no set at all.
// The token POST is cross-origin, so Keycloak would answer 403 `Invalid origin`
// with no CORS header and sign-in would die as an opaque `error=Verification`.
func TestBrowserWebOriginsCarryThePort(t *testing.T) {
	origins := loopbackWebOrigins(3000)
	for _, want := range []string{
		"http://localhost:3000",
		"http://127.0.0.1:3000",
	} {
		if !slices.Contains(origins, want) {
			t.Errorf("web origins %v missing %s", origins, want)
		}
	}
	// `+` is the defect: it couples origins to the redirect URIs, which are
	// deliberately portless.
	if slices.Contains(origins, "+") {
		t.Error(`web origins still delegate to the redirect URIs with "+"`)
	}
}

// The Browser's document moves the Browser, so the origin moves with it.
func TestBrowserWebOriginsFollowTheBrowserPort(t *testing.T) {
	origins := loopbackWebOrigins(3001)
	if !slices.Contains(origins, "http://localhost:3001") {
		t.Errorf("web origins %v do not follow the Browser port", origins)
	}
	if slices.Contains(origins, "http://localhost:3000") {
		t.Errorf("web origins %v kept the default port after a move", origins)
	}
}

// The realm document is what actually reaches Keycloak, so the origin has to
// survive the render — and the redirect URIs must stay portless beside it.
func TestKeycloakRealmJSONAllowsTheBrowsersOrigin(t *testing.T) {
	doc := string(keycloakRealmJSON("xynolog", "https://example.github.io/my-kb", 3000, keycloakAccessTokenLifespan, realmAccounts{}))
	for _, want := range []string{
		`"http://localhost:3000"`,
		`"http://127.0.0.1:3000"`,
		// The redirect leg keeps RFC 8252's portless loopback.
		`"http://localhost/*"`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("realm document missing %s", want)
		}
	}
	if strings.Contains(doc, `"webOrigins": [`+"\n"+`      "+"`) || strings.Contains(doc, `"webOrigins": ["+"]`) {
		t.Error(`realm document still carries webOrigins "+"`)
	}
}
