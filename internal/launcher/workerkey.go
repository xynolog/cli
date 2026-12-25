package launcher

// workerkey.go — the keys the machine's workers prove themselves with.
//
// One RSA key for each worker, not one per root: a worker serves any number of
// knowledge bases, and each one's realm registers the key's public half on one
// client, workerClientID(name). The private half never leaves the machine: it
// reaches that worker's container as XYNOLOG_OIDC_CLIENT_KEY, and the worker
// signs each sign-in with it (RFC 7523, the SDK's KeyCredential). No secret is
// sent, and none is kept for a worker in a root.

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"path/filepath"

	xynolog "github.com/xynolog/sdk/go"
)

// custodyWorkerKey: the custody name of the key of the worker name, an RSA
// private key, PKCS#8 PEM.
func custodyWorkerKey(name string) string {
	if name == localWorker {
		return "worker-key"
	}
	return "worker-key-" + name
}

// workerKeyBits: a worker's key's size. RS256 signs with it.
const workerKeyBits = 2048

// sharedStateDir: what the launcher keeps for this machine rather than for
// one root, beside the roots' state (stateRootDir). "" when homeless.
func sharedStateDir() string {
	d := dataDir()
	if d == "" {
		return ""
	}
	return filepath.Join(d, "shared")
}

// registeredKey: what a realm holds of a worker's key — its public half, and
// the thumbprint it is named by.
type registeredKey struct {
	public     string // base64 DER SubjectPublicKeyInfo: jwt.credential.public.key
	thumbprint string // RFC 7638: jwt.credential.kid, and the kid each assertion names
}

// registeredKeyOf: what a realm holds of pub.
func registeredKeyOf(pub *rsa.PublicKey) (registeredKey, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return registeredKey{}, err
	}
	return registeredKey{public: base64.StdEncoding.EncodeToString(der), thumbprint: xynolog.JWKThumbprint(pub)}, nil
}

// workerKey: a worker's key as the launcher hands it on — what the
// realm's client holds of it, its private half for the worker's container, and
// the key itself for the preflight to sign with. A plan holds placeholders and
// no key.
type workerKey struct {
	registeredKey
	private string          // PKCS#8 PEM: XYNOLOG_OIDC_CLIENT_KEY
	signer  *rsa.PrivateKey // nil in a plan
}

// workerKeyOf: what the launcher hands on of key.
func workerKeyOf(key *rsa.PrivateKey) (workerKey, error) {
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return workerKey{}, err
	}
	registered, err := registeredKeyOf(&key.PublicKey)
	if err != nil {
		return workerKey{}, err
	}
	return workerKey{
		registeredKey: registered,
		private:       string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})),
		signer:        key,
	}, nil
}

// keptWorkerKey: the key of the worker name, from the shared store
// (sharedCustody); the zero key when none is kept there.
func keptWorkerKey(u *UI, name string) (workerKey, bool) {
	if sharedStateDir() == "" {
		return workerKey{}, true
	}
	store, held := sharedCustody(), custodyWorkerKey(name)
	kept, ok := store.get(u, held)
	if !ok || kept == "" {
		return workerKey{}, ok
	}
	key, err := xynolog.ParsePrivateKeyPEM(kept)
	if err != nil {
		u.Fail("The key of the worker %s at %s cannot be read: %v", name, store.where(held), err)
		return workerKey{}, false
	}
	k, err := workerKeyOf(key)
	if err != nil {
		u.Fail("The key of the worker %s at %s: %v", name, store.where(held), err)
		return workerKey{}, false
	}
	return k, true
}

// loadOrCreateWorkerKey: the key of the worker name, generated and kept on its
// first use.
func loadOrCreateWorkerKey(u *UI, name string) (workerKey, bool) {
	if sharedStateDir() == "" {
		u.Fail("No home directory resolvable, so there is nowhere to keep a worker's key.")
		return workerKey{}, false
	}
	if k, ok := keptWorkerKey(u, name); !ok || k.thumbprint != "" {
		return k, ok
	}
	key, err := rsa.GenerateKey(rand.Reader, workerKeyBits)
	if err != nil {
		u.Fail("Generating the key of the worker %s: %v", name, err)
		return workerKey{}, false
	}
	k, err := workerKeyOf(key)
	if err != nil {
		u.Fail("Generating the key of the worker %s: %v", name, err)
		return workerKey{}, false
	}
	if !sharedCustody().put(u, custodyWorkerKey(name), k.private) {
		return workerKey{}, false
	}
	u.Log("Key of the worker %s: %s", name, u.Dim("generated and kept ("+k.thumbprint+")"))
	return k, true
}

// workerClient: the realm client of the worker name, whoever runs it. It
// proves itself with a signed assertion (client-jwt) the realm checks with the
// key's public half: no secret. The realm names the key by its thumbprint,
// which each assertion's header names too: Keycloak refuses an assertion
// naming a key the client does not.
func workerClient(name string, k registeredKey, audience string) map[string]any {
	return accountClient(workerClientID(name), "Xynolog worker "+name, map[string]any{
		"clientAuthenticatorType": clientJWT,
		"attributes":              workerKeyAttributes(k),
	}, audience, workerClaims(name))
}

// clientJWT: Keycloak's authenticator for a client that proves itself with an
// assertion it signs.
const clientJWT = "client-jwt"

// workerKeyAttributes: the attributes by which a client-jwt client holds the
// key it checks assertions with: the key itself, not a JWKS URL to fetch it
// from, and the thumbprint each assertion names it by.
func workerKeyAttributes(k registeredKey) map[string]string {
	return map[string]string{
		"use.jwks.url":              "false",
		"jwt.credential.public.key": k.public,
		"jwt.credential.kid":        k.thumbprint,
	}
}
