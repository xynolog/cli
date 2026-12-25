package launcher

// Granting a worker someone else runs, by its key, and revoking it — over the
// admin-API stub, for the reason the sync tests use it: what is asserted is
// the launcher's half, and a real Keycloak cannot be made to hold a given
// client on demand.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"slices"
	"strings"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
)

// anotherWorkerKey: the key of a worker on somebody else's machine.
func anotherWorkerKey(t *testing.T) registeredKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, workerKeyBits)
	if err != nil {
		t.Fatal(err)
	}
	k, err := registeredKeyOf(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// A grant creates one client, the one the realm document would render for a
// worker of that name holding that key: no second shape for a granted
// worker, and nothing else in the realm touched.
func TestAGrantCreatesOneClientAsTheRealmRendersAWorker(t *testing.T) {
	k := anotherWorkerKey(t)
	s := newStubAdmin(t, "xynolog", allAccountReps())

	rep, err := grantWorker(s.srv.URL, "xynolog", "admin-token", "xynolog-gateway", "alice", k)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	if !slices.Equal(rep.created, []string{"xynolog-worker-alice"}) || len(s.created) != 1 {
		t.Fatalf("created = %v (POSTed %d), want xynolog-worker-alice alone", rep.created, len(s.created))
	}
	got, _ := json.Marshal(s.created[0])
	want, _ := json.Marshal(workerClient("alice", k, "xynolog-gateway"))
	if string(got) != string(want) {
		t.Errorf("the granted client is not the one the realm renders for a worker:\n got: %s\nwant: %s", got, want)
	}
	if len(s.updated) != 0 || len(s.mappers) != 0 || len(s.deleted) != 0 {
		t.Errorf("a grant changed more than its client: PUT %v, mappers %v, DELETE %v", s.updated, s.mappers, s.deleted)
	}
}

// Granting the same key again changes nothing, so a grant can be repeated to
// confirm it.
func TestAGrantOfTheSameKeyAgainChangesNothing(t *testing.T) {
	k := anotherWorkerKey(t)
	s := newStubAdmin(t, "xynolog", append(allAccountReps(), workerRep("alice", k)))

	rep, err := grantWorker(s.srv.URL, "xynolog", "admin-token", "xynolog-gateway", "alice", k)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	if !slices.Equal(rep.present, []string{"xynolog-worker-alice"}) || len(rep.created)+len(rep.updated) != 0 {
		t.Errorf("report = %+v, want the grant present and nothing changed", rep)
	}
	if len(s.created)+len(s.updated)+len(s.mappers)+len(s.deleted) != 0 {
		t.Errorf("a repeated grant wrote to the realm: POST %v, PUT %v, mappers %v, DELETE %v", s.created, s.updated, s.mappers, s.deleted)
	}
}

// A worker granted before a worker had its own role alone and a name gets both
// when the same key is granted again.
func TestAGrantBringsAnOlderOneUpToDate(t *testing.T) {
	k := anotherWorkerKey(t)
	s := newStubAdmin(t, "xynolog", append(allAccountReps(), olderWorker(workerRep("alice", k))))

	rep, err := grantWorker(s.srv.URL, "xynolog", "admin-token", "xynolog-gateway", "alice", k)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	if got, want := s.stamps("xynolog-worker-alice"), []string{"kind=agent", "name=xynolog-worker-alice", `roles=["xynolog-worker"]`}; !slices.Equal(got, want) {
		t.Errorf("the granted worker's token says %v, want %v", got, want)
	}
	if len(rep.updated) != 1 || len(s.updated)+len(s.created) != 0 {
		t.Errorf("report = %+v, client PUTs %v, POSTs %v; want its claims alone changed", rep, s.updated, s.created)
	}
}

// Another key under the same name replaces the old one on the same client,
// so the worker keeps its account, and with it its identity: the client is
// updated, never deleted and made again.
func TestAGrantOfANewKeyReplacesTheOldOnTheSameClient(t *testing.T) {
	old, k := anotherWorkerKey(t), anotherWorkerKey(t)
	s := newStubAdmin(t, "xynolog", append(allAccountReps(), workerRep("alice", old)))

	rep, err := grantWorker(s.srv.URL, "xynolog", "admin-token", "xynolog-gateway", "alice", k)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	patch, ok := s.updated["xynolog-worker-alice"]
	if !ok {
		t.Fatalf("the client kept the old key; PUTs: %v", s.updated)
	}
	attributes, _ := patch["attributes"].(map[string]any)
	if attributes["jwt.credential.public.key"] != k.public || attributes["jwt.credential.kid"] != k.thumbprint {
		t.Errorf("the client was not given the new key: %v", attributes)
	}
	if len(s.created) != 0 || len(s.deleted) != 0 {
		t.Errorf("the client was made again rather than updated: POST %v, DELETE %v", s.created, s.deleted)
	}
	if len(rep.updated) != 1 || !strings.Contains(rep.updated[0], k.thumbprint) || !strings.Contains(rep.updated[0], old.thumbprint) {
		t.Errorf("updated = %v, want one entry naming both keys", rep.updated)
	}
}

// A revoke deletes the client granted under that name, and no other: not
// another grant, not this machine's worker, not a service's.
func TestARevokeDeletesThatClientAndNoOther(t *testing.T) {
	s := newStubAdmin(t, "xynolog", append(allAccountReps(),
		workerRep("alice", anotherWorkerKey(t)), workerRep("bob", anotherWorkerKey(t))))

	revoked, err := revokeWorker(s.srv.URL, "xynolog", "admin-token", "alice")
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if !revoked || !slices.Equal(s.deleted, []string{"xynolog-worker-alice"}) {
		t.Fatalf("revoked=%v, deleted %v, want xynolog-worker-alice alone", revoked, s.deleted)
	}
	if len(s.created)+len(s.updated)+len(s.mappers) != 0 {
		t.Errorf("a revoke wrote to the realm: POST %v, PUT %v, mappers %v", s.created, s.updated, s.mappers)
	}
}

// Revoking a name nothing was granted under deletes nothing, and says so
// rather than passing for a revocation.
func TestARevokeOfNoGrantDeletesNothing(t *testing.T) {
	s := newStubAdmin(t, "xynolog", append(allAccountReps(), workerRep("bob", anotherWorkerKey(t))))

	revoked, err := revokeWorker(s.srv.URL, "xynolog", "admin-token", "alice")
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if revoked || len(s.deleted) != 0 {
		t.Fatalf("revoked=%v, deleted %v, for a name nothing was granted under", revoked, s.deleted)
	}
}

// Neither reaches an account: a grant makes a client, a revoke deletes one,
// and Keycloak keeps a client's own account with it.
func TestGrantAndRevokeTouchNoUsersEndpoint(t *testing.T) {
	s := newStubAdmin(t, "xynolog", allAccountReps())
	if _, err := grantWorker(s.srv.URL, "xynolog", "admin-token", "xynolog-gateway", "alice", anotherWorkerKey(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := revokeWorker(s.srv.URL, "xynolog", "admin-token", "alice"); err != nil {
		t.Fatal(err)
	}
	if s.touched("/users") {
		t.Error("a grant or a revoke reached a users endpoint")
	}
}

// A grant reads what `xynolog worker key` prints on the worker's machine, in
// either form, and registers the same key from both.
func TestAGrantReadsWhatTheWorkerKeyVerbPrints(t *testing.T) {
	k := testWorkerKey()
	fromSet, err := readGrantedKey([]byte(workerKeySet(k)))
	if err != nil || fromSet != k.registeredKey {
		t.Errorf("from the JWK Set: %v, %+v; want %+v", err, fromSet, k.registeredKey)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.signer.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	fromPEM, err := readGrantedKey(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	if err != nil || fromPEM != k.registeredKey {
		t.Errorf("from the PEM: %v, %+v; want %+v", err, fromPEM, k.registeredKey)
	}
}

// What a grant must not register: a private key, which has stopped being
// private by being handed over; a key the worker cannot sign RS256 with; a key
// set naming its key by another id than the one its assertions carry; and
// anything that is not a key.
func TestAGrantRefusesAKeyItMustNotRegister(t *testing.T) {
	k := testWorkerKey()
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKIXPublicKey(&ec.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	var set map[string][]map[string]string
	if err := json.Unmarshal([]byte(workerKeySet(k)), &set); err != nil {
		t.Fatal(err)
	}
	withMember := func(name, value string) string {
		jwk := map[string]string{}
		for m, v := range set["keys"][0] {
			jwk[m] = v
		}
		jwk[name] = value
		b, _ := json.Marshal(map[string]any{"keys": []map[string]string{jwk}})
		return string(b)
	}
	two, _ := json.Marshal(map[string]any{"keys": []map[string]string{set["keys"][0], set["keys"][0]}})
	without := func(name string) string {
		jwk := map[string]string{}
		for m, v := range set["keys"][0] {
			if m != name {
				jwk[m] = v
			}
		}
		b, _ := json.Marshal(map[string]any{"keys": []map[string]string{jwk}})
		return string(b)
	}

	for _, c := range []struct{ why, file, want string }{
		{"the private half, as the worker keeps it", k.private, "private key"},
		{"a private member in a key set", withMember("d", "AQAB"), "private key"},
		{"a key the worker cannot sign RS256 with", string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: ecDER})), "not an RSA key"},
		{"a key set naming its key by another id", withMember("kid", "another-id"), "thumbprint"},
		{"a key set of two keys", string(two), "registers one"},
		{"a key set's key of no type", without("kty"), "not an RSA key"},
		{"a key set's key with no modulus", without("n"), `"n" is not base64url`},
		{"a key set's key whose exponent is not base64url", withMember("e", "not base64url!"), `"e" is not base64url`},
		{"a key set's key whose exponent no int holds", withMember("e", "AQAAAAAAAAAAAAE"), "exponent is out of range"},
		{"a certificate, not a public key", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")})), `not a PUBLIC KEY`},
		{"a PEM public key that is not one", string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("x")})), "a PUBLIC KEY that is not one"},
		{"no key at all", "hello", "neither a JWK Set nor a PEM"},
	} {
		if _, err := readGrantedKey([]byte(c.file)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one saying %q", c.why, err, c.want)
		}
	}
}

// The workers other people run are every worker the realm holds but this
// machine's, which it knows by the key each account holds and not by its name:
// one that is off, or whose key was made again, is still its own, and one that
// is called what this machine's is, and holds a key it never gave, is not.
func TestTheWorkersOfOthersAreNoneOfThisMachines(t *testing.T) {
	harness.Home(t)
	u := NewUI(true)
	local, ok := loadOrCreateWorkerKey(u, localWorker)
	if !ok {
		t.Fatal("no key")
	}
	if _, ok := loadOrCreateWorkerKey(u, "cloud"); !ok {
		t.Fatal("no key")
	}
	old, alice, theirs := anotherWorkerKey(t), anotherWorkerKey(t), anotherWorkerKey(t)
	changed(t, func(s *workerState) { s.registered("a.example:kb", "removed", old.thumbprint) })
	locked := workerRep("alice", alice)
	locked["enabled"] = false
	s := newStubAdmin(t, "xynolog", append(allAccountReps()[:len(secretClients)],
		workerRep(localWorker, local.registeredKey), workerRep("cloud", theirs), workerRep("removed", old), locked))

	others, err := otherWorkers(u, s.srv.URL, "xynolog", "admin-token", "a.example:kb")
	if err != nil {
		t.Fatal(err)
	}
	want := []realmWorker{
		{name: "alice", subject: subjectOf("xynolog-worker-alice")},
		{name: "cloud", subject: subjectOf("xynolog-worker-cloud"), enabled: true},
	}
	if !slices.Equal(others, want) {
		t.Errorf("others = %+v, want %+v", others, want)
	}
}

// A realm that refuses the change: the grant and the revoke fail, naming the
// client and the answer, and never report it made. A revoke that reported a
// worker revoked when it still signs in would be the worst answer it has.
func TestGrantAndRevokeReportARefusedChange(t *testing.T) {
	s := newStubAdmin(t, "xynolog", append(allAccountReps(), workerRep("alice", anotherWorkerKey(t))))
	s.refuseWrites = true
	for _, c := range []struct {
		what string
		err  func() error
		want string
	}{
		{"a new grant", func() error {
			_, err := grantWorker(s.srv.URL, "xynolog", "admin-token", "xynolog-gateway", "bob", anotherWorkerKey(t))
			return err
		}, "creating xynolog-worker-bob: HTTP 403"},
		{"a new key", func() error {
			_, err := grantWorker(s.srv.URL, "xynolog", "admin-token", "xynolog-gateway", "alice", anotherWorkerKey(t))
			return err
		}, "updating xynolog-worker-alice: HTTP 403"},
		{"a revoke", func() error {
			revoked, err := revokeWorker(s.srv.URL, "xynolog", "admin-token", "alice")
			if revoked {
				t.Error("a refused revoke reported the worker revoked")
			}
			return err
		}, "deleting xynolog-worker-alice: HTTP 403"},
	} {
		if err := c.err(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.what, err, c.want)
		}
	}
}
