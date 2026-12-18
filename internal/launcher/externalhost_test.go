package launcher

import (
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"

	"github.com/xynolog/sdk/go/api"

	"github.com/xynolog/cli/internal/launcher/stack"
)

// mappedLoopback: an IPv6 host that is this machine's IPv4 loopback, so a test
// dials an IPv6 host wherever IPv4 runs.
const mappedLoopback = "::ffff:127.0.0.1"

// parseHostPort gives the host bare, as net.JoinHostPort takes it. An IPv6
// host is bracketed where a port follows it; one stated with no port is the
// whole of what is stated.
func TestParseHostPortGivesTheHostBare(t *testing.T) {
	for _, c := range []struct {
		stated string
		host   string
		port   int
	}{
		{"nats.example.com:4223", "nats.example.com", 4223},
		{"nats.example.com", "nats.example.com", 0},
		{"nats://nats.example.com:4223", "nats.example.com", 4223},
		{"[fd00::7]:4223", "fd00::7", 4223},
		{"nats://[fd00::7]:4223", "fd00::7", 4223},
		{"[fd00::7]", "fd00::7", 0},
		{"fd00::7", "fd00::7", 0},
	} {
		if host, port := parseHostPort(c.stated); host != c.host || port != c.port {
			t.Errorf("parseHostPort(%q) = %q, %d, want %q, %d", c.stated, host, port, c.host, c.port)
		}
	}
}

// A daemon somebody else runs at an IPv6 host is planned at the bare host,
// whether its document states a host or a URL, and status probes it at an
// endpoint that brackets the host.
func TestAnExternalDaemonAtAnIPv6HostIsProbedWhereItsDocumentSays(t *testing.T) {
	for _, c := range []struct {
		role     string
		state    func(*testing.T, *stack.Stack) *issuerDocument
		port     int
		endpoint string
	}{
		{"graph", func(t *testing.T, st *stack.Stack) *issuerDocument {
			asSomebodyElses(st, nil, "graph")
			st.KnowledgeIndex.Spec.Graph.External.Uri = "bolt://[fd00::7]:9999"
			return issuerFor(t, st)
		}, 9999, "tcp:[fd00::7]:9999"},
		{"vectors", func(t *testing.T, st *stack.Stack) *issuerDocument {
			asSomebodyElses(st, nil, "vectors")
			st.KnowledgeIndex.Spec.Vectors.External.Host = "fd00::7"
			return issuerFor(t, st)
		}, 6334, "http://[fd00::7]:6334/readyz"},
		{"identity-store", func(t *testing.T, st *stack.Stack) *issuerDocument {
			issuer := fixtureIssuer(t)
			asSomebodyElses(st, issuer, "identity-store")
			issuer.spec.Database.External.Host = "fd00::7"
			return issuer
		}, 5433, "tcp:[fd00::7]:5433"},
		{"messaging", func(t *testing.T, st *stack.Stack) *issuerDocument {
			asSomebodyElses(st, nil, "messaging")
			st.KnowledgeBase.Spec.Messaging.External.Servers = "nats://[fd00::7]:4223"
			return issuerFor(t, st)
		}, 4223, "tcp:[fd00::7]:4223"},
		{"identity", func(t *testing.T, st *stack.Stack) *issuerDocument {
			trustExternalIssuer(st, "keycloak", "http://[fd00::7]:8443/realms/kb")
			return nil
		}, 8443, "tcp:[fd00::7]:8443"},
		{"embedding", func(t *testing.T, st *stack.Stack) *issuerDocument {
			endpoint := "http://[fd00::7]:11500"
			st.KnowledgeIndex.Spec.Embedding.Endpoint = &endpoint
			return issuerFor(t, st)
		}, 11500, "http://[fd00::7]:11500/api/version"},
		{"inference", func(t *testing.T, st *stack.Stack) *issuerDocument {
			baseURL := "http://[fd00::7]:8080"
			provider := st.Inference.Spec.Providers[api.InferenceProviderAnthropic]
			provider.BaseURL = &baseURL
			st.Inference.Spec.Providers[api.InferenceProviderAnthropic] = provider
			return issuerFor(t, st)
		}, 8080, "tcp:[fd00::7]:8080"},
	} {
		t.Run(c.role, func(t *testing.T) {
			st := fixtureStack(t, "anthropic")
			rp := mustPlanWith(t, st, c.state(t, st)).Roles[c.role]
			if rp.Presence != presenceExternal || rp.Address != "fd00::7" || rp.Port != c.port {
				t.Fatalf("%s is planned %s at %q port %d, want somebody else's at \"fd00::7\" port %d", c.role, rp.Presence, rp.Address, rp.Port, c.port)
			}
			if got := externalEndpoint(c.role, rp); got != c.endpoint {
				t.Errorf("status probes %s at %q, want %q", c.role, got, c.endpoint)
			}
		})
	}
}

// A daemon somebody else runs at an IPv6 host is reachable where a start
// dials it, where status probes it, and where status says it probed it.
func TestAnExternalDaemonAtAnIPv6HostIsReachableToStartAndStatus(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	tcpPort := listener.Addr().(*net.TCPAddr).Port
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	httpPort := server.Listener.Addr().(*net.TCPAddr).Port
	at := func(port int) string { return net.JoinHostPort(mappedLoopback, strconv.Itoa(port)) }

	for _, c := range []struct {
		role  string
		state func(*testing.T, *stack.Stack) *issuerDocument
		probe string
	}{
		{"identity-store", func(t *testing.T, st *stack.Stack) *issuerDocument {
			issuer := fixtureIssuer(t)
			asSomebodyElses(st, issuer, "identity-store")
			issuer.spec.Database.External.Host, issuer.spec.Database.External.Port = mappedLoopback, tcpPort
			return issuer
		}, "tcp://" + at(tcpPort)},
		{"vectors", func(t *testing.T, st *stack.Stack) *issuerDocument {
			asSomebodyElses(st, nil, "vectors")
			st.KnowledgeIndex.Spec.Vectors.External.Host, st.KnowledgeIndex.Spec.Vectors.External.Port = mappedLoopback, httpPort
			return issuerFor(t, st)
		}, "http://" + at(httpPort) + "/readyz"},
		{"messaging", func(t *testing.T, st *stack.Stack) *issuerDocument {
			asSomebodyElses(st, nil, "messaging")
			st.KnowledgeBase.Spec.Messaging.External.Servers = "nats://" + at(tcpPort)
			return issuerFor(t, st)
		}, "tcp://" + at(tcpPort)},
	} {
		t.Run(c.role, func(t *testing.T) {
			st := fixtureStack(t, "anthropic")
			rp := mustPlanWith(t, st, c.state(t, st)).Roles[c.role]
			if !verifyExternal(NewUI(true), c.role, rp) {
				t.Errorf("a start could not dial %s at %q port %d", c.role, rp.Address, rp.Port)
			}
			endpoint := externalEndpoint(c.role, rp)
			if !probeHealth(endpoint) {
				t.Errorf("status could not probe %s at %q", c.role, endpoint)
			}
			view := stackView{key: fixtureKB(t).key(), st: &StackState{Services: map[string]ServiceState{
				c.role: {Provided: providedExternal, Driver: rp.Driver, Endpoint: endpoint},
			}}}
			if row := readRow(view, c.role, nil); row.word != "reachable" || row.probe != c.probe {
				t.Errorf("status shows %s %s at %q, want reachable at %q", c.role, row.word, row.probe, c.probe)
			}
		})
	}
}

// A remote provider at an IPv6 host is asked at an origin that brackets the
// host, and the origin read back from the endpoint its start records is the
// same one.
func TestARemoteProviderAtAnIPv6HostIsAskedAtABracketedOrigin(t *testing.T) {
	for _, c := range []struct {
		host   string
		port   int
		origin string
	}{
		{"api.anthropic.com", 443, "https://api.anthropic.com"},
		{"fd00::7", 443, "https://[fd00::7]"},
		{"fd00::7", 8080, "http://[fd00::7]:8080"},
	} {
		if got := saasBase(c.host, c.port); got != c.origin {
			t.Errorf("saasBase(%q, %d) = %q, want %q", c.host, c.port, got, c.origin)
		}
		rp := rolePlan{Role: "inference", Presence: presenceExternal, Driver: "anthropic", Address: c.host, Port: c.port}
		if got := anthropicBase(externalEndpoint("inference", rp)); got != c.origin {
			t.Errorf("the origin read back from %s port %d's endpoint is %q, want %q", c.host, c.port, got, c.origin)
		}
	}
}

// The Keycloak the launcher runs keeps its realms on a PostgreSQL somebody
// else runs at an IPv6 host, at a JDBC URL that brackets the host.
func TestKeycloakReachesAnExternalDatabaseAtAnIPv6Host(t *testing.T) {
	st, issuer := fixtureStack(t, "anthropic"), fixtureIssuer(t)
	asSomebodyElses(st, issuer, "identity-store")
	issuer.spec.Database.External.Host = "fd00::7"
	fc := flowCtx{plan: mustPlanWith(t, st, issuer), stack: st}
	env := issuerServerEnv(fc, exposure{rt: "docker", addr: dockerHostAlias}, dockerHostAlias)
	if want := "KC_DB_URL=jdbc:postgresql://[fd00::7]:5433/" + issuer.spec.Database.Name; !slices.Contains(env, want) {
		t.Errorf("Keycloak is run with %q, want %q", env, want)
	}
}
