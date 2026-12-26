package launcher

// preflight.go — prove the service accounts work BEFORE anything tries to use
// them.
//
// A service credential lives in two stores with independent lifecycles — a
// file per root, and a realm created by the FIRST START AND NEVER AGAIN — and
// the token's SHAPE matters as well as its value. A start brings a realm the
// launcher runs up to date before this asks (updateAccounts), which it cannot
// do for a secret, nor at an issuer somebody else runs.
//
// So a start can hand six services credentials the realm has never seen, and
// the only symptom is six services failing to authenticate with nothing
// obviously wrong in the config. This turns that into one refusal that names
// the client and the likely cause.
//
// It does NOT verify signatures. That is the gateway's job, against the
// issuer's published keys; this is a configuration check and decodes the
// token without trusting it.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	xynolog "github.com/xynolog/sdk/go"
)

// serviceAccountFinding: one thing wrong with one account. A finding exists
// only when something is wrong — a clean realm produces none. Every one but
// accountUnnamed refuses the start.
type serviceAccountFinding struct {
	svc    string // the bare service name, e.g. "weaver"
	cause  accountCause
	reason string
	fix    string // what an operator does about it; may be empty
}

// accountCause: what is wrong, as far as it decides who can put it right
// (sayAccountRepairs).
type accountCause int

const (
	issuerSilent   accountCause = iota // the issuer did not answer
	signInRefused                      // no such client, or another secret or key on it
	claimsWrong                        // signed in, and its token does not say what it must
	accountUnnamed                     // a worker whose token does not say what it is called
)

// realmAccess: what a start could do about the accounts at its issuer.
type realmAccess int

const (
	realmElsewhere realmAccess = iota // somebody else runs the issuer
	realmClosed                       // the launcher runs it, and its admin refused this start
	realmOpened                       // the launcher runs it, and this start has just brought its accounts up to date
)

func (f serviceAccountFinding) String() string {
	s := serviceClientID(f.svc) + ": " + f.reason
	if f.fix != "" {
		s += " — " + f.fix
	}
	return s
}

// preflightHTTP: short. The realm answered its own health gate moments ago, so
// a slow answer here is a symptom, not something to wait out.
var preflightHTTP = &http.Client{Transport: launcherTransport, Timeout: 10 * time.Second}

// preflightNoRedirect: the same, for the authorization probe. See
// authorizationProbe on why a redirect must not be followed.
var preflightNoRedirect = &http.Client{
	Transport:     launcherTransport,
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// verifyServiceAccounts performs the client-credentials grant for every entry
// in `secretClients`, and for the shared worker by an assertion signed with
// its key, against `issuerBase`, and checks what comes back.
//
// `issuerBase` is the issuer the services sign in at, as their documents name
// it (placement.issuer), and not where the launcher reaches its own Keycloak
// for its waits and its administration (keycloakBase). A secret proves
// itself at any address, but a key's assertion names the token endpoint it is
// for: a Keycloak whose hostname is fixed admits one only under that name,
// while its discovery, asked at another address, names the token endpoint
// there. Asked at localhost, it refuses the worker's key for a realm the
// worker signs in at. The launcher dials keycloak.localhost at loopback
// (launcherTransport), and an issuer behind the proxy where everyone dials it.
func verifyServiceAccounts(issuerBase, audience string, accounts realmAccounts) ([]serviceAccountFinding, int) {
	eps, err := discoverEndpoints(issuerBase)
	endpoint := eps.token
	if err != nil {
		// One finding, not six: the issuer is the common cause, and six copies
		// of the same sentence buries it.
		return []serviceAccountFinding{{
			svc:    secretClients[0],
			cause:  issuerSilent,
			reason: fmt.Sprintf("OIDC discovery at %s failed: %v", issuerBase, err),
			fix:    "is the issuer reachable from this host?",
		}}, 0
	}

	var findings []serviceAccountFinding
	observedLifespan := 0
	// Two causes for a refusal, and the grant cannot tell them apart: Keycloak
	// answers `invalid_client` for both. So the finding names both, and what to
	// do about it depends on who runs the realm — see sayAccountRepairs.
	check := func(svc string, claims map[string]any, err error, fix string) {
		if err != nil {
			findings = append(findings, serviceAccountFinding{svc: svc, cause: signInRefused, reason: err.Error(), fix: fix})
			return
		}
		if observedLifespan == 0 {
			observedLifespan = tokenLifespan(claims)
		}
		findings = append(findings, checkServiceAccountClaims(svc, claims, audience)...)
	}
	for _, svc := range secretClients {
		claims, err := clientCredentialsClaims(endpoint, xynolog.SecretCredential{Issuer: issuerBase, ClientID: serviceClientID(svc), ClientSecret: accounts.secrets[svc]})
		check(svc, claims, err, "the realm has no such client, or its secret differs")
	}
	claims, err := clientCredentialsClaims(endpoint, xynolog.KeyCredential{Issuer: issuerBase, ClientID: serviceClientID("worker"), PrivateKey: accounts.worker.signer})
	check("worker", claims, err, "the realm has no such client, or it holds another key than the worker's")
	return findings, observedLifespan
}

// tokenLifespan: `exp - iat`, the lifetime the realm actually stamped. 0 when
// either claim is missing or the arithmetic is nonsense.
//
// This is the only reading of the realm's accessTokenLifespan available without
// administrator credentials, and it is a faithful one for THESE tokens: a
// client-credentials grant has no session behind it, so nothing caps the
// lifetime below the realm's setting the way an SSO idle timeout can for a
// person's token. The clients the launcher writes set no per-client override.
func tokenLifespan(claims map[string]any) int {
	num := func(k string) (int, bool) {
		f, ok := claims[k].(float64) // encoding/json decodes every number as float64
		return int(f), ok
	}
	iat, okIat := num("iat")
	exp, okExp := num("exp")
	if !okIat || !okExp || exp <= iat {
		return 0
	}
	return exp - iat
}

// checkServiceAccountClaims: everything wrong with a token this realm mints
// for svc's account. The services that receive it decide by its roles and its
// audience whether to accept it, and name its bearer as an agent by its kind
// and as this worker by its name.
func checkServiceAccountClaims(svc string, claims map[string]any, audience string) []serviceAccountFinding {
	var findings []serviceAccountFinding
	find := func(cause accountCause, fix, reason string, args ...any) {
		findings = append(findings, serviceAccountFinding{svc: svc, cause: cause, reason: fmt.Sprintf(reason, args...), fix: fix})
	}
	// Its own roles, each of them, and none of the others' (accountRoles). A
	// role Xynolog does not know is the deployment's own business.
	for _, role := range accountRoles(svc) {
		nested, _ := claims["realm_access"].(map[string]any)
		switch {
		case flatRolesContain(claims[rolesClaim], role):
		case flatRolesContain(nested["roles"], role):
			// Naming this case is the point: it is the one wrong shape that
			// looks right in the Keycloak console.
			find(claimsWrong, "the client's hardcoded-claim mapper must name the claim `roles`",
				"the token carries %q in the nested realm_access.roles, not in the flat `roles` claim the gateway reads", role)
		case role == workerRole:
			find(claimsWrong, "", "the token's `roles` lacks %q, so this worker can never claim a job", role)
		default:
			find(claimsWrong, "", "the token's `roles` lacks %q, so no service of this stack would take it", role)
		}
	}
	for _, role := range rolesOfOthers(svc) {
		if flatRolesContain(claims[rolesClaim], role) {
			find(claimsWrong, "", "the token's `roles` holds %q, and an account carries only its own role", role)
		}
	}
	if !audienceContains(claims["aud"], audience) {
		find(claimsWrong, "the realm's audience mapper names a different knowledge base",
			"the token's `aud` does not carry this knowledge base's resource identity (%s)", audience)
	}
	// Without its kind the token reads as a person's, and its bearer is named
	// as one.
	if kind, _ := claims[kindClaim].(string); kind != agentKind {
		find(claimsWrong, "a hardcoded-claim mapper on the client stamps it",
			"the token carries no `%s` of %q, by which an agent's account is told from a person's", kindClaim, agentKind)
	}
	if name, _ := claims[nameClaim].(string); svc == "worker" && strings.TrimSpace(name) == "" {
		find(accountUnnamed, "", "the token carries no `%s`, so nothing says what this worker is called", nameClaim)
	}
	return findings
}

// publicClientFinding: one human-facing client's problem. `warnOnly` findings
// describe a realm that works but is older than a change to it — the stack runs,
// so saying so and continuing beats refusing to start an otherwise healthy
// deployment.
type publicClientFinding struct {
	clientID string
	reason   string
	fix      string
	warnOnly bool
}

func (f publicClientFinding) String() string {
	s := f.clientID + ": " + f.reason
	if f.fix != "" {
		s += " — " + f.fix
	}
	return s
}

// loopbackCallbacks: a callback under each of loopbackRedirectUris, on a port no
// realm names, since an application listens on whatever port is free. The realm
// matches these as strings, and nothing listens on them during the probe.
func loopbackCallbacks() []string {
	var callbacks []string
	for _, uri := range loopbackRedirectUris() {
		callbacks = append(callbacks, strings.TrimSuffix(uri, "/*")+":61234/callback")
	}
	return callbacks
}

// The two response types these probes ask for. `code` is the flow an
// application must use; `token` is the one it must not be offered.
const (
	responseCode  = "code"
	responseToken = "token"
)

// verifyPublicClients proves the two clients PEOPLE authenticate through.
//
// verifyServiceAccounts covers the six machine identities and says nothing about
// whether anyone can log in: a realm missing `xynolog-browser` passes it and
// starts a stack no application can sign a person in to. These clients are
// public — no secret, so no client-credentials grant to run — and are instead
// probed on the very endpoints a real sign-in uses, with no credential involved.
//
// Existence is decided by the DEVICE endpoint for both, because it answers JSON
// with documented OAuth error codes: `invalid_client` means the realm has no
// such client, while a client that exists but may not use the grant is refused
// as `unauthorized_client`. That distinction is unavailable from the
// authorization endpoint, which renders an HTML error page for either.
func verifyPublicClients(issuerBase string) []publicClientFinding {
	eps, err := discoverEndpoints(issuerBase)
	if err != nil {
		return []publicClientFinding{{
			clientID: xynolog.BrowserClientID,
			reason:   fmt.Sprintf("OIDC discovery at %s failed: %v", issuerBase, err),
			fix:      "is the issuer reachable from this host?",
		}}
	}

	var findings []publicClientFinding

	// `xynolog-cli` — the device grant, which is how a script or the launcher
	// itself signs a person in. 200 is the only passing answer: it means the
	// client exists AND may use the grant.
	if eps.device == "" {
		findings = append(findings, publicClientFinding{
			clientID: xynolog.ScriptClientID,
			reason:   "the issuer publishes no device_authorization_endpoint",
			fix:      "`xynolog login` cannot work against this issuer",
		})
	} else {
		switch code, oauthErr, err := deviceGrantProbe(eps.device, xynolog.ScriptClientID); {
		case err != nil:
			findings = append(findings, publicClientFinding{clientID: xynolog.ScriptClientID, reason: err.Error()})
		case code == http.StatusOK:
			// exists, and the grant is enabled
		case oauthErr == "invalid_client":
			findings = append(findings, publicClientFinding{
				clientID: xynolog.ScriptClientID,
				reason:   "the realm has no such client",
				fix:      "a realm created before this client existed will not have it",
			})
		default:
			findings = append(findings, publicClientFinding{
				clientID: xynolog.ScriptClientID,
				reason:   fmt.Sprintf("device authorization refused (HTTP %d, %s)", code, oauthErr),
				fix:      "the client exists but may not use the device grant",
			})
		}
	}

	// `xynolog-browser` — existence first, so a missing client is not reported
	// as a redirect problem.
	browserExists := true
	if eps.device != "" {
		if _, oauthErr, err := deviceGrantProbe(eps.device, xynolog.BrowserClientID); err == nil && oauthErr == "invalid_client" {
			browserExists = false
			findings = append(findings, publicClientFinding{
				clientID: xynolog.BrowserClientID,
				reason:   "the realm has no such client",
				fix:      "a realm created before this client existed will not have it; no application could sign a person in",
			})
		}
	}

	if browserExists && eps.authorization == "" {
		findings = append(findings, publicClientFinding{
			clientID: xynolog.BrowserClientID,
			reason:   "the issuer publishes no authorization_endpoint",
			fix:      "no application could sign a person in at this issuer",
		})
	} else if browserExists {
		accepted, refused, err := probeCallbacks(eps.authorization)
		if err != nil {
			findings = append(findings, publicClientFinding{clientID: xynolog.BrowserClientID, reason: err.Error()})
		}
		if len(refused) > 0 {
			// A warning: `xynolog login` signs a person in with no redirect.
			unknown := ""
			if accepted == "" {
				unknown = ", so whether it allows the implicit flow and requires PKCE cannot be asked"
			}
			findings = append(findings, publicClientFinding{
				clientID: xynolog.BrowserClientID,
				warnOnly: true,
				reason:   "the realm will not redirect to " + strings.Join(refused, " or to ") + unknown,
				fix:      "an application takes the answer to a sign-in at a loopback address, on whatever port is free (RFC 8252 §7.3), and could sign nobody in there. Run `xynolog identity sync`, or register " + strings.Join(loopbackRedirectUris(), " and ") + " on the client",
			})
		}
		if accepted != "" {
			// The IMPLICIT flow returns the access token in the redirect
			// FRAGMENT, where browser history and any script on the page can
			// read it. A realm with it disabled refuses `response_type=token`
			// outright; one that allows it serves the login page. Fatal rather
			// than a warning: its neighbours here describe a realm that is
			// merely behind, while this one is a live way to leak a bearer
			// token, and a stack that starts is a stack that leaks it.
			if code, err := authorizationProbe(eps.authorization, xynolog.BrowserClientID, accepted, responseToken, withoutPKCE); err == nil && code == http.StatusOK {
				findings = append(findings, publicClientFinding{
					clientID: xynolog.BrowserClientID,
					reason:   "the realm allows the IMPLICIT flow — an authorization request with response_type=token is accepted",
					fix:      "set `implicitFlowEnabled` to false on this client; the access token would come back in a redirect fragment rather than through the code exchange",
				})
			}
			// PKCE must be REQUIRED, not merely supported. A realm that
			// enforces it answers an authorization request carrying no code
			// challenge with an error; one that does not serves the login page,
			// and the code flow is then interceptable for a public client that
			// holds no secret.
			if code, err := authorizationProbe(eps.authorization, xynolog.BrowserClientID, accepted, responseCode, withoutPKCE); err == nil && code == http.StatusOK {
				findings = append(findings, publicClientFinding{
					clientID: xynolog.BrowserClientID,
					warnOnly: true,
					reason:   "the realm does not REQUIRE PKCE — an authorization request carrying no code challenge is accepted",
					fix:      "set `pkce.code.challenge.method` to S256 on the client; this client holds no secret, so PKCE is what binds the code to its requester",
				})
			}
		}
	}

	// Neither client may accept a password at the token endpoint. The
	// resource-owner grant hands a public client someone's password directly —
	// no browser, nothing phishing-resistant, and it walks straight past the
	// realm's required actions, including the first-sign-in profile form.
	for _, id := range []string{xynolog.BrowserClientID, xynolog.ScriptClientID} {
		oauthErr, err := directAccessGrantProbe(eps.token, id)
		if err != nil || oauthErr == "unauthorized_client" {
			continue // unreachable, or correctly refused
		}
		findings = append(findings, publicClientFinding{
			clientID: id,
			warnOnly: true,
			reason:   "the realm allows the resource-owner password grant for this client",
			fix:      "turn off direct access grants; a public client should never take a password",
		})
	}
	return findings
}

// probeCallbacks asks the authorization endpoint for a sign-in that comes back
// at each of loopbackCallbacks: the first the realm accepts, and those it
// refuses, each with its status.
func probeCallbacks(authorization string) (accepted string, refused []string, err error) {
	for _, callback := range loopbackCallbacks() {
		code, err := authorizationProbe(authorization, xynolog.BrowserClientID, callback, responseCode, withPKCE)
		switch {
		case err != nil:
			return "", nil, err
		case code != http.StatusOK:
			refused = append(refused, fmt.Sprintf("%s (HTTP %d)", callback, code))
		case accepted == "":
			accepted = callback
		}
	}
	return accepted, refused, nil
}

// Named for the call sites: authorizationProbe(…, withPKCE) reads, a bare
// `true` does not.
const (
	withPKCE    = true
	withoutPKCE = false
)

// directAccessGrantProbe asks the token endpoint for the resource-owner
// password grant as `clientID`, sending NO username and NO password. Returns
// the `error` field of the JSON body.
//
// The absence is what makes this safe AND sufficient: a client forbidden the
// grant is refused as `unauthorized_client` before the missing credentials are
// ever looked at, while a client allowed it gets as far as complaining that
// `username` is missing. So the answer separates the two without a credential
// — real or invented — being sent anywhere.
func directAccessGrantProbe(tokenEndpoint, clientID string) (string, error) {
	resp, err := preflightHTTP.PostForm(tokenEndpoint, url.Values{
		"grant_type": {"password"},
		"client_id":  {clientID},
	})
	if err != nil {
		return "", fmt.Errorf("password-grant probe failed: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Error string `json:"error"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.Unmarshal(b, &body)
	return body.Error, nil
}

// deviceGrantProbe asks the device endpoint for a code as `clientID`, with no
// credential. Returns the status and the `error` field of the JSON body.
//
// A passing probe leaves a device code pending at the issuer. Nothing redeems
// it and it expires on its own — the cost of proving the grant works is one
// unused code per start.
func deviceGrantProbe(endpoint, clientID string) (int, string, error) {
	resp, err := preflightHTTP.PostForm(endpoint, url.Values{"client_id": {clientID}})
	if err != nil {
		return 0, "", fmt.Errorf("device authorization request failed: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Error string `json:"error"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.Unmarshal(b, &body)
	return resp.StatusCode, body.Error, nil
}

// authorizationProbe issues the authorization request a browser sign-in starts
// with, and reports the status. 200 is the login page: the client resolved and
// the redirect URI is registered.
//
// Redirects are NOT followed. Some authorization errors are returned by
// redirecting to the registered callback, and following that would have the
// launcher issue a request to whatever listens there mid-start.
func authorizationProbe(endpoint, clientID, redirectURI, responseType string, pkce bool) (int, error) {
	q := url.Values{
		"response_type": {responseType},
		"scope":         {"openid"},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
	}
	if pkce {
		// A syntactically valid S256 challenge. Never redeemed: this request is
		// abandoned at the login page, so the verifier behind it is irrelevant.
		q.Set("code_challenge", "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM")
		q.Set("code_challenge_method", "S256")
	}
	req, err := http.NewRequest(http.MethodGet, endpoint+"?"+q.Encode(), nil)
	if err != nil {
		return 0, err
	}
	resp, err := preflightNoRedirect.Do(req)
	if err != nil {
		return 0, fmt.Errorf("authorization request failed: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, nil
}

// flatRolesContain: `roles` as a flat array of strings, the vendor-neutral
// shape the gateway reads. JSON numbers and objects in the array are simply
// not the role, so they do not match.
func flatRolesContain(claim any, want string) bool {
	arr, ok := claim.([]any)
	if !ok {
		return false
	}
	for _, v := range arr {
		if s, ok := v.(string); ok && s == want {
			return true
		}
	}
	return false
}

// audienceContains: `aud` is an array OR a single string — both legal, and
// Keycloak emits the array form with its own "account" alongside ours. So
// membership, never equality.
func audienceContains(claim any, want string) bool {
	switch v := claim.(type) {
	case string:
		return v == want
	case []any:
		for _, a := range v {
			if s, ok := a.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

// oidcEndpoints: the three endpoints this preflight uses, as the issuer
// publishes them.
type oidcEndpoints struct {
	token         string
	authorization string
	device        string
}

// discoverEndpoints reads the issuer's discovery document. Discovered rather
// than constructed: every issuer publishes these, and guessing a vendor's paths
// would put that vendor's layout in a launcher that has no other reason to know
// it.
//
// Only `token_endpoint` is required. An issuer that publishes no device
// endpoint cannot serve `xynolog login`, but that is a finding for the check
// that needs it to report, not a reason discovery itself fails.
func discoverEndpoints(issuerBase string) (oidcEndpoints, error) {
	base := strings.TrimSuffix(issuerBase, "/")
	resp, err := preflightHTTP.Get(base + "/.well-known/openid-configuration")
	if err != nil {
		return oidcEndpoints{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return oidcEndpoints{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var doc struct {
		TokenEndpoint string `json:"token_endpoint"`
		AuthEndpoint  string `json:"authorization_endpoint"`
		DeviceEnder   string `json:"device_authorization_endpoint"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || json.Unmarshal(b, &doc) != nil || doc.TokenEndpoint == "" {
		return oidcEndpoints{}, fmt.Errorf("discovery document names no token_endpoint")
	}
	return oidcEndpoints{token: doc.TokenEndpoint, authorization: doc.AuthEndpoint, device: doc.DeviceEnder}, nil
}

// clientCredentialsClaims runs the client-credentials grant of the account
// credential names — by its secret, or by an assertion signed with its key for
// this one request — and decodes what comes back.
//
// Errors carry the STATUS and never the body: a token endpoint's error body
// can echo the request, and the request carried the client's proof.
func clientCredentialsClaims(tokenEndpoint string, credential xynolog.Credential) (map[string]any, error) {
	form, err := credential.GrantForm(tokenEndpoint)
	if err != nil {
		return nil, fmt.Errorf("making the client-credentials grant: %v", err)
	}
	resp, err := preflightHTTP.PostForm(tokenEndpoint, form)
	if err != nil {
		return nil, fmt.Errorf("client-credentials grant failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("client-credentials grant refused (HTTP %d)", resp.StatusCode)
	}
	var body struct {
		AccessToken string `json:"access_token"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || json.Unmarshal(b, &body) != nil || body.AccessToken == "" {
		return nil, fmt.Errorf("token endpoint returned no access_token")
	}
	return decodeJWTClaims(body.AccessToken)
}

// decodeJWTClaims: base64 on the middle segment, no signature check and no new
// dependency. A client-credentials access token is not REQUIRED to be a JWT,
// so a token that is not one is reported as such rather than assumed broken.
func decodeJWTClaims(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("access token is not a JWT, so its claims cannot be checked here")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("access token's claims are not valid base64url")
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, fmt.Errorf("access token's claims are not valid JSON")
	}
	return claims, nil
}
