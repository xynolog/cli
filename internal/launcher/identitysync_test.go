package launcher

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	xynolog "github.com/xynolog/sdk/go"
)

// `xynolog identity sync` — the repair the identity preflight's refusals name.
//
// The preflight says "this realm has no xynolog-weaver client"; sync is what
// adds it. These drive a STUB admin API for the same reason the preflight
// tests do: what is asserted is the launcher's reconciliation, and a real
// Keycloak cannot be made to be missing a client on demand.

// stubAdmin: Keycloak's admin surface, holding whatever clients it was made
// with and every change made to them since. Records every request path so a
// test can assert what was NOT touched.
type stubAdmin struct {
	srv       *httptest.Server
	mu        sync.Mutex
	paths     []string
	clients   []map[string]any          // the realm's clients, as Keycloak lists them
	created   []map[string]any          // the clients POSTed
	updated   map[string]map[string]any // clientId -> the patch PUT to it
	mappers   map[string]map[string]any // clientId -> the mapper PUT to /clients/<uuid>/protocol-mappers/models/<id>
	deleted   []string                  // clientIds DELETEd
	added     map[string]map[string]any // clientId -> the mapper POSTed to /clients/<uuid>/protocol-mappers/models
	realmCfg  map[string]any            // realm-level settings this realm reports
	badLogin  bool
	httpsOnly bool // the master realm's sslRequired refusing this caller's address
	// refuseWrites: the admin API refusing every change to a client, as it
	// refuses an admin without the rights to make one.
	refuseWrites bool
	// absent: Keycloak holding no such realm until one is POSTed to
	// /admin/realms, which records the document in realmDocs.
	absent    bool
	realmDocs [][]byte
}

// refusing: whether the stub refuses this request, and if so answers it so.
func (s *stubAdmin) refusing(w http.ResponseWriter, r *http.Request) bool {
	s.mu.Lock()
	refuse := s.refuseWrites && r.Method != http.MethodGet
	s.mu.Unlock()
	if refuse {
		w.WriteHeader(http.StatusForbidden)
	}
	return refuse
}

// clientReps: the minimal representation Keycloak returns for clients that
// exist and need nothing.
func clientReps(ids ...string) []map[string]any {
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		out = append(out, map[string]any{"clientId": id})
	}
	return out
}

func newStubAdmin(t *testing.T, realm string, existing []map[string]any) *stubAdmin {
	t.Helper()
	s := &stubAdmin{updated: map[string]map[string]any{}, mappers: map[string]map[string]any{}, added: map[string]map[string]any{}, realmCfg: map[string]any{}}
	for _, c := range existing {
		s.hold(c)
	}
	mux := http.NewServeMux()
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	})

	mux.HandleFunc("/realms/master/protocol/openid-connect/token",
		func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			s.paths = append(s.paths, r.Method+" "+r.URL.Path)
			bad, httpsOnly := s.badLogin, s.httpsOnly
			s.mu.Unlock()
			// As Keycloak 26.7.4 answers: a wrong password is 400
			// invalid_grant, and plain HTTP from an address the master realm
			// does not count as private is 403 invalid_request.
			if httpsOnly {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"error":"invalid_request","error_description":"HTTPS required"}`)
				return
			}
			if bad {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Invalid user credentials"}`)
				return
			}
			w.Header().Set("content-type", "application/json")
			fmt.Fprint(w, `{"access_token":"admin-token","expires_in":60}`)
		})

	mux.HandleFunc("/admin/realms/"+realm+"/clients",
		func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			s.paths = append(s.paths, r.Method+" "+r.URL.Path)
			s.mu.Unlock()
			if r.Header.Get("Authorization") != "Bearer admin-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.Method {
			case http.MethodGet:
				s.mu.Lock()
				defer s.mu.Unlock()
				w.Header().Set("content-type", "application/json")
				_ = json.NewEncoder(w).Encode(s.clients)
			case http.MethodPost:
				if s.refusing(w, r) {
					return
				}
				body, _ := io.ReadAll(r.Body)
				var c map[string]any
				_ = json.Unmarshal(body, &c)
				s.mu.Lock()
				defer s.mu.Unlock()
				s.created = append(s.created, c)
				s.hold(c)
				w.WriteHeader(http.StatusCreated)
			}
		})
	mux.HandleFunc("/admin/realms/"+realm+"/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		if strings.Contains(r.URL.Path, "/clients/") && s.refusing(w, r) {
			return
		}
		// A mapper added: /admin/realms/<realm>/clients/<uuid>/protocol-mappers/models.
		if strings.HasSuffix(r.URL.Path, "/protocol-mappers/models") && r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			var mapper map[string]any
			_ = json.Unmarshal(body, &mapper)
			rest := r.URL.Path[strings.LastIndex(r.URL.Path, "/clients/")+len("/clients/"):]
			id := strings.TrimPrefix(rest[:strings.Index(rest, "/")], "uuid-")
			s.mu.Lock()
			defer s.mu.Unlock()
			s.added[id] = maps.Clone(mapper)
			client := s.client(id)
			client["protocolMappers"] = append(mappersOf(client), withID(mapper, id))
			w.WriteHeader(http.StatusCreated)
			return
		}
		// One mapper: /admin/realms/<realm>/clients/<uuid>/protocol-mappers/models/<id>.
		// A sub-resource with its own endpoint — a client-level PUT does not
		// reach it — so it is recorded apart from the client patches.
		if strings.Contains(r.URL.Path, "/protocol-mappers/models/") && r.Method == http.MethodPut {
			body, _ := io.ReadAll(r.Body)
			var mapper map[string]any
			_ = json.Unmarshal(body, &mapper)
			rest := r.URL.Path[strings.LastIndex(r.URL.Path, "/clients/")+len("/clients/"):]
			id := strings.TrimPrefix(rest[:strings.Index(rest, "/")], "uuid-")
			s.mu.Lock()
			defer s.mu.Unlock()
			s.mappers[id] = mapper
			held := mappersOf(s.client(id))
			i := slices.IndexFunc(held, func(m any) bool {
				return m.(map[string]any)["id"] == r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			})
			if i < 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			held[i] = mapper
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// One client deleted: /admin/realms/<realm>/clients/<uuid>
		if strings.Contains(r.URL.Path, "/clients/") && r.Method == http.MethodDelete {
			id := strings.TrimPrefix(r.URL.Path[strings.LastIndex(r.URL.Path, "/clients/")+len("/clients/"):], "uuid-")
			s.mu.Lock()
			defer s.mu.Unlock()
			s.deleted = append(s.deleted, id)
			s.clients = slices.DeleteFunc(s.clients, func(c map[string]any) bool { return c["clientId"] == id })
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// A client's own account: /admin/realms/<realm>/clients/<uuid>/service-account-user.
		if id, ok := strings.CutSuffix(r.URL.Path, "/service-account-user"); ok && r.Method == http.MethodGet {
			w.Header().Set("content-type", "application/json")
			fmt.Fprintf(w, `{"id":%q}`, subjectOf(strings.TrimPrefix(id[strings.LastIndex(id, "/")+1:], "uuid-")))
			return
		}
		// One client: /admin/realms/<realm>/clients/<uuid>
		if strings.Contains(r.URL.Path, "/clients/") && r.Method == http.MethodPut {
			body, _ := io.ReadAll(r.Body)
			var patch map[string]any
			_ = json.Unmarshal(body, &patch)
			id := strings.TrimPrefix(r.URL.Path[strings.LastIndex(r.URL.Path, "/clients/")+len("/clients/"):], "uuid-")
			s.mu.Lock()
			defer s.mu.Unlock()
			s.updated[id] = patch
			maps.Copy(s.client(id), patch)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	mux.HandleFunc("/realms/"+realm, func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, r.Method+" "+r.URL.Path)
		absent := s.absent
		s.mu.Unlock()
		if absent {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("content-type", "application/json")
		fmt.Fprintf(w, `{"realm":%q}`, realm)
	})

	mux.HandleFunc("/admin/realms", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer admin-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost || s.refusing(w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.absent {
			w.WriteHeader(http.StatusConflict)
			return
		}
		s.absent = false
		s.realmDocs = append(s.realmDocs, body)
		w.WriteHeader(http.StatusCreated)
	})

	mux.HandleFunc("/admin/realms/"+realm, func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("content-type", "application/json")
			s.mu.Lock()
			cfg := s.realmCfg
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(cfg)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			var patch map[string]any
			_ = json.Unmarshal(body, &patch)
			s.mu.Lock()
			s.updated["<realm>"] = patch
			s.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}
	})

	return s
}

// hold keeps rep among the realm's clients as Keycloak lists it: as JSON
// carries it, with the id the admin API addresses the client by, and one for
// each of its mappers. The caller holds s.mu, or is alone with s.
func (s *stubAdmin) hold(rep map[string]any) {
	b, _ := json.Marshal(rep)
	var listed map[string]any
	_ = json.Unmarshal(b, &listed)
	id := listed["clientId"].(string)
	listed["id"] = "uuid-" + id
	for _, m := range mappersOf(listed) {
		withID(m.(map[string]any), id)
	}
	s.clients = append(s.clients, listed)
}

// withID: mapper, on the client named client, with the id the admin API
// addresses it by where it has none.
func withID(mapper map[string]any, client string) map[string]any {
	if mapper["id"] == nil {
		mapper["id"] = "mapper-" + client + "-" + strings.ReplaceAll(mapper["name"].(string), " ", "-")
	}
	return mapper
}

func mappersOf(client map[string]any) []any {
	mappers, _ := client["protocolMappers"].([]any)
	return mappers
}

// subjectOf: the subject of the account of the client named id.
func subjectOf(id string) string { return "account-of-" + id }

// locked: whether the realm holds the client named id and lets it sign in no
// more.
func (s *stubAdmin) locked(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client(id)["enabled"] == false
}

// keyOf: the thumbprint of the key the client named id holds.
func (s *stubAdmin) keyOf(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	attributes, _ := s.client(id)["attributes"].(map[string]any)
	thumbprint, _ := attributes["jwt.credential.kid"].(string)
	return thumbprint
}

// client: the client the realm holds as id, empty when it holds none.
func (s *stubAdmin) client(id string) map[string]any {
	for _, c := range s.clients {
		if c["clientId"] == id {
			return c
		}
	}
	return map[string]any{}
}

// stamps: every claim the mappers on the client named id put into its token,
// each as the mapper writes it. A claim two mappers stamp is there twice.
func (s *stubAdmin) stamps(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, m := range mappersOf(s.client(id)) {
		config, _ := m.(map[string]any)["config"].(map[string]any)
		if claim, ok := config["claim.name"]; ok {
			out = append(out, fmt.Sprintf("%v=%v", claim, config["claim.value"]))
		}
	}
	slices.Sort(out)
	return out
}

// writes: every change asked of the realm's clients, by its method and path.
func (s *stubAdmin) writes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, p := range s.paths {
		if strings.Contains(p, "/clients") && !strings.HasPrefix(p, http.MethodGet) {
			out = append(out, p)
		}
	}
	return out
}

func (s *stubAdmin) touched(substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.paths {
		if strings.Contains(p, substr) {
			return true
		}
	}
	return false
}

func secretForTest(svc string) string { return "secret-" + svc }

// accountServices: every service with an account in the realm, in the order
// sync visits them — the secret clients, then the worker.
func accountServices() []string {
	return append(append([]string(nil), secretClients...), "worker")
}

// syncAccounts brings the realm's accounts up to date as `identity sync` does.
func syncAccounts(t *testing.T, s *stubAdmin) syncReport {
	t.Helper()
	token, err := adminToken(s.srv.URL, "admin", "pw")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := reconcileAccounts(s.srv.URL, "xynolog", token, "xynolog-gateway", testAccounts())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	return rep
}

func TestIdentitySyncCreatesOnlyTheMissingClients(t *testing.T) {
	// A realm holding every client but the last, the worker's.
	present := allAccountReps()
	present = present[:len(present)-1]

	s := newStubAdmin(t, "xynolog", present)
	rep := syncAccounts(t, s)
	if len(rep.created) != 1 || rep.created[0] != workerClientID(localWorker) {
		t.Fatalf("created = %v, want exactly [%s]", rep.created, workerClientID(localWorker))
	}
	if len(rep.present) != len(present) {
		t.Fatalf("present = %v, want %d already-there clients", rep.present, len(present))
	}
	if len(s.created) != 1 {
		t.Fatalf("POSTed %d clients, want 1 — an existing client must not be recreated", len(s.created))
	}
}

func TestIdentitySyncCreatesTheClientTheImportWOULDHave(t *testing.T) {
	// The shape is the thing: a hand-created client is exactly where the flat
	// `roles` claim and the audience mapper get missed, and the gateway
	// rejects both silently-looking-correct forms.
	s := newStubAdmin(t, "xynolog", nil)
	syncAccounts(t, s)
	if len(s.created) != len(accountServices()) {
		t.Fatalf("created %d clients, want %d", len(s.created), len(accountServices()))
	}
	for i, want := range map[int]map[string]any{
		0:                  serviceAccountClient(secretClients[0], secretForTest(secretClients[0]), "xynolog-gateway"),
		len(s.created) - 1: workerClient(localWorker, testWorkerKey().registeredKey, "xynolog-gateway"),
	} {
		got, _ := json.Marshal(s.created[i])
		want, _ := json.Marshal(want)
		if string(got) != string(want) {
			t.Fatalf("created client differs from what the realm document renders:\n got: %s\nwant: %s", got, want)
		}
	}
}

func TestIdentitySyncTouchesNoAccounts(t *testing.T) {
	// The property that keeps this out of "delete and re-import" territory:
	// configuration only, never users. A sync that could touch accounts is one
	// nobody can safely run against a deployment that has any.
	s := newStubAdmin(t, "xynolog", nil)
	syncAccounts(t, s)
	if s.touched("/users") {
		t.Fatal("sync reached a users endpoint; it must reconcile configuration only")
	}
	if s.touched("DELETE") {
		t.Fatal("sync issued a DELETE; it takes no client and no mapper away")
	}
}

func TestIdentitySyncReportsAnAdminLoginFailure(t *testing.T) {
	s := newStubAdmin(t, "xynolog", nil)
	s.badLogin = true
	_, err := syncRealm(s.srv.URL, "xynolog", "admin", "wrong", "xynolog-gateway", 300, catalogBrowser().Spec.Port, testAccounts())
	if err == nil {
		t.Fatal("want an error when the bootstrap admin credential is refused")
	}
	if !strings.Contains(err.Error(), "admin") {
		t.Fatalf("error should name the admin login as the cause, got: %v", err)
	}
	if len(s.created) != 0 {
		t.Fatal("nothing may be created when the admin login failed")
	}
}

// The two refusals read differently: only Keycloak's `invalid_grant` is the
// password, and "HTTPS required" — the master realm refusing plain HTTP from an
// address it does not count as private, as Docker Desktop delivers this
// machine's connections — must not send the operator hunting for a password.
func TestAdminLoginRefusalsSayWhichRefusal(t *testing.T) {
	s := newStubAdmin(t, "xynolog", nil)
	s.httpsOnly = true
	_, err := adminToken(s.srv.URL, "admin", "right")
	if err == nil {
		t.Fatal("want an error when the master realm demands HTTPS")
	}
	for _, want := range []string{"HTTPS required", "xynolog start"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("an HTTPS refusal should say %q, got: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "KC_BOOTSTRAP_ADMIN_PASSWORD") {
		t.Errorf("an HTTPS refusal is not a password problem, but the error says it is: %v", err)
	}

	s.httpsOnly, s.badLogin = false, true
	_, err = adminToken(s.srv.URL, "admin", "wrong")
	if err == nil {
		t.Fatal("want an error when the password is refused")
	}
	for _, want := range []string{"Invalid user credentials", "KC_BOOTSTRAP_ADMIN_PASSWORD"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("a credential refusal should say %q, got: %v", want, err)
		}
	}
}

func TestIdentitySyncIsIdempotent(t *testing.T) {
	// The second run of a repair must be a no-op, or an operator cannot re-run
	// it to confirm the first one worked.
	s := newStubAdmin(t, "xynolog", allAccountReps())
	rep := syncAccounts(t, s)
	if len(rep.present) != len(accountServices()) || len(rep.created)+len(rep.updated) != 0 {
		t.Fatalf("report = %+v, want every client already correct", rep)
	}
	if wrote := s.writes(); len(wrote) != 0 {
		t.Fatalf("an already-correct realm was written to: %v", wrote)
	}
}

// ── Beyond missing clients: the realm drifts in ways the preflight detects,
// and every one of those detections needs a remedy here. Otherwise "a new
// realm field costs a line in one function" is true of clients only, and
// every other change needs a hand-written recovery paragraph.

// allAccountReps: every account the realm document renders, in the order sync
// visits them, as Keycloak lists them.
func allAccountReps() []map[string]any {
	out := []map[string]any{}
	for _, svc := range accountServices() {
		out = append(out, accountRep(svc))
	}
	return out
}

// accountRep: the client of svc's account as Keycloak LISTS it, its protocol
// mappers included. DERIVED from the client the realm document renders, so a
// stub can never carry a mapper shape the realm would not; a test that wants
// another changes it (restamped, unstamped).
func accountRep(svc string) map[string]any {
	if svc == "worker" {
		return workerRep(localWorker, testWorkerKey().registeredKey)
	}
	return asListed(serviceAccountClient(svc, "unused", "xynolog-gateway"))
}

// workerRep: the client of the worker admitted under label, holding k, as
// Keycloak lists it.
func workerRep(label string, k registeredKey) map[string]any {
	return asListed(workerClient(label, k, "xynolog-gateway"))
}

func asListed(client map[string]any) map[string]any {
	b, _ := json.Marshal(client)
	var rep map[string]any
	_ = json.Unmarshal(b, &rep)
	return rep
}

// restamped: rep, its mapper for claim made to stamp value.
func restamped(rep map[string]any, claim, value string) map[string]any {
	for _, m := range mappersOf(rep) {
		if config := m.(map[string]any)["config"].(map[string]any); config["claim.name"] == claim {
			config["claim.value"] = value
		}
	}
	return rep
}

// unstamped: rep without its mapper for claim, the client of a realm from
// before that claim.
func unstamped(rep map[string]any, claim string) map[string]any {
	rep["protocolMappers"] = slices.DeleteFunc(mappersOf(rep), func(m any) bool {
		return m.(map[string]any)["config"].(map[string]any)["claim.name"] == claim
	})
	return rep
}

// olderWorker: rep, a worker's client, as a realm holds it from before a
// worker had its own role alone and a name.
func olderWorker(rep map[string]any) map[string]any {
	return unstamped(restamped(rep, "roles", `["xynolog-service","xynolog-worker"]`), "name")
}

// Every worker's account is brought up to date, this machine's and each one
// let in by a grant alike: its own role alone, and what it is called. A
// granted worker's key is its owner's, and stays. The second run finds nothing
// to change, so running it again confirms the first.
func TestIdentitySyncLeavesEveryWorkerItsOwnRoleAndAName(t *testing.T) {
	alice, bob := anotherWorkerKey(t), anotherWorkerKey(t)
	reps := allAccountReps()
	reps[len(reps)-1] = olderWorker(reps[len(reps)-1])
	s := newStubAdmin(t, "xynolog", append(reps,
		olderWorker(workerRep("bob", bob)), olderWorker(workerRep("alice", alice))))

	rep := syncAccounts(t, s)
	workers := []string{"xynolog-worker-local", "xynolog-worker-alice", "xynolog-worker-bob"}
	for i, id := range workers {
		if got, want := s.stamps(id), []string{"kind=agent", "name=" + id, `roles=["xynolog-worker"]`}; !slices.Equal(got, want) {
			t.Errorf("%s's token says %v, want %v", id, got, want)
		}
		if i >= len(rep.updated) || !strings.HasPrefix(rep.updated[i], id+": ") ||
			!strings.Contains(rep.updated[i], `roles now ["xynolog-worker"] (was ["xynolog-service","xynolog-worker"])`) ||
			!strings.Contains(rep.updated[i], `name added ("`+id+`")`) {
			t.Errorf("updated = %q, want entry %d to say what changed on %s", rep.updated, i, id)
		}
	}
	if len(rep.updated) != len(workers) || len(rep.created) != 0 || len(rep.present) != len(secretClients) {
		t.Errorf("report = %+v, want the three workers updated and every service present", rep)
	}
	if len(s.updated) != 0 {
		t.Errorf("a client itself was PUT, and only its mappers had to change: %v", s.updated)
	}

	wrote := len(s.writes())
	rep = syncAccounts(t, s)
	if len(rep.created)+len(rep.updated) != 0 || len(s.writes()) != wrote {
		t.Errorf("a second sync changed the realm again: %+v, %v", rep, s.writes()[wrote:])
	}
}

// What an account's token says is what counts, not which mapper says it. Every
// mapper that stamps a claim, and the launcher's own whatever it was made to
// stamp, comes to say what the realm document does, in place: its id and its
// name stay, none is deleted, and one is added where there is none. Two that
// disagreed would leave it to their order which is right.
func TestIdentitySyncBringsWhateverStampsAClaimToWhatItMustSay(t *testing.T) {
	const theirs = `["xynolog-service","xynolog-worker"]`
	hardcoded := func(name string) map[string]any {
		return map[string]any{"id": "id-of-" + name, "name": name, "protocol": "openid-connect", "protocolMapper": "oidc-hardcoded-claim-mapper",
			"config": map[string]any{"claim.name": "roles", "claim.value": theirs, "jsonType.label": "JSON", "access.token.claim": "true"}}
	}
	realmRoles := map[string]any{"id": "id-of-realm roles", "name": "realm roles", "protocol": "openid-connect", "protocolMapper": "oidc-usermodel-realm-role-mapper",
		"config": map[string]any{"claim.name": "roles", "multivalued": "true", "jsonType.label": "String", "access.token.claim": "true"}}
	with := func(rep map[string]any, mapper map[string]any) map[string]any {
		rep["protocolMappers"] = append(mappersOf(rep), mapper)
		return rep
	}
	misnamed := func(rep map[string]any) map[string]any {
		for _, m := range mappersOf(rep) {
			if config := m.(map[string]any)["config"].(map[string]any); config["claim.name"] == "roles" {
				config["claim.name"] = "groups"
			}
		}
		return rep
	}
	worker := func() map[string]any { return workerRep("alice", anotherWorkerKey(t)) }
	for _, c := range []struct {
		why    string
		rep    map[string]any
		stamps int    // how many mappers stamp the roles afterwards
		kept   string // a mapper that is there afterwards, under its own id
	}{
		{"a mapper of another name", with(unstamped(worker(), "roles"), hardcoded("mine")), 1, "mine"},
		{"another beside the launcher's own", with(worker(), hardcoded("mine")), 2, "mine"},
		{"a mapper of another type", with(unstamped(worker(), "roles"), realmRoles), 1, "realm roles"},
		{"the launcher's own, made to stamp another claim", misnamed(worker()), 1, serviceRoleMapperName},
		{"none", unstamped(worker(), "roles"), 1, serviceRoleMapperName},
	} {
		t.Run(c.why, func(t *testing.T) {
			s := newStubAdmin(t, "xynolog", append(allAccountReps(), c.rep))
			before := map[string]any{}
			for _, m := range mappersOf(s.client("xynolog-worker-alice")) {
				before[m.(map[string]any)["name"].(string)] = m.(map[string]any)["id"]
			}
			if rep := syncAccounts(t, s); len(rep.updated) != 1 || !strings.HasPrefix(rep.updated[0], "xynolog-worker-alice: roles ") {
				t.Errorf("updated = %q, want the worker's roles alone", rep.updated)
			}
			want := []string{"kind=agent", "name=xynolog-worker-alice"}
			for range c.stamps {
				want = append(want, `roles=["xynolog-worker"]`)
			}
			if got := s.stamps("xynolog-worker-alice"); !slices.Equal(got, want) {
				t.Errorf("the token says %v, want %v", got, want)
			}
			kept := false
			for _, m := range mappersOf(s.client("xynolog-worker-alice")) {
				mapper := m.(map[string]any)
				if id, was := before[mapper["name"].(string)]; was && id != mapper["id"] {
					t.Errorf("the mapper %v has the id %v, and had %v", mapper["name"], mapper["id"], id)
				}
				kept = kept || mapper["name"] == c.kept
				if mapper["config"].(map[string]any)["claim.name"] == "roles" && mapper["protocolMapper"] != "oidc-hardcoded-claim-mapper" {
					t.Errorf("the mapper %v is still a %v, which stamps what it finds", mapper["name"], mapper["protocolMapper"])
				}
			}
			if !kept || s.touched("DELETE") {
				t.Errorf("the mapper %q is gone, or something was deleted: %v", c.kept, s.writes())
			}
			wrote := len(s.writes())
			if rep := syncAccounts(t, s); len(rep.updated) != 0 || len(s.writes()) != wrote {
				t.Errorf("a second sync changed it again: %v", rep.updated)
			}
		})
	}
}

// A realm from before the kind claim holds every account's client without the
// mapper that stamps it. Sync adds to each the mapper the realm document
// renders, POSTed as a sub-resource of the client, and nothing else.
func TestIdentitySyncAddsTheKindMapperToAnOlderRealm(t *testing.T) {
	reps := allAccountReps()
	for i := range reps {
		reps[i] = unstamped(reps[i], "kind")
	}
	s := newStubAdmin(t, "xynolog", reps)

	rep := syncAccounts(t, s)
	if len(s.added) != len(accountServices()) {
		t.Fatalf("the kind was added to %d clients, want every account's (%d): %v", len(s.added), len(accountServices()), s.added)
	}
	var want map[string]any
	for _, m := range mappersOf(accountRep("gateway")) {
		if mapper := m.(map[string]any); mapper["name"] == agentKindMapperName {
			want = mapper
		}
	}
	if got := s.added[serviceClientID("gateway")]; !reflect.DeepEqual(got, want) {
		t.Errorf("the added mapper is not the one the realm renders:\n got: %v\nwant: %v", got, want)
	}
	if len(s.created)+len(s.updated)+len(s.mappers)+len(s.deleted) != 0 {
		t.Errorf("sync changed more than the kind: POST %v, PUT %v, mapper PUT %v, DELETE %v", s.created, s.updated, s.mappers, s.deleted)
	}
	if len(rep.updated) != len(accountServices()) || !strings.Contains(rep.updated[0], `kind added ("agent")`) {
		t.Errorf("updated = %v, want each client named with the claim added", rep.updated)
	}
}

// A mapper that says something else is brought back in place, and the report
// says what it said.
func TestIdentitySyncReconcilesAKindThatSaysOtherwise(t *testing.T) {
	reps := allAccountReps()
	for i, svc := range accountServices() {
		if svc == "weaver" {
			reps[i] = restamped(reps[i], "kind", "person")
		}
	}
	s := newStubAdmin(t, "xynolog", reps)

	rep := syncAccounts(t, s)
	if got, want := s.stamps(serviceClientID("weaver")), []string{"kind=agent", `roles=["xynolog-service"]`}; !slices.Equal(got, want) {
		t.Errorf("the weaver's token says %v, want %v", got, want)
	}
	if len(s.mappers) != 1 || len(s.added) != 0 {
		t.Errorf("mapper PUTs %v, POSTs %v; want the weaver's kind mapper updated alone", s.mappers, s.added)
	}
	if want := []string{serviceClientID("weaver") + `: kind now "agent" (was "person")`}; !slices.Equal(rep.updated, want) {
		t.Errorf("updated = %q, want %q", rep.updated, want)
	}
}

// A change Keycloak refuses is an error that names the client and the claim.
func TestIdentitySyncReportsARefusedChange(t *testing.T) {
	reps := allAccountReps()
	reps[len(reps)-1] = olderWorker(reps[len(reps)-1])
	s := newStubAdmin(t, "xynolog", reps)
	s.refuseWrites = true
	_, err := syncRealm(s.srv.URL, "xynolog", "admin", "pw", "xynolog-gateway", 300, catalogBrowser().Spec.Port, testAccounts())
	if err == nil || !strings.Contains(err.Error(), "updating xynolog-worker-local: roles: HTTP 403") {
		t.Errorf("err = %v, want the client, the claim and the answer", err)
	}
}

// anotherMachineWorker: a worker of this machine's, on or off, with a key of
// its own.
func anotherMachineWorker(t *testing.T, name string, on bool) workerAccount {
	t.Helper()
	private, err := rsa.GenerateKey(rand.Reader, workerKeyBits)
	if err != nil {
		t.Fatal(err)
	}
	k, err := workerKeyOf(private)
	if err != nil {
		t.Fatal(err)
	}
	return workerAccount{name: name, key: k, on: on}
}

// reconcile brings s's accounts to accounts, as a start does.
func reconcile(s *stubAdmin, accounts realmAccounts) (syncReport, error) {
	return reconcileAccounts(s.srv.URL, "xynolog", "admin-token", "xynolog-gateway", accounts)
}

// An account called what this machine's worker is, holding a key this machine
// never gave it, is somebody else's worker's: every machine starts often, and
// two at one realm would take the account in turn. So it is not taken, and the
// realm is left whole as it was.
func TestAnAccountThatHoldsAnotherMachinesKeyIsNotTaken(t *testing.T) {
	theirs := anotherWorkerKey(t)
	reps := allAccountReps()
	reps[0] = unstamped(reps[0], "roles")
	reps[len(reps)-1] = olderWorker(workerRep(localWorker, theirs))
	s := newStubAdmin(t, "xynolog", reps)

	_, err := reconcile(s, testAccounts())
	var taken notOurs
	if !errors.As(err, &taken) || taken.name != localWorker || taken.thumbprint != theirs.thumbprint {
		t.Fatalf("err = %v, want the account refused by its worker and its key", err)
	}
	if writes := s.writes(); len(writes) != 0 {
		t.Errorf("the realm was changed first: %v", writes)
	}
}

// An account that holds a key this machine did give it is its own, though the
// key has been made again since: it comes to the present one, on the same
// client, so the worker is the one it was.
func TestAnAccountOfThisMachinesComesToThePresentKey(t *testing.T) {
	old, mine := anotherWorkerKey(t), testWorkerKey().registeredKey
	reps := allAccountReps()
	reps[len(reps)-1] = workerRep(localWorker, old)
	s := newStubAdmin(t, "xynolog", reps)
	accounts := testAccounts()
	accounts.registered = map[string]string{localWorker: old.thumbprint}

	rep, err := reconcile(s, accounts)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.keyOf(workerClientID(localWorker)); got != mine.thumbprint {
		t.Errorf("the account holds %s, want %s", got, mine.thumbprint)
	}
	if patch := s.updated[workerClientID(localWorker)]; patch["clientAuthenticatorType"] != clientJWT {
		t.Errorf("clientAuthenticatorType = %v, want %s", patch["clientAuthenticatorType"], clientJWT)
	}
	if len(s.created)+len(s.deleted) != 0 || len(s.updated) != 1 {
		t.Errorf("want that client alone changed: PUTs %v, created %v, deleted %v", s.updated, s.created, s.deleted)
	}
	if len(rep.updated) != 1 || !strings.Contains(rep.updated[0], "key now "+mine.thumbprint+" (was "+old.thumbprint+")") {
		t.Errorf("updated = %v, want one entry naming both keys", rep.updated)
	}
}

// Each of this machine's workers has an account of its own, with its own key;
// one that is off has its account locked, and gets the same one back, unlocked,
// when it is on again. A worker somebody else runs is neither.
func TestAWorkerThatIsOffIsLockedAndIsTheSameWhenItIsOnAgain(t *testing.T) {
	cloud, alice := anotherMachineWorker(t, "cloud", true), anotherWorkerKey(t)
	s := newStubAdmin(t, "xynolog", append(allAccountReps(), workerRep("alice", alice)))
	accounts := testAccounts()
	accounts.workers = append(accounts.workers, cloud)

	rep, err := reconcile(s, accounts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.created, []string{"xynolog-worker-cloud"}) || s.keyOf("xynolog-worker-cloud") != cloud.key.thumbprint {
		t.Fatalf("created %v, holding %s; want cloud's account with cloud's key", rep.created, s.keyOf("xynolog-worker-cloud"))
	}
	if got, want := s.stamps("xynolog-worker-cloud"), []string{"kind=agent", "name=xynolog-worker-cloud", `roles=["xynolog-worker"]`}; !slices.Equal(got, want) {
		t.Errorf("cloud's token says %v, want %v", got, want)
	}

	off := testAccounts()
	off.registered = map[string]string{"cloud": cloud.key.thumbprint}
	if rep, err = reconcile(s, off); err != nil {
		t.Fatal(err)
	}
	if !s.locked("xynolog-worker-cloud") || s.locked("xynolog-worker-alice") || s.locked(workerClientID(localWorker)) {
		t.Errorf("want cloud locked, and neither alice, whom somebody else runs, nor local")
	}
	if len(rep.updated) != 1 || !strings.Contains(rep.updated[0], "xynolog-worker-cloud: locked") {
		t.Errorf("updated = %v, want cloud's lock alone", rep.updated)
	}
	if rep, err = reconcile(s, off); err != nil || len(rep.updated) != 0 {
		t.Errorf("a second start changed %v, %v", rep.updated, err)
	}

	accounts.registered = off.registered
	if rep, err = reconcile(s, accounts); err != nil {
		t.Fatal(err)
	}
	if s.locked("xynolog-worker-cloud") || len(s.created) != 1 || len(s.deleted) != 0 {
		t.Errorf("on again, cloud is locked (%v), or another account: created %v, deleted %v", s.locked("xynolog-worker-cloud"), s.created, s.deleted)
	}
	if len(rep.updated) != 1 || !strings.Contains(rep.updated[0], "unlocked") {
		t.Errorf("updated = %v, want cloud unlocked alone", rep.updated)
	}
}

// A realm imported before the portless loopback rule pins :3000, and a
// Browser document naming another port then produces a stack nobody can sign
// in to.
func TestIdentitySyncAddsMissingLoopbackRedirects(t *testing.T) {
	reps := append(allAccountReps(),
		map[string]any{"clientId": xynolog.BrowserClientID, "redirectUris": []any{"http://localhost:3000/*"}},
		map[string]any{"clientId": xynolog.ScriptClientID})
	s := newStubAdmin(t, "xynolog", reps)

	rep, err := syncRealm(s.srv.URL, "xynolog", "admin", "pw", "xynolog-gateway", 300, catalogBrowser().Spec.Port, testAccounts())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	patch, ok := s.updated[xynolog.BrowserClientID]
	if !ok {
		t.Fatal("a realm pinned to :3000 was left pinned")
	}
	uris, _ := json.Marshal(patch["redirectUris"])
	for _, want := range loopbackRedirectUris() {
		if !strings.Contains(string(uris), want) {
			t.Errorf("patch does not add %s: %s", want, uris)
		}
	}
	// Removing nothing is what makes sync safe against a customised realm.
	if !strings.Contains(string(uris), "http://localhost:3000/*") {
		t.Errorf("the existing entry was dropped: %s", uris)
	}
	if len(rep.updated) == 0 {
		t.Error("the repair was not reported")
	}
}

// The implicit flow hands the token back in a redirect fragment. The preflight
// refuses the start over it; this is the fix that refusal should be able to
// name.
func TestIdentitySyncDisablesTheImplicitFlow(t *testing.T) {
	reps := append(allAccountReps(),
		map[string]any{"clientId": xynolog.BrowserClientID, "implicitFlowEnabled": true,
			"redirectUris": []any{"http://localhost/*", "http://127.0.0.1/*"}},
		map[string]any{"clientId": xynolog.ScriptClientID})
	s := newStubAdmin(t, "xynolog", reps)

	if _, err := syncRealm(s.srv.URL, "xynolog", "admin", "pw", "xynolog-gateway", 300, catalogBrowser().Spec.Port, testAccounts()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	patch, ok := s.updated[xynolog.BrowserClientID]
	if !ok {
		t.Fatal("a client with the implicit flow enabled was left alone")
	}
	if patch["implicitFlowEnabled"] != false {
		t.Errorf("patch does not disable the implicit flow: %#v", patch["implicitFlowEnabled"])
	}
}

// The lifespan the config asks for is the revocation window. The preflight
// warns when the realm disagrees; sync is what changes it.
func TestIdentitySyncCorrectsTheAccessTokenLifespan(t *testing.T) {
	reps := append(allAccountReps(),
		map[string]any{"clientId": xynolog.BrowserClientID, "redirectUris": []any{"http://localhost/*", "http://127.0.0.1/*"}},
		map[string]any{"clientId": xynolog.ScriptClientID})
	s := newStubAdmin(t, "xynolog", reps)
	s.realmCfg = map[string]any{"accessTokenLifespan": float64(1800)}

	if _, err := syncRealm(s.srv.URL, "xynolog", "admin", "pw", "xynolog-gateway", 300, catalogBrowser().Spec.Port, testAccounts()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	patch, ok := s.updated["<realm>"]
	if !ok {
		t.Fatal("a realm minting 1800s tokens against a 300s config was left alone")
	}
	if fmt.Sprint(patch["accessTokenLifespan"]) != "300" {
		t.Errorf("patch sets %v, want 300", patch["accessTokenLifespan"])
	}
}

// correctRealm: the clients of a realm sync has nothing to change in, for a
// Browser on the default port and 300-second tokens.
func correctRealm() []map[string]any {
	// The accounts carry their mappers, each stamping exactly what the realm
	// document renders, so bringing the claims up to date is proven idempotent
	// too, not only the client-level fields.
	return append(allAccountReps(),
		// A correct realm carries the port-ful web origins too: CORS origins
		// are matched exactly, so the portless redirect URIs beside them
		// cannot stand in for the Browser's real origin.
		map[string]any{"clientId": xynolog.BrowserClientID, "implicitFlowEnabled": false,
			"redirectUris": []any{"http://localhost/*", "http://127.0.0.1/*", "http://10.0.0.5:3000/*"},
			"webOrigins":   []any{"http://localhost:3000", "http://127.0.0.1:3000", "http://10.0.0.5:3000"}},
		map[string]any{"clientId": xynolog.ScriptClientID, "implicitFlowEnabled": false})
}

// The control: a correct realm is not written to at all. Without this, every
// assertion above passes against a sync that PUTs unconditionally.
func TestIdentitySyncLeavesACorrectRealmAlone(t *testing.T) {
	s := newStubAdmin(t, "xynolog", correctRealm())
	s.realmCfg = map[string]any{"accessTokenLifespan": float64(300)}

	rep, err := syncRealm(s.srv.URL, "xynolog", "admin", "pw", "xynolog-gateway", 300, catalogBrowser().Spec.Port, testAccounts())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(s.updated) != 0 {
		t.Fatalf("a correct realm was written to: %v", s.updated)
	}
	if len(s.mappers) != 0 {
		t.Fatalf("a correct realm's mappers were written to: %v", s.mappers)
	}
	if len(rep.created) != 0 || len(rep.updated) != 0 {
		t.Fatalf("a correct realm reported changes: created=%v updated=%v", rep.created, rep.updated)
	}
}

// ── The verb's argument handling. The reconciler above is covered from both
// directions; this is the wrapper, and these are the paths that run before any
// root or config is resolved — so they need no stack and no fixture KB.

func TestIdentityVerbRejectsAnUnknownSubcommand(t *testing.T) {
	if code := Identity([]string{"resync"}); code != 1 {
		t.Fatalf("exit %d for an unknown subcommand, want 1", code)
	}
}

func TestIdentityVerbWithNoArgumentsIsAnError(t *testing.T) {
	// Printing usage and exiting 0 would make `xynolog identity` in a script
	// look like a successful reconciliation.
	if code := Identity(nil); code != 1 {
		t.Fatalf("exit %d for no subcommand, want 1", code)
	}
}

func TestIdentityVerbHelpSucceeds(t *testing.T) {
	for _, flag := range []string{"--help", "-h"} {
		if code := Identity([]string{flag}); code != 0 {
			t.Errorf("exit %d for %s, want 0", code, flag)
		}
	}
}

func TestIdentityVerbRejectsAFlagWithNoValue(t *testing.T) {
	for _, args := range [][]string{{"sync", "--root"}, {"sync", "--config"}} {
		if code := Identity(args); code != 1 {
			t.Errorf("exit %d for %v, want 1", code, args)
		}
	}
}

func TestIdentityVerbRejectsAnUnknownFlag(t *testing.T) {
	if code := Identity([]string{"sync", "--realm", "xynolog"}); code != 1 {
		t.Fatalf("exit %d for an unknown flag, want 1 — a typo must not be read as a default run", code)
	}
}

// Sync adds the browser client's missing loopback web origins. A realm
// imported before those origins were explicit carries `webOrigins: ["+"]`, so
// Keycloak derives its CORS origins from the PORTLESS loopback redirects and
// the Browser's real origin is in no set at all. The realm imports once, so
// sync is the only way an existing knowledge base gets the repair — and the
// preflight's finding names this command by name.
func TestIdentitySyncAddsMissingBrowserWebOrigins(t *testing.T) {
	reps := append(allAccountReps(),
		map[string]any{"clientId": xynolog.BrowserClientID, "webOrigins": []any{"+"}},
		map[string]any{"clientId": xynolog.ScriptClientID})
	s := newStubAdmin(t, "xynolog", reps)

	rep, err := syncRealm(s.srv.URL, "xynolog", "admin", "pw", "xynolog-gateway", 300, catalogBrowser().Spec.Port, testAccounts())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	patch, ok := s.updated[xynolog.BrowserClientID]
	if !ok {
		t.Fatal("a realm deriving its origins was left deriving them")
	}
	origins, _ := json.Marshal(patch["webOrigins"])
	for _, want := range loopbackWebOrigins(catalogBrowser().Spec.Port) {
		if !strings.Contains(string(origins), want) {
			t.Errorf("patch does not add %s: %s", want, origins)
		}
	}
	// Removing nothing is what makes sync safe against a customised realm —
	// including the LAN origin this command cannot re-derive.
	if !strings.Contains(string(origins), `"+"`) {
		t.Errorf("the existing entry was dropped: %s", origins)
	}
	if len(rep.updated) == 0 {
		t.Error("the repair was not reported")
	}
}

// The Browser's document moves the Browser, so sync writes the origin for the
// port it is told about — that is what makes "move the Browser, then sync"
// actually work.
func TestIdentitySyncWritesTheBrowsersActualPort(t *testing.T) {
	reps := append(allAccountReps(),
		map[string]any{"clientId": xynolog.BrowserClientID, "webOrigins": []any{"+"}},
		map[string]any{"clientId": xynolog.ScriptClientID})
	s := newStubAdmin(t, "xynolog", reps)

	if _, err := syncRealm(s.srv.URL, "xynolog", "admin", "pw", "xynolog-gateway", 300, 3001, testAccounts()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	origins, _ := json.Marshal(s.updated[xynolog.BrowserClientID]["webOrigins"])
	if !strings.Contains(string(origins), "http://localhost:3001") {
		t.Errorf("sync did not write the moved port: %s", origins)
	}
}

// Idempotent: a realm already carrying the origins is not patched again.
func TestIdentitySyncLeavesCorrectWebOriginsAlone(t *testing.T) {
	origins := []any{}
	for _, o := range loopbackWebOrigins(catalogBrowser().Spec.Port) {
		origins = append(origins, o)
	}
	reps := append(allAccountReps(),
		map[string]any{"clientId": xynolog.BrowserClientID, "webOrigins": origins,
			"redirectUris": []any{"http://localhost/*", "http://127.0.0.1/*"}},
		map[string]any{"clientId": xynolog.ScriptClientID})
	s := newStubAdmin(t, "xynolog", reps)

	if _, err := syncRealm(s.srv.URL, "xynolog", "admin", "pw", "xynolog-gateway", 300, catalogBrowser().Spec.Port, testAccounts()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if patch, ok := s.updated[xynolog.BrowserClientID]; ok {
		if _, touched := patch["webOrigins"]; touched {
			t.Errorf("a realm already carrying the origins was patched: %v", patch["webOrigins"])
		}
	}
}
