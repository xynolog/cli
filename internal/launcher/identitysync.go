package launcher

// identitysync.go — bringing a realm that exists up to date with what this
// launcher needs of it.
//
// A realm is created once, by the first start that finds it absent, and it
// holds people's accounts, so it is never made again: one that predates a
// client, or a claim on one, is reconciled in place, through the admin API.
//
//   - reconcileAccounts, the services' and the workers' accounts: by every
//     start, and by `xynolog identity sync`.
//   - syncRealm, which adds what people sign in through and the lifetime of a
//     token: by the command alone.
//
// CONFIGURATION ONLY, NEVER A PERSON'S ACCOUNT, and it deletes nothing. That is
// the property that makes it safe to run against a deployment with real users,
// and it is asserted rather than merely intended
// (`TestIdentitySyncTouchesNoAccounts`).
//
// A client it creates comes from `serviceAccountClient` or `workerClient`, and
// a claim it brings up to date from the same statement of it (stampedClaim).
// Restating either here would be a mirror of the realm document.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"
)

var adminHTTP = &http.Client{Transport: launcherTransport, Timeout: 15 * time.Second}

// syncReport: what one reconciliation did, for the operator to read back.
type syncReport struct {
	created []string
	present []string
	updated []string // "<client>: what changed", and "<realm>: …" for realm settings
}

// syncRealm reconciles everything the preflight can detect.
//
// The pairing is the point: every finding `preflightIdentity` and
// `verifyPublicClients` can produce needs a remedy here, or the promise that a
// realm change costs a line in one function instead of a paragraph of console
// steps holds for missing clients and nothing else.
//
// It deletes no client and no mapper, drops no redirect URI a deployment
// added, and never reads or writes a person's account.
func syncRealm(adminBase, realm, adminUser, adminPass, audience string, lifespan, browserPort int, accounts realmAccounts) (syncReport, error) {
	base := strings.TrimSuffix(adminBase, "/")
	token, err := adminToken(base, adminUser, adminPass)
	if err != nil {
		return syncReport{}, err
	}
	rep, err := reconcileAccounts(base, realm, token, audience, accounts)
	if err != nil {
		return rep, err
	}
	if err := reconcilePublicClients(base, realm, token, browserPort, &rep); err != nil {
		return rep, err
	}
	if err := reconcileRealmSettings(base, realm, token, lifespan, &rep); err != nil {
		return rep, err
	}
	return rep, nil
}

// reconcilePublicClients: the two registrations people sign in through.
//
// Three fields, each of which the preflight refuses or warns on: the loopback
// redirect URIs that let the Browser's document name any port (RFC 8252
// §7.3), the Browser's web origins, and the implicit flow, which hands the
// access token back in a redirect fragment.
func reconcilePublicClients(base, realm, token string, browserPort int, rep *syncReport) error {
	clients, err := existingClients(base, realm, token)
	if err != nil {
		return err
	}
	for _, id := range []string{xynolog.BrowserClientID, xynolog.ScriptClientID} {
		c, ok := clients[id]
		if !ok {
			continue // absent is a preflight refusal, not something to invent here
		}
		patch := map[string]any{}
		var changes []string

		if implicit, _ := c.rep["implicitFlowEnabled"].(bool); implicit {
			patch["implicitFlowEnabled"] = false
			changes = append(changes, "implicit flow disabled")
		}
		if id == xynolog.BrowserClientID {
			have := stringsOf(c.rep["redirectUris"])
			missing := []string{}
			for _, want := range loopbackRedirectUris() {
				if !slices.Contains(have, want) {
					missing = append(missing, want)
				}
			}
			if len(missing) > 0 {
				// APPENDED, never replaced: an entry somebody added is theirs,
				// and this command cannot re-derive it.
				patch["redirectUris"] = append(append([]string{}, have...), missing...)
				changes = append(changes, "loopback redirect URIs added ("+strings.Join(missing, ", ")+")")
			}

			// Web origins are a SEPARATE list matched by a separate rule: CORS
			// origins are compared exactly, so the port belongs here even
			// though the redirect URIs above deliberately omit it. A realm
			// carrying `"+"` derives its origins from those portless redirects
			// and so allows the Browser's origin nowhere — the token exchange
			// is refused and sign-in dies after a redirect that worked.
			haveOrigins := stringsOf(c.rep["webOrigins"])
			missingOrigins := []string{}
			for _, want := range loopbackWebOrigins(browserPort) {
				if !slices.Contains(haveOrigins, want) {
					missingOrigins = append(missingOrigins, want)
				}
			}
			if len(missingOrigins) > 0 {
				// Appended for the same reason, and `"+"` is left in place:
				// removing it would drop an origin somebody else's entry derives.
				patch["webOrigins"] = append(append([]string{}, haveOrigins...), missingOrigins...)
				changes = append(changes, "browser web origins added ("+strings.Join(missingOrigins, ", ")+")")
			}
		}
		if len(patch) == 0 {
			continue
		}
		if err := updateClient(base, realm, token, c.uuid, patch); err != nil {
			return fmt.Errorf("updating %s: %w", id, err)
		}
		rep.updated = append(rep.updated, id+": "+strings.Join(changes, "; "))
	}
	return nil
}

// reconcileRealmSettings: the access-token lifetime, which IS the revocation
// window. The preflight can only observe it (`exp - iat` on a token it just
// minted) and warn; with admin credentials it is a field, and fixable.
func reconcileRealmSettings(base, realm, token string, want int, rep *syncReport) error {
	if want <= 0 {
		return nil // nothing configured; the realm's own value stands
	}
	req, _ := http.NewRequest(http.MethodGet, base+"/admin/realms/"+realm, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := adminHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("reading the realm settings: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("reading the realm settings: HTTP %d", resp.StatusCode)
	}
	var cfg map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
		return fmt.Errorf("parsing the realm settings: %w", err)
	}
	have, ok := cfg["accessTokenLifespan"].(float64)
	if ok && int(have) == want {
		return nil
	}
	b, _ := json.Marshal(map[string]any{"accessTokenLifespan": want})
	put, _ := http.NewRequest(http.MethodPut, base+"/admin/realms/"+realm, bytes.NewReader(b))
	put.Header.Set("Authorization", "Bearer "+token)
	put.Header.Set("content-type", "application/json")
	pr, err := adminHTTP.Do(put)
	if err != nil {
		return fmt.Errorf("setting accessTokenLifespan: %w", err)
	}
	defer pr.Body.Close()
	if pr.StatusCode != http.StatusNoContent && pr.StatusCode != http.StatusOK {
		return fmt.Errorf("setting accessTokenLifespan: HTTP %d", pr.StatusCode)
	}
	rep.updated = append(rep.updated, fmt.Sprintf("<realm>: accessTokenLifespan %v → %d", cfg["accessTokenLifespan"], want))
	return nil
}

func stringsOf(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func updateClient(base, realm, token, uuid string, patch map[string]any) error {
	b, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	req, _ := http.NewRequest(http.MethodPut, base+"/admin/realms/"+realm+"/clients/"+uuid, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("content-type", "application/json")
	resp, err := adminHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// reconcileClaim brings the token of the account whose client is c to say want.
// What counts is what the token says, so it looks at every mapper that stamps
// the claim, under whatever name, and at the launcher's own, whatever that was
// made to stamp: each comes to be the mapper the realm document renders, in
// place, keeping its id and its name. Two that disagreed would leave it to
// their order which is right. None is deleted, and one is added where none is.
//
// A mapper is a sub-resource with its own endpoint: a client-level PUT does
// not reach it.
//
// Returns what changed, for the report; "" when the token says it already.
func reconcileClaim(base, realm, token string, c existingClient, want stampedClaim) (string, error) {
	rendered := want.rendered()
	config := rendered["config"].(map[string]string)
	stamped, changed, was := false, false, ""
	mappers, _ := c.rep["protocolMappers"].([]any)
	for _, m := range mappers {
		mapper, _ := m.(map[string]any)
		have, _ := mapper["config"].(map[string]any)
		stamps := have["claim.name"] == want.claim
		if !stamps && mapper["name"] != want.mapper {
			continue
		}
		stamped = true
		agrees := mapper["protocolMapper"] == rendered["protocolMapper"]
		for k, v := range config {
			agrees = agrees && have[k] == v
		}
		if agrees {
			continue
		}
		id, _ := mapper["id"].(string)
		if id == "" {
			return "", fmt.Errorf("the mapper %v carries no id to update it by", mapper["name"])
		}
		updated := maps.Clone(rendered)
		updated["id"], updated["name"] = id, mapper["name"]
		if err := updateClientMapper(base, realm, token, c.uuid, id, updated); err != nil {
			return "", err
		}
		changed = true
		if value, _ := have["claim.value"].(string); stamps && value != "" && value != want.value {
			was = " (was " + want.shown(value) + ")"
		}
	}
	if !stamped {
		if err := createClientMapper(base, realm, token, c.uuid, rendered); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s added (%s)", want.claim, want.shown(want.value)), nil
	}
	if !changed {
		return "", nil
	}
	return fmt.Sprintf("%s now %s%s", want.claim, want.shown(want.value), was), nil
}

// createClientMapper: POST one protocol mapper onto a client.
func createClientMapper(base, realm, token, uuid string, mapper map[string]any) error {
	b, err := json.Marshal(mapper)
	if err != nil {
		return err
	}
	req, _ := http.NewRequest(http.MethodPost,
		base+"/admin/realms/"+realm+"/clients/"+uuid+"/protocol-mappers/models", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("content-type", "application/json")
	resp, err := adminHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// 409 is success for our purposes, as createClient's: the mapper appeared
	// between the list and the create.
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// updateClientMapper: PUT one protocol mapper by id. Keycloak wants the whole
// representation back, id included.
func updateClientMapper(base, realm, token, uuid, mapperID string, mapper map[string]any) error {
	b, err := json.Marshal(mapper)
	if err != nil {
		return err
	}
	req, _ := http.NewRequest(http.MethodPut,
		base+"/admin/realms/"+realm+"/clients/"+uuid+"/protocol-mappers/models/"+mapperID, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("content-type", "application/json")
	resp, err := adminHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// notOurs: the account a worker of this machine's is to have holds a key this
// machine never gave it.
type notOurs struct{ name, thumbprint string }

func (e notOurs) Error() string {
	return fmt.Sprintf("%s holds the key %s, which this machine did not give it: it is a worker's that somebody else runs, or this machine's from before its key was made again", workerClientID(e.name), e.thumbprint)
}

// failAccounts says that what failed, by err. One that is notOurs is said with
// both ways out: somebody else's worker has the name, or this machine lost the
// key the account holds.
func failAccounts(u *UI, what string, err error) {
	var taken notOurs
	if !errors.As(err, &taken) {
		u.Fail("%s: %v", what, err)
		return
	}
	u.Refuse(api.ControlErrorCodeWorkerNameTaken, "%s: %v", what, err)
	fmt.Fprintf(os.Stderr, "  If somebody else runs that worker, switch this machine's off here, and use one with a name of its own:\n")
	fmt.Fprintf(os.Stderr, "    xynolog worker kb remove --worker %s\n", taken.name)
	fmt.Fprintf(os.Stderr, "    xynolog worker add <name> --inference <provider>\n")
	fmt.Fprintf(os.Stderr, "  If it was this machine's, give the account the key this machine has now:\n")
	fmt.Fprintf(os.Stderr, "    xynolog worker key --worker %s > worker-key.json\n", taken.name)
	fmt.Fprintf(os.Stderr, "    xynolog identity grant %s --key worker-key.json\n", taken.name)
}

// reconcileAccounts brings every account of Xynolog's own at realm to what
// the realm document states: each service's, each of this machine's workers',
// and that of each worker a grant let in. One of this knowledge base's that
// the realm lacks is created. One it holds may predate a claim, or a role's
// coming off it, so its claims are reconciled (reconcileClaim).
//
// An account of this machine's worker, known by its key and not its name,
// comes to hold the worker's present key, and is enabled where the worker is
// on and locked where it is off. One that holds a key this machine never gave
// it is not taken: every machine starts often, and two at one realm would take
// it in turn. Nothing is changed then (notOurs). A granted worker's key and
// whether it is enabled are not this machine's to say, and a service's secret
// never is reconciled: the launcher cannot know what the realm holds.
func reconcileAccounts(base, realm, token, audience string, accounts realmAccounts) (syncReport, error) {
	have, err := existingClients(base, realm, token)
	if err != nil {
		return syncReport{}, err
	}
	for _, w := range accounts.on() {
		if c, held := have[workerClientID(w.name)]; held && !accounts.ours(w.name, c.thumbprint()) {
			return syncReport{}, notOurs{w.name, c.thumbprint()}
		}
	}
	var rep syncReport
	for _, svc := range secretClients {
		if err := reconcileAccount(base, realm, token, have, serviceAccountClient(svc, accounts.secrets[svc], audience), accountClaims(svc), nil, &rep); err != nil {
			return rep, err
		}
	}
	on := map[string]bool{}
	for _, w := range accounts.on() {
		on[w.name] = true
		if err := reconcileAccount(base, realm, token, have, workerClient(w.name, w.key.registeredKey, audience), workerClaims(w.name), &w.key.registeredKey, &rep); err != nil {
			return rep, err
		}
	}
	for _, name := range workersHeld(have) {
		if on[name] {
			continue
		}
		c := have[workerClientID(name)]
		if err := reconcileHeld(base, realm, token, workerClientID(name), c, workerClaims(name), nil, &rep); err != nil {
			return rep, err
		}
		if accounts.ours(name, c.thumbprint()) {
			if err := lockAccount(base, realm, token, workerClientID(name), c, &rep); err != nil {
				return rep, err
			}
		}
	}
	return rep, nil
}

// lockAccount locks the account whose client the realm holds as c, under id:
// it signs in no more, and a token it holds runs out within the realm's
// lifetime. It stays the same account, for when it is unlocked.
func lockAccount(base, realm, token, id string, c existingClient, rep *syncReport) error {
	if !c.enabled() {
		return nil
	}
	if err := updateClient(base, realm, token, c.uuid, map[string]any{"enabled": false}); err != nil {
		return fmt.Errorf("locking %s: %w", id, err)
	}
	rep.updated = append(rep.updated, id+": locked, since the worker is off here")
	return nil
}

// reconcileAccount: the account whose client the realm document renders as
// client, with claims: created when the realm lacks it, else brought to them
// (reconcileHeld).
func reconcileAccount(base, realm, token string, have map[string]existingClient, client map[string]any, claims []stampedClaim, key *registeredKey, rep *syncReport) error {
	id := client["clientId"].(string)
	if c, ok := have[id]; ok {
		return reconcileHeld(base, realm, token, id, c, claims, key, rep)
	}
	if err := createClient(base, realm, token, client); err != nil {
		return fmt.Errorf("creating %s: %w", id, err)
	}
	rep.created = append(rep.created, id)
	return nil
}

// reconcileHeld brings c, the client the realm holds as id, to claims, and,
// when a key is given, to that key and enabled.
func reconcileHeld(base, realm, token, id string, c existingClient, claims []stampedClaim, key *registeredKey, rep *syncReport) error {
	var changes []string
	for _, claim := range claims {
		change, err := reconcileClaim(base, realm, token, c, claim)
		if err != nil {
			return fmt.Errorf("updating %s: %s: %w", id, claim.claim, err)
		}
		if change != "" {
			changes = append(changes, change)
		}
	}
	if key != nil {
		admitted, err := reconcileWorkerKey(base, realm, token, c, *key)
		if err != nil {
			return fmt.Errorf("updating %s: %w", id, err)
		}
		changes = append(changes, admitted...)
	}
	if len(changes) == 0 {
		rep.present = append(rep.present, id)
	} else {
		rep.updated = append(rep.updated, id+": "+strings.Join(changes, "; "))
	}
	return nil
}

// reconcileWorkerKey brings a worker's client to k, and enabled: its public
// half is no secret, so the launcher knows what the realm should hold — this
// machine's key for its own worker, the key a grant names for another. A new
// key replaces the old on the same client, so the worker keeps its account.
//
// Returns what changed, for the report.
func reconcileWorkerKey(base, realm, token string, c existingClient, k registeredKey) ([]string, error) {
	want := workerKeyAttributes(k)
	attributes, _ := c.rep["attributes"].(map[string]any)
	authenticator, _ := c.rep["clientAuthenticatorType"].(string)
	agrees := authenticator == clientJWT
	for name, value := range want {
		if have, _ := attributes[name].(string); have != value {
			agrees = false
		}
	}
	patch := map[string]any{}
	var changes []string
	if !agrees {
		patch["clientAuthenticatorType"], patch["attributes"] = clientJWT, want
		changes = append(changes, fmt.Sprintf("key now %s (was %s)", k.thumbprint, cmp.Or(c.thumbprint(), "none")))
	}
	if !c.enabled() {
		patch["enabled"] = true
		changes = append(changes, "unlocked")
	}
	if len(patch) == 0 {
		return nil, nil
	}
	return changes, updateClient(base, realm, token, c.uuid, patch)
}

// workersHeld: the name of every worker whose client is in have, sorted.
func workersHeld(have map[string]existingClient) []string {
	var names []string
	for id := range have {
		if name, worker := strings.CutPrefix(id, workerClientPrefix); worker {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// adminToken: the bootstrap admin's password grant against the MASTER realm,
// which is where Keycloak's own admin lives — not the KB's realm.
func adminToken(base, user, pass string) (string, error) {
	form := url.Values{
		"grant_type": {"password"},
		"client_id":  {"admin-cli"},
		"username":   {user},
		"password":   {pass},
	}
	resp, err := adminHTTP.PostForm(base+"/realms/master/protocol/openid-connect/token", form)
	if err != nil {
		return "", fmt.Errorf("reaching Keycloak for an admin token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Keycloak says why; only `invalid_grant` is the credentials. "HTTPS
		// required" (403) is the master realm refusing plain HTTP from an
		// address it does not count as private — see openAdminToThisMachine.
		var refusal struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&refusal)
		if refusal.Error == "invalid_grant" {
			return "", fmt.Errorf("the bootstrap admin login was refused (%s) — is KC_BOOTSTRAP_ADMIN_PASSWORD the one this realm's database was created with?", refusal.Description)
		}
		return "", fmt.Errorf("the bootstrap admin login was refused: HTTP %d %s (%s) — Keycloak's master realm takes plain HTTP only from an address it counts as private; `xynolog start` opens it to this machine, and warns when it cannot", resp.StatusCode, refusal.Error, refusal.Description)
	}
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.AccessToken == "" {
		return "", fmt.Errorf("the admin token response carried no access_token")
	}
	return body.AccessToken, nil
}

// existingClient: what the realm holds for one clientId. The uuid is
// the admin API's own key, needed to update it; the representation is what a
// reconciliation compares against.
type existingClient struct {
	uuid string
	rep  map[string]any
}

// thumbprint: the key a worker's client names its assertions' key by; "" for
// one that holds none.
func (c existingClient) thumbprint() string {
	attributes, _ := c.rep["attributes"].(map[string]any)
	kid, _ := attributes["jwt.credential.kid"].(string)
	return kid
}

// enabled: whether the realm lets the client sign in. Keycloak states it of
// every client.
func (c existingClient) enabled() bool {
	enabled, _ := c.rep["enabled"].(bool)
	return enabled
}

func existingClients(base, realm, token string) (map[string]existingClient, error) {
	req, _ := http.NewRequest(http.MethodGet, base+"/admin/realms/"+realm+"/clients", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := adminHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("listing the realm's clients: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("listing the realm's clients: HTTP %d", resp.StatusCode)
	}
	var clients []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&clients); err != nil {
		return nil, fmt.Errorf("reading the realm's client list: %w", err)
	}
	have := map[string]existingClient{}
	for _, c := range clients {
		id, _ := c["clientId"].(string)
		uuid, _ := c["id"].(string)
		if id != "" {
			have[id] = existingClient{uuid: uuid, rep: c}
		}
	}
	return have, nil
}

func createClient(base, realm, token string, client map[string]any) error {
	b, err := json.Marshal(client)
	if err != nil {
		return err
	}
	req, _ := http.NewRequest(http.MethodPost, base+"/admin/realms/"+realm+"/clients", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("content-type", "application/json")
	resp, err := adminHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// 409 is success for our purposes: the client appeared between the list
	// and the create. Reconciliation converges; it does not race to an error.
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
