package launcher

// discovery.go — the launcher's half of KB discovery: publish the launcher's
// KB view where the Browser can read it. <StateDir>/discovery/kbs.json is an
// EXPORT VIEW regenerated on every stack mutation (saveStackSet is the single
// writer), and the Browser container mounts the directory read-only at
// /discovery. Never stack.json itself — that file is launcher-private (PIDs,
// staging paths) — and never a secret or credential: endpoints only, login
// stays the Browser's per-KB business.
//
// The view's schemas are Protocol's DiscoveryDocument and DiscoveredKB, written
// in protocol/definitions/schemas/discovery/ and printed as
// protocol/specs/src/discovery/DiscoveryDocument.json and DiscoveredKB.json.
// That directory is a standalone contract: its schemas $ref only one another,
// by rule, so binding them never drags in the API surface (see
// protocol/definitions/schemas/discovery/README.md). The types are the Go
// SDK's, generated from the same schemas (api.DiscoveryDocument,
// api.DiscoveredKB), so schema drift is a compile error here, not a review
// promise. version is the compatibility gate: consumers must ignore documents
// they do not understand.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/xynolog/sdk/go/api"
)

// writeDiscovery renders the view. An EMPTY stack set writes an empty list —
// an absent file is ambiguous ("no launcher?" vs "nothing running"), an
// empty list says plainly that the launcher manages nothing right now.
func writeDiscovery(ss *StackSet) {
	dir := StateDir()
	if dir == "" {
		return
	}
	kbs := []api.DiscoveredKB{}
	for _, p := range publishedKBs(ss) {
		kbs = append(kbs, p.kb)
	}
	b, err := json.MarshalIndent(api.DiscoveryDocument{Version: 1, Kbs: kbs}, "", "  ")
	if err != nil {
		return
	}
	ddir := filepath.Join(dir, "discovery")
	if os.MkdirAll(ddir, 0o755) != nil {
		return
	}
	tmp := filepath.Join(ddir, ".kbs.json.tmp")
	if os.WriteFile(tmp, append(b, '\n'), 0o644) != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(ddir, "kbs.json"))
}

// publishedKB: an entry of the discovery document, and the stack it is of.
type publishedKB struct {
	stack *StackState
	kb    api.DiscoveredKB
}

// publishedKBs: the entries the discovery document publishes for ss, each
// with the stack it is of.
func publishedKBs(ss *StackSet) []publishedKB {
	opt := func(v string) *string {
		if v == "" {
			return nil
		}
		return &v
	}
	// AT MOST ONE ENTRY PER ADDRESS. An entry is a promise about what lives at
	// a `host:port`, and only one process can bind a port — so two entries
	// claiming one address means at most one promise is true. A consumer
	// cannot repair that from the outside: it has an address, and an address
	// cannot say which KB is which. With two entries claiming
	// localhost:4000, the Browser renders the user's own KB under the other
	// repo's name.
	//
	// The local stacks are published first and win their addresses: each
	// `start` verified its port was free, refused one another local stack
	// claims, and its containers bound it, which is the strongest claim
	// available here. A codespace forward must then prove it still exists.
	// `did` is REQUIRED in the schema, so an entry without one cannot be
	// published at all. `start` refuses a KB that declares no site.domain,
	// which is where a user gets a fix-it they can act on; these guards are
	// the last resort that keeps a malformed document off disk if a record
	// without one is in the set.
	claimed := map[int]bool{}
	var kbs []publishedKB
	roots := loadRoots().Roots
	for _, st := range localStacks(ss) {
		if st.KBDid == "" {
			continue
		}
		e := api.DiscoveredKB{Host: "localhost", Port: 4000, Placement: api.KbPlacementLocal,
			Did: st.KBDid, ManagedBy: "xynolog-launcher"}
		// The gateway endpoint carries the real port when the config moved it.
		if b, ok := st.Services["gateway"]; ok {
			if p := portFromEndpoint(b.Endpoint); p != 0 {
				e.Port = p
			}
		}
		if claimed[e.Port] {
			continue // a stale record of a port another local stack holds
		}
		// The site name the start recorded on the root's row, as the did is
		// the one it recorded on the stack: what was started, not what the
		// tree says now.
		for _, r := range roots {
			if r.Path == st.KBRoot && r.SiteName != "" {
				e.SiteName = opt(r.SiteName)
			}
		}
		claimed[e.Port] = true
		kbs = append(kbs, publishedKB{stack: st, kb: e})
	}
	for _, c := range codespaceStacks(ss) {
		if c.Codespace.ForwardPort == 0 {
			continue // no local endpoint to offer
		}
		if c.KBDid == "" {
			// A remote KB the launcher cannot identify. Unlike the local case
			// there is no config here to fix, so this cannot be a refusal and
			// the entry is dropped. Whether a start should warn about it, or
			// refuse after all, is an open question.
			continue
		}
		// A forward that is not running is an address nothing answers.
		// dropCollidingForwards zeroes the PID when it kills a forward the
		// local stack needs but KEEPS the port, so the record that resolved a
		// collision is exactly the one that must not be republished as live.
		// forwardProcAlive, not forwardAlive: the question is whether OUR
		// forward still exists, and dialing the port would answer "yes" for
		// whoever else took it — the confusion this whole rule exists to end.
		if !forwardProcAlive(c.Codespace.ForwardPID) {
			continue
		}
		if claimed[c.Codespace.ForwardPort] {
			continue // someone with a better claim already published it
		}
		claimed[c.Codespace.ForwardPort] = true
		kbs = append(kbs, publishedKB{stack: c, kb: api.DiscoveredKB{
			Host: "localhost", Port: c.Codespace.ForwardPort, Placement: api.KbPlacementCodespace,
			Repo: opt(c.Codespace.Repo), Did: c.KBDid, ManagedBy: "xynolog-launcher",
		}})
	}
	return kbs
}

// portFromEndpoint digs the port out of a recorded health endpoint
// (http://localhost:4000/api/health, tcp:localhost:5432).
func portFromEndpoint(ep string) int {
	ep = strings.TrimPrefix(ep, "http://")
	ep = strings.TrimPrefix(ep, "https://")
	ep = strings.TrimPrefix(ep, "tcp:")
	if i := strings.IndexByte(ep, '/'); i >= 0 {
		ep = ep[:i]
	}
	if i := strings.LastIndexByte(ep, ':'); i >= 0 {
		n := 0
		for _, r := range ep[i+1:] {
			if r < '0' || r > '9' {
				return 0
			}
			n = n*10 + int(r-'0')
		}
		return n
	}
	return 0
}
