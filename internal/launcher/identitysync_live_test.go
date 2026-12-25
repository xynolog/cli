package launcher

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	xynolog "github.com/xynolog/sdk/go"
)

// Live reconciliation against a REAL Keycloak, in a throwaway realm.
//
// The stub tests pin the launcher's reading; this one pins Keycloak's. What a
// stub cannot tell us is whether the clients `serviceAccountClient` and
// `workerClient` render are ones Keycloak actually accepts — the worker's
// taking an assertion signed with the worker key — and whether the token
// it then mints carries the FLAT `roles` array and the audience the gateway
// requires — which is the whole reason the client shape matters. A
// hand-created client that Keycloak accepts but whose token carries
// `realm_access.roles` fails every service-to-service call while the realm
// looks correct in the console.
//
// It is skipped unless XYNOLOG_LIVE_KEYCLOAK names a Keycloak's base URL. Run
// it, with the other live tests, against one started for them from the image
// the launcher runs (internal/launcher/scripts/keycloak-image.sh), with an
// admin password of its own:
//
//	docker run --rm --name live-keycloak -p 18080:8080 -e KC_BOOTSTRAP_ADMIN_USERNAME=admin \
//	  -e KC_BOOTSTRAP_ADMIN_PASSWORD=throwaway "$(internal/launcher/scripts/keycloak-image.sh)" start-dev
//	XYNOLOG_LIVE_KEYCLOAK=http://localhost:18080 KC_BOOTSTRAP_ADMIN_PASSWORD=throwaway \
//	  go test ./internal/launcher -run 'Live$' -v
//
// It creates its own realm and deletes it.
func TestIdentitySyncLive(t *testing.T) {
	base := os.Getenv("XYNOLOG_LIVE_KEYCLOAK")
	pw := os.Getenv("KC_BOOTSTRAP_ADMIN_PASSWORD")
	if base == "" || pw == "" {
		t.Skip("set XYNOLOG_LIVE_KEYCLOAK and KC_BOOTSTRAP_ADMIN_PASSWORD to run")
	}
	base = strings.TrimSuffix(base, "/")
	const realm = "xynolog-synctest"
	const audience = "did:web:example.test:synctest"

	tok, err := adminToken(base, "admin", pw)
	if err != nil {
		t.Fatalf("admin token: %v", err)
	}

	liveAdmin(t, tok, http.MethodDelete, base+"/admin/realms/"+realm, nil) // leftovers from a failed run
	if code := liveAdmin(t, tok, http.MethodPost, base+"/admin/realms",
		map[string]any{"realm": realm, "enabled": true}); code != http.StatusCreated {
		t.Fatalf("creating the scratch realm: HTTP %d", code)
	}
	t.Cleanup(func() { liveAdmin(t, tok, http.MethodDelete, base+"/admin/realms/"+realm, nil) })
	issuer, tokenEndpoint := liveTokenEndpoint(t, base, realm)

	// 1. An empty realm gets every client.
	rep, err := syncRealm(base, realm, "admin", pw, audience, 0, 3000, testAccounts())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(rep.created) != len(accountServices()) {
		t.Fatalf("created %d clients, want %d: %v", len(rep.created), len(accountServices()), rep.created)
	}

	// 2. Keycloak MINTS for what sync created, and the token is the shape the
	//    gateway demands. This is the assertion a stub cannot make.
	svc := secretClients[0]
	claims := liveClientCredentials(t, issuer, tokenEndpoint, serviceClientID(svc), secretForTest(svc))

	if !flatRolesContain(claims["roles"], serviceRole) {
		t.Fatalf("token's `roles` is not a flat array containing %q — got %#v (nested realm_access would be the classic wrong shape)", serviceRole, claims["roles"])
	}
	if !audienceContains(claims["aud"], audience) {
		t.Fatalf("token's `aud` does not carry %q — got %#v", audience, claims["aud"])
	}
	if claims[kindClaim] != agentKind {
		t.Fatalf("token's `%s` is %#v, not %q: the account would read as a person's", kindClaim, claims[kindClaim], agentKind)
	}

	//    And for the worker, by the assertion the preflight signs: Keycloak
	//    checks it with the key sync registered, and stamps the worker's role
	//    and name.
	liveWorkerClaims(t, issuer, tokenEndpoint, localWorker, testWorkerKey(), audience)

	// 3. Idempotent against a real realm, not just a stub — the worker's key
	//    as Keycloak lists it back included.
	rep2, err := syncRealm(base, realm, "admin", pw, audience, 0, 3000, testAccounts())
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if len(rep2.created) != 0 {
		t.Fatalf("second run created %v, want nothing", rep2.created)
	}
	if len(rep2.present) != len(accountServices()) {
		t.Fatalf("second run saw %d present, want %d: updated %v", len(rep2.present), len(accountServices()), rep2.updated)
	}

	// 4. A client of a realm imported before the kind claim — its mapper
	//    removed here — gets it back from sync, as Keycloak takes a mapper
	//    POSTed onto a client, and its next token says it is an agent's.
	have, err := existingClients(base, realm, tok)
	if err != nil {
		t.Fatal(err)
	}
	c := have[serviceClientID(svc)]
	mappers, _ := c.rep["protocolMappers"].([]any)
	removed := false
	for _, m := range mappers {
		mapper, _ := m.(map[string]any)
		if mapper["name"] == agentKindMapperName {
			id, _ := mapper["id"].(string)
			if code := liveAdmin(t, tok, http.MethodDelete, base+"/admin/realms/"+realm+"/clients/"+c.uuid+"/protocol-mappers/models/"+id, nil); code != http.StatusNoContent {
				t.Fatalf("removing the kind mapper: HTTP %d", code)
			}
			removed = true
		}
	}
	if !removed {
		t.Fatalf("Keycloak lists %s with no %q mapper to remove", serviceClientID(svc), agentKindMapperName)
	}
	if claims := liveClientCredentials(t, issuer, tokenEndpoint, serviceClientID(svc), secretForTest(svc)); claims[kindClaim] != nil {
		t.Fatalf("a token minted without the mapper still carries `%s`", kindClaim)
	}
	rep3, err := syncRealm(base, realm, "admin", pw, audience, 0, 3000, testAccounts())
	if err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if len(rep3.updated) != 1 || !strings.Contains(rep3.updated[0], "kind added") {
		t.Fatalf("third run updated %v, want the kind added to %s alone", rep3.updated, serviceClientID(svc))
	}
	if claims := liveClientCredentials(t, issuer, tokenEndpoint, serviceClientID(svc), secretForTest(svc)); claims[kindClaim] != agentKind {
		t.Fatalf("after sync, the token's `%s` is %#v, not %q", kindClaim, claims[kindClaim], agentKind)
	}
}

// A realm from before a worker had its own role alone and a name, brought up to
// date by a start, against a REAL Keycloak: whether it takes a mapper changed
// in place, its type included, and one added; whether the next token then says
// exactly what it must, whichever mapper said otherwise; and whether the
// account is the one it was, since the record names a worker by its subject.
func TestAStartBringsAnOlderRealmUpToDateLive(t *testing.T) {
	base := os.Getenv("XYNOLOG_LIVE_KEYCLOAK")
	pw := os.Getenv("KC_BOOTSTRAP_ADMIN_PASSWORD")
	if base == "" || pw == "" {
		t.Skip("set XYNOLOG_LIVE_KEYCLOAK and KC_BOOTSTRAP_ADMIN_PASSWORD to run")
	}
	base = strings.TrimSuffix(base, "/")
	const realm = "xynolog-oldertest"
	const audience = "did:web:example.test:oldertest"
	const both = `["xynolog-service","xynolog-worker"]`

	// The realm an older launcher made: the document today's renders, its
	// worker's token carrying both roles and no name. Beside it, workers let in
	// by hand, whose tokens get the services' role by other ways: a mapper of
	// another name and type, and a second mapper beside the launcher's own.
	var doc map[string]any
	if err := json.Unmarshal(keycloakRealmJSON(realm, audience, 3000, keycloakAccessTokenLifespan, testAccounts()), &doc); err != nil {
		t.Fatal(err)
	}
	keys := map[string]workerKey{localWorker: testWorkerKey()}
	granted := func(label string, change func(map[string]any) map[string]any) {
		private, err := rsa.GenerateKey(rand.Reader, workerKeyBits)
		if err != nil {
			t.Fatal(err)
		}
		if keys[label], err = workerKeyOf(private); err != nil {
			t.Fatal(err)
		}
		rep := olderWorker(asListed(workerClient(label, keys[label].registeredKey, audience)))
		doc["clients"] = append(doc["clients"].([]any), change(rep))
	}
	clients := doc["clients"].([]any)
	olderWorker(clients[len(clients)-1].(map[string]any))
	granted("same", func(rep map[string]any) map[string]any { return rep })
	granted("typed", func(rep map[string]any) map[string]any {
		rep = unstamped(rep, rolesClaim)
		rep["protocolMappers"] = append(mappersOf(rep), map[string]any{"name": "mine", "protocol": "openid-connect", "protocolMapper": "oidc-usermodel-realm-role-mapper",
			"config": map[string]any{"claim.name": rolesClaim, "multivalued": "true", "jsonType.label": "String", "access.token.claim": "true"}})
		return rep
	})
	granted("doubled", func(rep map[string]any) map[string]any {
		second := stampedClaim{"another", rolesClaim, both, "JSON"}.rendered()
		rep["protocolMappers"] = append(mappersOf(restamped(rep, rolesClaim, `["xynolog-worker"]`)), second)
		return rep
	})

	tok, err := adminToken(base, keycloakAdminUser, pw)
	if err != nil {
		t.Fatalf("admin token: %v", err)
	}
	liveAdmin(t, tok, http.MethodDelete, base+"/admin/realms/"+realm, nil) // leftovers from a failed run
	if code := liveAdmin(t, tok, http.MethodPost, base+"/admin/realms", doc); code != http.StatusCreated {
		t.Fatalf("creating the older realm: HTTP %d", code)
	}
	t.Cleanup(func() { liveAdmin(t, tok, http.MethodDelete, base+"/admin/realms/"+realm, nil) })
	issuer, tokenEndpoint := liveTokenEndpoint(t, base, realm)

	before := map[string]map[string]any{}
	for label, k := range keys {
		claims, err := clientCredentialsClaims(tokenEndpoint, xynolog.KeyCredential{Issuer: issuer, ClientID: workerClientID(label), PrivateKey: k.signer})
		if err != nil {
			t.Fatalf("%s's grant at the older realm: %v", label, err)
		}
		if claims[nameClaim] != nil {
			t.Fatalf("%s has the name %v at the older realm", label, claims[nameClaim])
		}
		before[label] = claims
	}
	if findings := checkServiceAccountClaims("worker", before[localWorker], audience); len(findings) != 2 {
		t.Fatalf("the older realm's worker: %v, want a role too many and no name", findings)
	}

	rep, err := reconcileAccounts(base, realm, tok, audience, testAccounts())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.created) != 0 || len(rep.updated) != len(keys) {
		t.Errorf("created %v and updated %v, want the %d workers updated", rep.created, rep.updated, len(keys))
	}
	for label, k := range keys {
		claims := liveWorkerClaims(t, issuer, tokenEndpoint, label, k, audience)
		if sub := claims["sub"]; sub == nil || sub != before[label]["sub"] {
			t.Errorf("%s's subject is %v, and was %v: the record would take it for another worker", label, sub, before[label]["sub"])
		}
	}

	rep, err = reconcileAccounts(base, realm, tok, audience, testAccounts())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.created)+len(rep.updated) != 0 {
		t.Errorf("the next start changed the realm again: created %v, updated %v", rep.created, rep.updated)
	}
}

// A worker switched off at a knowledge base, against a REAL Keycloak: whether
// its account is then refused a token by the key that opened it, and whether the
// one it gets when it is on again names the same subject, by which the record
// knows its past work. Another worker's account is untouched by it, one that
// another machine's key opens is not taken, and no worker is among the people.
func TestAWorkerSwitchedOffIsLockedLive(t *testing.T) {
	base := os.Getenv("XYNOLOG_LIVE_KEYCLOAK")
	pw := os.Getenv("KC_BOOTSTRAP_ADMIN_PASSWORD")
	if base == "" || pw == "" {
		t.Skip("set XYNOLOG_LIVE_KEYCLOAK and KC_BOOTSTRAP_ADMIN_PASSWORD to run")
	}
	base = strings.TrimSuffix(base, "/")
	const realm = "xynolog-locktest"
	const audience = "did:web:example.test:locktest"

	cloud := anotherMachineWorker(t, "cloud", true)
	accounts := func(cloudOn bool) realmAccounts {
		a := testAccounts()
		w := cloud
		w.on = cloudOn
		a.workers = append(a.workers, w)
		return a
	}
	tok, err := adminToken(base, keycloakAdminUser, pw)
	if err != nil {
		t.Fatalf("admin token: %v", err)
	}
	liveAdmin(t, tok, http.MethodDelete, base+"/admin/realms/"+realm, nil) // leftovers from a failed run
	t.Cleanup(func() { liveAdmin(t, tok, http.MethodDelete, base+"/admin/realms/"+realm, nil) })
	if _, err := ensureRealm(base, realm, pw, keycloakRealmJSON(realm, audience, 3000, keycloakAccessTokenLifespan, testAccounts())); err != nil {
		t.Fatal(err)
	}
	issuer, tokenEndpoint := liveTokenEndpoint(t, base, realm)
	reconciled := func(a realmAccounts) syncReport {
		t.Helper()
		rep, err := reconcileAccounts(base, realm, tok, audience, a)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}

	if rep := reconciled(accounts(true)); !reflect.DeepEqual(rep.created, []string{workerClientID("cloud")}) {
		t.Fatalf("created %v, want cloud's account alone", rep.created)
	}
	subject := liveWorkerClaims(t, issuer, tokenEndpoint, "cloud", cloud.key, audience)["sub"]
	locals := liveWorkerClaims(t, issuer, tokenEndpoint, localWorker, testWorkerKey(), audience)["sub"]
	if subject == nil || subject == locals {
		t.Fatalf("the two workers' subjects are %v and %v, want one each", subject, locals)
	}

	if rep := reconciled(accounts(false)); len(rep.updated) != 1 {
		t.Errorf("switching cloud off updated %v, want its account alone", rep.updated)
	}
	if claims, err := clientCredentialsClaims(tokenEndpoint, xynolog.KeyCredential{Issuer: issuer, ClientID: workerClientID("cloud"), PrivateKey: cloud.key.signer}); err == nil {
		t.Fatalf("a locked account was given a token: %v", claims)
	}
	if rep := reconciled(accounts(false)); len(rep.created)+len(rep.updated) != 0 {
		t.Errorf("the next start changed the realm again: created %v, updated %v", rep.created, rep.updated)
	}
	if now := liveWorkerClaims(t, issuer, tokenEndpoint, localWorker, testWorkerKey(), audience)["sub"]; now != locals {
		t.Errorf("local's subject is %v, and was %v", now, locals)
	}

	reconciled(accounts(true))
	if now := liveWorkerClaims(t, issuer, tokenEndpoint, "cloud", cloud.key, audience)["sub"]; now != subject {
		t.Errorf("on again, cloud's subject is %v, and was %v: the record would take it for another worker", now, subject)
	}

	theirs := testAccounts()
	theirs.workers = append(theirs.workers, anotherMachineWorker(t, "cloud", true))
	var taken notOurs
	if _, err := reconcileAccounts(base, realm, tok, audience, theirs); !errors.As(err, &taken) {
		t.Errorf("another machine's cloud was given this one's account (%v)", err)
	}
	liveWorkerClaims(t, issuer, tokenEndpoint, "cloud", cloud.key, audience)

	if _, err := createUser(base, realm, tok, "ada@example.test", "a-password-for-ada", true); err != nil {
		t.Fatal(err)
	}
	people, err := listRealmUsers(base, realm, tok)
	if err != nil {
		t.Fatal(err)
	}
	if len(people) != 1 || people[0].email != "ada@example.test" {
		t.Errorf("the realm's people are %v, want Ada alone: its other accounts are services' and workers'", people)
	}
}

// liveWorkerClaims: what Keycloak mints for the worker admitted under label,
// holding k. Fails unless the token carries the worker's role alone and calls
// the worker by its client's id.
func liveWorkerClaims(t *testing.T, issuer, tokenEndpoint, label string, k workerKey, audience string) map[string]any {
	t.Helper()
	claims, err := clientCredentialsClaims(tokenEndpoint, xynolog.KeyCredential{Issuer: issuer, ClientID: workerClientID(label), PrivateKey: k.signer})
	if err != nil {
		t.Fatalf("%s's grant: %v — its client does not take its key", workerClientID(label), err)
	}
	if findings := checkServiceAccountClaims("worker", claims, audience); len(findings) > 0 {
		t.Errorf("%s's token: %v", workerClientID(label), findings)
	}
	if roles, want := claims[rolesClaim], []any{workerRole}; !reflect.DeepEqual(roles, want) {
		t.Errorf("%s's token carries the roles %v, want %v", workerClientID(label), roles, want)
	}
	if claims[nameClaim] != workerClientID(label) {
		t.Errorf("%s is called %#v", workerClientID(label), claims[nameClaim])
	}
	return claims
}

func liveAdmin(t *testing.T, token, method, url string, body map[string]any) int {
	t.Helper()
	var r *http.Request
	if body == nil {
		r, _ = http.NewRequest(method, url, nil)
	} else {
		b, _ := json.Marshal(body)
		r, _ = http.NewRequest(method, url, bytes.NewReader(b))
		r.Header.Set("content-type", "application/json")
	}
	r.Header.Set("Authorization", "Bearer "+token)
	resp, err := adminHTTP.Do(r)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// liveTokenEndpoint: the realm's issuer as it names itself, and its token
// endpoint asked there — where the services sign in and the preflight proves
// their credentials — not at base, where the test administers the realm. A
// Keycloak run as the launcher runs it has its hostname fixed at the issuer's
// origin, and admits a key's assertion only for a token endpoint under that
// name, though its discovery asked at base names the token endpoint at base.
func liveTokenEndpoint(t *testing.T, base, realm string) (issuer, tokenEndpoint string) {
	t.Helper()
	at := base + "/realms/" + realm + "/.well-known/openid-configuration"
	resp, err := preflightHTTP.Get(at)
	if err != nil {
		t.Fatalf("discovery at %s: %v", at, err)
	}
	defer resp.Body.Close()
	var doc struct {
		Issuer string `json:"issuer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil || doc.Issuer == "" {
		t.Fatalf("discovery at %s names no issuer (HTTP %d): %v", at, resp.StatusCode, err)
	}
	eps, err := discoverEndpoints(doc.Issuer)
	if err != nil {
		t.Fatalf("discovery at the issuer's own name, %s: %v", doc.Issuer, err)
	}
	return doc.Issuer, eps.token
}

func liveClientCredentials(t *testing.T, issuer, tokenEndpoint, clientID, secret string) map[string]any {
	t.Helper()
	claims, err := clientCredentialsClaims(tokenEndpoint,
		xynolog.SecretCredential{Issuer: issuer, ClientID: clientID, ClientSecret: secret})
	if err != nil {
		t.Fatalf("client-credentials grant for %s: %v — the client sync created is not one Keycloak will mint for", clientID, err)
	}
	fmt.Printf("    live token claims: roles=%v aud=%v\n", claims["roles"], claims["aud"])
	return claims
}
