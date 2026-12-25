package launcher

import (
	"net/http"
	"strings"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
)

// A refusal names the repair for what is wrong with the account, at this
// issuer. A start that Keycloak's admin let in has just put right all it can,
// so what is left takes somebody: a secret it cannot know, a key that is
// another machine's, a token something else at the realm changes. One that the
// admin refused needs the password. And at an issuer somebody else runs,
// `xynolog identity sync` reaches nothing, so naming it would send its operator
// to a command that cannot help them.
func TestARefusalNamesTheRepairForItsCauseAtThisIssuer(t *testing.T) {
	const sync, password, secret, console = "xynolog identity sync", "KC_BOOTSTRAP_ADMIN_PASSWORD", "XYNOLOG_OIDC_CLIENT_SECRET_DISPATCHER", "admin console"
	refusing := func(refused string) func(string) (int, string) {
		return func(clientID string) (int, string) {
			if clientID == refused {
				return http.StatusUnauthorized, `{"error":"invalid_client"}`
			}
			return http.StatusOK, grantBody(healthyClaims(clientID))
		}
	}
	roleTooMany := func(clientID string) (int, string) {
		claims := healthyClaims(clientID)
		if clientID == serviceClientID("worker") {
			claims["roles"] = []string{serviceRole, workerRole}
		}
		return http.StatusOK, grantBody(claims)
	}
	for _, c := range []struct {
		why    string
		grant  func(string) (int, string) // nil: an issuer that does not answer
		access realmAccess
		want   []string
		absent []string
	}{
		{"a service's secret, at a realm just brought up to date", refusing(serviceClientID("dispatcher")), realmOpened,
			[]string{"xynolog-dispatcher", "another secret", console, "xynolog start"}, []string{sync, password, secret}},
		{"a service's secret, at a realm whose admin refused the start", refusing(serviceClientID("dispatcher")), realmClosed,
			[]string{"xynolog-dispatcher", password, "xynolog start"}, []string{sync, secret, console}},
		{"a service's secret, at somebody else's issuer", refusing(serviceClientID("dispatcher")), realmElsewhere,
			[]string{"xynolog-dispatcher", secret}, []string{sync, password, console}},

		{"the worker's key, at a realm just brought up to date", refusing(serviceClientID("worker")), realmOpened,
			[]string{"xynolog-worker-local", "another key", "another machine", sync, "xynolog start"}, []string{password, console, "XYNOLOG_OIDC_CLIENT_SECRET_"}},
		{"the worker's key, at a realm whose admin refused the start", refusing(serviceClientID("worker")), realmClosed,
			[]string{"xynolog-worker-local", password, "xynolog start"}, []string{sync, console, "XYNOLOG_OIDC_CLIENT_SECRET_"}},
		{"the worker's key, at somebody else's issuer", refusing(serviceClientID("worker")), realmElsewhere,
			[]string{"xynolog-worker-local", "signed-JWT", "xynolog worker key"}, []string{sync, password, console, "XYNOLOG_OIDC_CLIENT_SECRET_"}},

		{"a role too many, at a realm just brought up to date", roleTooMany, realmOpened,
			[]string{"xynolog-worker-local", serviceRole, "client scope", console}, []string{sync, password}},
		{"a role too many, at a realm whose admin refused the start", roleTooMany, realmClosed,
			[]string{"xynolog-worker-local", serviceRole, password, "xynolog start"}, []string{sync, console}},
		{"a role too many, at somebody else's issuer", roleTooMany, realmElsewhere,
			[]string{"xynolog-worker-local", serviceRole, "yours to set"}, []string{sync, password, console, "signed-JWT", "XYNOLOG_OIDC_CLIENT_SECRET_"}},

		{"an issuer that does not answer, whose realm was just brought up to date", nil, realmOpened,
			[]string{"reachable"}, []string{sync, password, console}},
		{"an issuer that does not answer, somebody else's", nil, realmElsewhere,
			[]string{"reachable"}, []string{sync, password, console, "yours to"}},
	} {
		t.Run(c.why, func(t *testing.T) {
			issuer := "http://127.0.0.1:1"
			if c.grant != nil {
				issuer = stubIssuer(t, c.grant).URL
			}
			var passed bool
			_, got := harness.CaptureOutput(t, func() {
				x := &liveExec{u: NewUI(true)}
				passed = x.preflightIdentity(issuer, testAudience, testAccounts(), 0, catalogBrowser().Spec.Port, c.access)
			})
			if passed {
				t.Fatal("the check passed")
			}
			for _, s := range c.want {
				if !strings.Contains(got, s) {
					t.Errorf("the refusal does not say %q:\n%s", s, got)
				}
			}
			for _, s := range c.absent {
				if strings.Contains(got, s) {
					t.Errorf("the refusal says %q, which does not apply:\n%s", s, got)
				}
			}
		})
	}
}

// A worker nobody named is warned about, and the start goes on: it goes on to
// the clients people sign in through, which this issuer does not serve.
func TestAStartGoesOnWithAWorkerNobodyNamed(t *testing.T) {
	srv := stubIssuer(t, func(clientID string) (int, string) {
		return http.StatusOK, grantBody(healthyClaims(clientID, "name"))
	})
	stdout, stderr := harness.CaptureOutput(t, func() {
		(&liveExec{u: NewUI(false)}).preflightIdentity(srv.URL, testAudience, testAccounts(), 0, catalogBrowser().Spec.Port, realmElsewhere)
	})
	harness.MustContainAll(t, "stdout", stdout, "xynolog-worker-local: the token carries no `name`", "Service accounts: 7 verified at the realm")
	if strings.Contains(stderr, "cannot use the accounts") {
		t.Errorf("a worker nobody named was refused:\n%s", stderr)
	}
}
