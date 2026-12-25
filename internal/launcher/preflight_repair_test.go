package launcher

import (
	"net/http"
	"strings"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
)

// The refusal must name the repair that applies to THIS issuer.
//
// `xynolog identity sync` reaches a realm the launcher runs and nothing else:
// it needs the admin password this root persisted, and it reconciles the
// accounts this root's realm would import. Offering it for an issuer somebody else runs sends an
// operator to a command that cannot help them; withholding it for a realm the
// launcher runs leaves them to infer the one command that fixes it. The two
// branches are one bool apart, which is exactly how they come to be collapsed
// later — hence this test.
func TestPreflightIdentityNamesTheRepairForThisIssuer(t *testing.T) {
	// A realm that has the other clients but not the dispatcher: the shape a
	// realm imported before a service was added actually has.
	srv := stubIssuer(t, func(clientID string) (int, string) {
		if clientID == serviceClientID("dispatcher") {
			return http.StatusUnauthorized, `{"error":"invalid_client"}`
		}
		return http.StatusOK, grantBody(map[string]any{
			"roles":   stampedRoles(clientID),
			kindClaim: agentKind,
			"aud":     testAudience,
		})
	})

	for _, tc := range []struct {
		name    string
		managed bool
		want    []string
		absent  []string
	}{
		{
			name:    "a realm this launcher runs",
			managed: true,
			want:    []string{"xynolog-dispatcher", "xynolog identity sync", "xynolog start"},
			// The foreign-issuer instructions are noise here: there is no
			// client for the operator to create by hand.
			absent: []string{"XYNOLOG_OIDC_CLIENT_SECRET_"},
		},
		{
			name:    "an issuer somebody else runs",
			managed: false,
			want:    []string{"xynolog-dispatcher", "XYNOLOG_OIDC_CLIENT_SECRET_"},
			// Naming sync here would send them to a command that cannot
			// reach their realm and would fail on the missing admin password.
			absent: []string{"xynolog identity sync"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var passed bool
			_, got := harness.CaptureOutput(t, func() {
				x := &liveExec{u: NewUI(true)}
				passed = x.preflightIdentity(srv.URL, testAudience, testAccounts(), 0, catalogBrowser().Spec.Port, tc.managed)
			})
			if passed {
				t.Fatal("a realm missing a service client passed the preflight")
			}
			for _, s := range tc.want {
				if !strings.Contains(got, s) {
					t.Errorf("refusal does not name %q:\n%s", s, got)
				}
			}
			for _, s := range tc.absent {
				if strings.Contains(got, s) {
					t.Errorf("refusal names %q, which does not apply to this issuer:\n%s", s, got)
				}
			}
		})
	}
}

// A job:claim is authorized by the worker role: a worker whose token lacks it
// authenticates perfectly and can never claim a job. The refusal must say which
// client and what it cannot do, and — for a realm this launcher runs — that
// `xynolog identity sync` reconciles the client's roles mapper, then `xynolog
// start`. For an issuer somebody else runs the role is theirs to grant, and
// sync must not be named. (The worker's client id carries the role string, so
// the text is asserted on "claim", not on the role.)
func TestPreflightIdentityNamesTheRepairForARoleLessWorker(t *testing.T) {
	srv := stubIssuer(t, func(clientID string) (int, string) {
		roles := stampedRoles(clientID)
		if clientID == serviceClientID("worker") {
			roles = []string{serviceRole} // the mapper value from before the worker role
		}
		return http.StatusOK, grantBody(map[string]any{"roles": roles, "aud": testAudience, kindClaim: agentKind})
	})

	for _, tc := range []struct {
		name    string
		managed bool
		want    []string
		absent  []string
	}{
		{
			name:    "a realm this launcher runs",
			managed: true,
			want:    []string{serviceClientID("worker"), "claim", "xynolog identity sync", "xynolog start"},
		},
		{
			name:    "an issuer somebody else runs",
			managed: false,
			want:    []string{serviceClientID("worker"), "claim"},
			absent:  []string{"xynolog identity sync"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var passed bool
			_, got := harness.CaptureOutput(t, func() {
				x := &liveExec{u: NewUI(true)}
				passed = x.preflightIdentity(srv.URL, testAudience, testAccounts(), 0, catalogBrowser().Spec.Port, tc.managed)
			})
			if passed {
				t.Fatal("a realm whose worker cannot claim passed the preflight")
			}
			for _, s := range tc.want {
				if !strings.Contains(got, s) {
					t.Errorf("refusal does not name %q:\n%s", s, got)
				}
			}
			for _, s := range tc.absent {
				if strings.Contains(got, s) {
					t.Errorf("refusal names %q, which does not apply to this issuer:\n%s", s, got)
				}
			}
		})
	}
}

// A worker's key the realm refuses is a client sync repairs in a realm this
// launcher runs — it knows the key, as it never knows a secret — so the
// paragraph sending the operator to delete a client with a different secret
// does not apply. At an issuer somebody else runs, the operator registers the
// key `xynolog worker key` prints; no secret is theirs to supply.
func TestPreflightIdentityNamesTheRepairForARefusedWorkerKey(t *testing.T) {
	srv := stubIssuer(t, func(clientID string) (int, string) {
		if clientID == serviceClientID("worker") {
			return http.StatusUnauthorized, `{"error":"invalid_client"}`
		}
		return http.StatusOK, grantBody(map[string]any{"roles": stampedRoles(clientID), "aud": testAudience, kindClaim: agentKind})
	})

	for _, tc := range []struct {
		name    string
		managed bool
		want    []string
		absent  []string
	}{
		{
			name:    "a realm this launcher runs",
			managed: true,
			want:    []string{serviceClientID("worker"), "xynolog identity sync", "the worker's key", "xynolog start"},
			absent:  []string{"DIFFERENT secret", "XYNOLOG_OIDC_CLIENT_SECRET_"},
		},
		{
			name:    "an issuer somebody else runs",
			managed: false,
			want:    []string{serviceClientID("worker"), "signed-JWT", "xynolog worker key"},
			absent:  []string{"xynolog identity sync", "XYNOLOG_OIDC_CLIENT_SECRET_"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var passed bool
			_, got := harness.CaptureOutput(t, func() {
				x := &liveExec{u: NewUI(true)}
				passed = x.preflightIdentity(srv.URL, testAudience, testAccounts(), 0, catalogBrowser().Spec.Port, tc.managed)
			})
			if passed {
				t.Fatal("a realm refusing the worker's key passed the preflight")
			}
			for _, s := range tc.want {
				if !strings.Contains(got, s) {
					t.Errorf("refusal does not name %q:\n%s", s, got)
				}
			}
			for _, s := range tc.absent {
				if strings.Contains(got, s) {
					t.Errorf("refusal names %q, which does not apply to this cause:\n%s", s, got)
				}
			}
		})
	}
}
