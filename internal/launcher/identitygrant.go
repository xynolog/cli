package launcher

// identitygrant.go — `xynolog identity workers`, `grant` and `revoke`: the
// workers other people run that a realm the launcher runs lets in, letting one
// in by the public half of its key, and taking it back.
//
// Admitting a participant is one act, whoever it is: `xynolog useradd` admits
// a person by an account; a grant gives a principal named by its key the
// worker's role. The client is called what the operator calls the worker, and
// the key is registered on it. A new key for the same name replaces the old on
// the same client, so the principal — the client's own account, whose subject
// the gateway names it by — stays the same.
//
// What a grant registers is public. Nothing secret passes between the
// operator and the worker's owner either way.

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"strings"
)

// workerClientPrefix: what every worker's client id begins with; its name
// follows.
const workerClientPrefix = "xynolog-worker-"

// workerClientID: the realm client of the worker name.
func workerClientID(name string) string { return workerClientPrefix + name }

// realmWorker: a worker's account at a realm: its name there, the subject its
// tokens carry, and whether the realm lets it sign in.
type realmWorker struct {
	name, subject string
	enabled       bool
}

// machineAccounts: what this machine knows its own workers' accounts by at the
// knowledge base at domain: for each of names, the key kept here, and the one
// its account there was last given.
func machineAccounts(u *UI, domain string, names []string) (realmAccounts, bool) {
	state, ok := keptWorkers(u)
	if !ok {
		return realmAccounts{}, false
	}
	accounts := realmAccounts{domain: domain, registered: state.KnowledgeBases[domain].Keys}
	for _, name := range names {
		key, ok := keptWorkerKey(u, name)
		if !ok {
			return realmAccounts{}, false
		}
		accounts.workers = append(accounts.workers, workerAccount{name: name, key: key})
	}
	return accounts, true
}

// readGrantedKey: the key a grant registers, from what `xynolog worker key`
// prints on the worker's machine — its JWK Set, or with --pem its PEM. RSA
// only, since the worker signs RS256. A private key is refused before
// anything is sent: what is registered is public, and a private key handed
// over has stopped being private. A JWK Set naming its key by another id than
// its thumbprint is refused too: the worker names its key by its thumbprint,
// and the realm refuses an assertion naming a key the client does not hold.
func readGrantedKey(b []byte) (registeredKey, error) {
	if block, _ := pem.Decode(b); block != nil {
		if strings.Contains(block.Type, "PRIVATE") {
			return registeredKey{}, fmt.Errorf("this is a private key; give the public half, which `xynolog worker key` prints")
		}
		if block.Type != "PUBLIC KEY" {
			return registeredKey{}, fmt.Errorf("a PEM %q, not a PUBLIC KEY", block.Type)
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return registeredKey{}, fmt.Errorf("a PUBLIC KEY that is not one: %v", err)
		}
		pub, ok := parsed.(*rsa.PublicKey)
		if !ok {
			return registeredKey{}, fmt.Errorf("not an RSA key: the worker signs its assertions with RS256")
		}
		return registeredKeyOf(pub)
	}
	var set struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(b, &set); err != nil {
		return registeredKey{}, fmt.Errorf("neither a JWK Set nor a PEM public key")
	}
	if len(set.Keys) != 1 {
		return registeredKey{}, fmt.Errorf("a JWK Set of %d keys; a grant registers one", len(set.Keys))
	}
	jwk := set.Keys[0]
	if _, private := jwk["d"]; private {
		return registeredKey{}, fmt.Errorf("this is a private key; give the public half, which `xynolog worker key` prints")
	}
	if jwk["kty"] != "RSA" {
		return registeredKey{}, fmt.Errorf("not an RSA key: the worker signs its assertions with RS256")
	}
	member := func(name string) (*big.Int, error) {
		s, _ := jwk[name].(string)
		raw, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil || len(raw) == 0 {
			return nil, fmt.Errorf("the key's %q is not base64url", name)
		}
		return new(big.Int).SetBytes(raw), nil
	}
	n, err := member("n")
	if err != nil {
		return registeredKey{}, err
	}
	e, err := member("e")
	if err != nil {
		return registeredKey{}, err
	}
	if !e.IsInt64() {
		return registeredKey{}, fmt.Errorf("the key's exponent is out of range")
	}
	k, err := registeredKeyOf(&rsa.PublicKey{N: n, E: int(e.Int64())})
	if err != nil {
		return registeredKey{}, err
	}
	if kid, named := jwk["kid"]; named && kid != k.thumbprint {
		return registeredKey{}, fmt.Errorf("the key set names its key %v, but its thumbprint is %s, which the worker's assertions name", kid, k.thumbprint)
	}
	return k, nil
}

// grantWorker gives the worker whose key is k the worker's role at realm, under
// name: the client workerClient renders, created when absent, else brought to
// k, unlocked, and brought to the claims the realm document states. A second
// grant of the same key changes nothing.
func grantWorker(base, realm, token, audience, name string, k registeredKey) (syncReport, error) {
	have, err := existingClients(base, realm, token)
	if err != nil {
		return syncReport{}, err
	}
	var rep syncReport
	err = reconcileAccount(base, realm, token, have, workerClient(name, k, audience), workerClaims(name), &k, &rep)
	return rep, err
}

// otherWorkers: the account of every worker the realm lets in, or has locked,
// that is none of this machine's (realmAccounts.ours), by name.
func otherWorkers(u *UI, base, realm, token, domain string) ([]realmWorker, error) {
	have, err := existingClients(base, realm, token)
	if err != nil {
		return nil, err
	}
	names := workersHeld(have)
	mine, ok := machineAccounts(u, domain, names)
	if !ok {
		return nil, fmt.Errorf("which workers are this machine's own cannot be read")
	}
	var others []realmWorker
	for _, name := range names {
		c := have[workerClientID(name)]
		if mine.ours(name, c.thumbprint()) {
			continue
		}
		subject, err := accountSubject(base, realm, token, c)
		if err != nil {
			return nil, fmt.Errorf("reading the account of %s: %w", workerClientID(name), err)
		}
		others = append(others, realmWorker{name: name, subject: subject, enabled: c.enabled()})
	}
	return others, nil
}

// accountSubject: the subject the tokens of c's own account carry.
func accountSubject(base, realm, token string, c existingClient) (string, error) {
	req, err := adminRequest(http.MethodGet, base+"/admin/realms/"+realm+"/clients/"+c.uuid+"/service-account-user", token, nil)
	if err != nil {
		return "", err
	}
	resp, err := adminHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var account struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&account); err != nil {
		return "", err
	}
	if account.ID == "" {
		return "", fmt.Errorf("it states no id")
	}
	return account.ID, nil
}

// revokeWorker deletes the client of the worker name, and no other, when it is
// there. Keycloak deletes the client's own account with it, so the worker's
// next sign-in is refused.
func revokeWorker(base, realm, token, name string) (revoked bool, err error) {
	have, err := existingClients(base, realm, token)
	if err != nil {
		return false, err
	}
	c, held := have[workerClientID(name)]
	if !held {
		return false, nil
	}
	if err := deleteClient(base, realm, token, c.uuid); err != nil {
		return false, fmt.Errorf("deleting %s: %w", workerClientID(name), err)
	}
	return true, nil
}

func deleteClient(base, realm, token, uuid string) error {
	req, _ := http.NewRequest(http.MethodDelete, base+"/admin/realms/"+realm+"/clients/"+uuid, nil)
	req.Header.Set("Authorization", "Bearer "+token)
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
