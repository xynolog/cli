package verbs

// `xynolog mcp`'s resources, each named by its link, as every client of a
// knowledge base names it: the knowledge base's did:web, never the key this
// machine keeps it under. A link that names no one knowledge base this
// machine is signed in to is refused, and the server picks none.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	launcher "github.com/xynolog/cli/internal/launcher"
	"github.com/xynolog/cli/internal/launcher/harness"

	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"
	"github.com/xynolog/sdk/go/bus"
	"github.com/xynolog/sdk/go/protocoldata"
	"github.com/xynolog/sdk/go/xynologtest"
)

// linkedFixture is stacks recorded and signed in to, every one of them
// answering as the knowledge base of domain, which holds the resource r1,
// named Chapter 1, whose text is "the text".
func linkedFixture(t *testing.T, domain string, stacks ...*launcher.StackState) (*mcp.ClientSession, *xynologtest.FaultyTransport) {
	t.Helper()
	gateway := newGatewayStub(t, func(string) bool { return true })
	gateway.documents["/resources/r1"] = "the text"
	gatewayFixture(t, gateway)
	for _, st := range stacks {
		if st.Codespace == nil {
			st.Services = map[string]launcher.ServiceState{"gateway": {Endpoint: gateway.URL + "/api/health"}}
		}
	}
	recordStacks(t, stacks...)
	store := xynolog.NewSignInStore(filepath.Join(launcher.StateDir(), xynolog.SignInFile))
	for _, st := range stacks {
		if err := store.Entry(launcher.StackKey(st)).Keep(context.Background(), api.StoredSession{
			Access: api.AccessToken(tokenTagged("token", 300*time.Second)), ClientId: xynolog.ScriptClientID,
		}); err != nil {
			t.Fatal(err)
		}
	}
	const r1 = `{"@context":"https://schema.org/","@id":"r1","name":"Chapter 1","representations":[],` +
		`"originatedFrom":{"address":"https://example.org/chapter-1","learned":"stated"}}`
	fake := xynologtest.NewFaultyTransport(xynologtest.FaultyConfig{Channels: bus.BridgedChannels,
		MakeResponse: func(operation bus.Channel, _ json.RawMessage) (json.RawMessage, error) {
			switch operation {
			case bus.BrowseKbRequested.Request().Channel():
				return json.RawMessage(`{"name":"kb","domain":"` + domain + `"}`), nil
			case bus.BrowseResourceRequested.Request().Channel():
				return json.RawMessage(`{"resource":` + r1 + `,"lastSequence":1}`), nil
			case bus.BrowseResourcesRequested.Request().Channel():
				return json.RawMessage(`{"resources":[` + r1 + `],"total":1,"offset":0,"limit":50}`), nil
			}
			return nil, fmt.Errorf("%s is not answered here", operation)
		}})
	t.Cleanup(launcher.UseTransport(func(xynolog.HTTPTransportConfig) xynolog.Transport { return fake }))
	return mcpClient(t), fake
}

// localOf is a local stack of the knowledge base did.
func localOf(did string) *launcher.StackState {
	return &launcher.StackState{Runtime: "container", KBDid: kbDid(did), KBRoot: "/kb"}
}

// codespaceOf is repo's codespace stack, with no forward up, of the knowledge
// base did.
func codespaceOf(t *testing.T, repo, did string) *launcher.StackState {
	t.Helper()
	var st launcher.StackState
	if err := json.Unmarshal([]byte(`{"codespace":{"name":"cs","repo":"`+repo+`","forwardPort":4001},"services":{}}`), &st); err != nil {
		t.Fatal(err)
	}
	if did != "" {
		st.KBDid = kbDid(did)
	}
	return &st
}

// read reads the resource link names, and gives its text or why not.
func read(t *testing.T, cs *mcp.ClientSession, link string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: link})
	if err != nil {
		return "", err
	}
	_, named, _ := strings.Cut(link, ":")
	if len(result.Contents) != 1 || result.Contents[0].URI != "xyno:"+named {
		t.Fatalf("%s was answered with %v", link, result.Contents)
	}
	return result.Contents[0].Text, nil
}

// listedLinks is the links resources/list gives, and what was said on stderr.
func listedLinks(t *testing.T, cs *mcp.ClientSession) ([]string, string) {
	t.Helper()
	links := []string{}
	_, stderr := harness.CaptureOutput(t, func() {
		listed, err := cs.ListResources(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, resource := range listed.Resources {
			links = append(links, resource.URI)
		}
	})
	return links, stderr
}

// A resource taken from somewhere else is answered with where, and how that
// was learned.
func TestMCPAResourceSaysWhereItCameFrom(t *testing.T) {
	cs, _ := linkedFixture(t, "example.org:my-kb", localOf("did:web:example.org:my-kb"))
	for tool, args := range map[string]map[string]any{"browse_resource": {"resourceId": "r1"}, "browse_resources": {}} {
		answered := callTool(t, cs, tool, args)
		if text := jsonText(answered.StructuredContent); answered.IsError ||
			!strings.Contains(text, `"originatedFrom":{"address":"https://example.org/chapter-1","learned":"stated"}`) {
			t.Errorf("%s answered %s", tool, text)
		}
	}
}

func TestMCPAResourceIsReadByItsLink(t *testing.T) {
	for did, link := range map[string]string{
		"did:web:example.org:my-kb":        "xyno:did:web:example.org:my-kb/resources/r1",
		"did:web:localhost%3A4000:demo":    "xyno:did:web:localhost%3A4000:demo/resources/r1",
		"did:web:b%C3%BCcher.example":      "xyno:did:web:b%C3%BCcher.example/resources/r1",
		"did:web:Example.ORG:KB":           "xyno:did:web:Example.ORG:KB/resources/r1",
		"did:web:example.org:resources:r0": "XYNO:did:web:example.org:resources:r0/resources/r1",
	} {
		cs, _ := linkedFixture(t, strings.TrimPrefix(did, "did:web:"), localOf(did))
		if text, err := read(t, cs, link); err != nil || text != "the text" {
			t.Errorf("%s read as %q, %v", link, text, err)
		}
	}
}

func TestMCPAResourceIsListedAndNamedByItsLink(t *testing.T) {
	cs, _ := linkedFixture(t, "example.org:my-kb", localOf("did:web:example.org:my-kb"))
	const link = "xyno:did:web:example.org:my-kb/resources/r1"
	if links, stderr := listedLinks(t, cs); len(links) != 1 || links[0] != link {
		t.Errorf("listed %v, want %s alone:\n%s", links, link, stderr)
	}
	if links := linksOf(callTool(t, cs, "browse_resource", map[string]any{"resourceId": "r1"})); len(links) != 1 || links[0] != link {
		t.Errorf("browse_resource links to %v, want %s", links, link)
	}
}

// linksOf is the links a tool's result gives.
func linksOf(result *mcp.CallToolResult) []string {
	var links []string
	for _, content := range result.Content {
		if link, isLink := content.(*mcp.ResourceLink); isLink {
			links = append(links, link.URI)
		}
	}
	return links
}

func TestMCPALinkTwoSignedInCopiesShareIsRefusedNamingBoth(t *testing.T) {
	const did, link = "did:web:example.org:my-kb", "xyno:did:web:example.org:my-kb/resources/r1"
	local, codespace := localOf(did), codespaceOf(t, "o/n", did)
	cs, fake := linkedFixture(t, "example.org:my-kb", local, codespace)
	_, err := read(t, cs, link)
	for _, want := range []string{did, "`" + launcher.StackKey(local) + "`", "`codespace:o/n`", "browse_resource"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a link two copies share was not refused naming %s: %v", want, err)
		}
	}
	links, stderr := listedLinks(t, cs)
	if len(links) != 0 || !strings.Contains(stderr, "`"+launcher.StackKey(local)+"`") || !strings.Contains(stderr, "`codespace:o/n`") {
		t.Errorf("listed %v where two copies share a did, saying:\n%s", links, stderr)
	}
	if sent := fake.RequestLog(); len(sent) != 0 {
		t.Errorf("%d requests were sent, and neither copy was chosen", len(sent))
	}
	// The call named its copy, and what it links to is one resource whichever
	// copy is asked for it.
	if links := linksOf(callTool(t, cs, "browse_resource", map[string]any{"kb": launcher.StackKey(local), "resourceId": "r1"})); len(links) != 1 || links[0] != link {
		t.Errorf("browse_resource links to %v, want %s", links, link)
	}
}

func TestMCPACopyNobodySignedInToMakesALinkNoLessPlain(t *testing.T) {
	const did = "did:web:example.org:my-kb"
	local := localOf(did)
	cs, _ := linkedFixture(t, "example.org:my-kb", local)
	recordStacks(t, local, codespaceOf(t, "o/n", did))
	if text, err := read(t, cs, "xyno:did:web:example.org:my-kb/resources/r1"); err != nil || text != "the text" {
		t.Errorf("read as %q, %v", text, err)
	}
}

func TestMCPAKnowledgeBaseWithNoRecordedDidHasNoLinks(t *testing.T) {
	undeclared := &launcher.StackState{Runtime: "container", KBRoot: "/kb"}
	cs, _ := linkedFixture(t, "example.org:my-kb", undeclared)
	links, stderr := listedLinks(t, cs)
	if len(links) != 0 || !strings.Contains(stderr, launcher.StackKey(undeclared)) {
		t.Errorf("listed %v for a knowledge base with no recorded did, saying:\n%s", links, stderr)
	}
	answered := callTool(t, cs, "browse_resource", map[string]any{"resourceId": "r1"})
	if answered.IsError || len(linksOf(answered)) != 0 {
		t.Errorf("browse_resource links to %v, with no did to write a link of:\n%s", linksOf(answered), said(answered))
	}
}

func TestMCPALinkToAKnowledgeBaseNotSignedInToIsRefusedNamingIt(t *testing.T) {
	cs, fake := linkedFixture(t, "example.org:my-kb", localOf("did:web:example.org:my-kb"))
	const did = "did:web:example.org:other"
	if _, err := read(t, cs, "xyno:"+did+"/resources/r1"); err == nil || !strings.Contains(err.Error(), did) || !strings.Contains(err.Error(), "knowledge_bases") {
		t.Errorf("a link was not refused naming %s: %v", did, err)
	}
	if sent := fake.RequestLog(); len(sent) != 0 {
		t.Errorf("a refused link sent %d requests", len(sent))
	}
}

// Protocol's identifiers/link-cases.json, as this server reads and writes a
// link: a resource's is read and written, and every other text is none, a
// knowledge base's own link and an annotation's among them.
func TestMCPLinkCases(t *testing.T) {
	text, err := os.ReadFile(harness.ProtocolSpec(t, "identifiers", "link-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var table protocoldata.IdentifiersLinkCases
	if err := json.Unmarshal(text, &table); err != nil {
		t.Fatal(err)
	}
	if len(table.Links) == 0 || len(table.Spellings) == 0 || len(table.Refused) == 0 {
		t.Fatalf("the table holds %d links, %d spellings and %d texts refused", len(table.Links), len(table.Spellings), len(table.Refused))
	}
	reads := func(why, link, knowledgeBase string, resourceID, annotationID *string) {
		did, resource, ok := readResourceLink(lowerScheme(link))
		if isResource := resourceID != nil && annotationID == nil; ok != isResource {
			t.Errorf("%s: %s is a resource's link: %t, read as one: %t", why, link, isResource, ok)
		} else if ok && (did.String() != knowledgeBase || resource.String() != *resourceID) {
			t.Errorf("%s: %s read as %s of %s", why, link, resource, did)
		}
	}
	for _, row := range table.Links {
		reads(row.Why, row.Link, row.KnowledgeBase, row.ResourceId, row.AnnotationId)
		if row.ResourceId == nil || row.AnnotationId != nil {
			continue
		}
		resource, err := api.ParseResourceId(*row.ResourceId)
		if err != nil {
			t.Fatal(err)
		}
		if written := resourceLink(kbDid(row.KnowledgeBase), resource); written != row.Link {
			t.Errorf("%s: wrote %s, want %s", row.Why, written, row.Link)
		}
	}
	for _, row := range table.Spellings {
		reads(row.Why, row.Spelling, row.KnowledgeBase, row.ResourceId, row.AnnotationId)
	}
	for _, row := range table.Refused {
		if did, resource, ok := readResourceLink(lowerScheme(row.Link)); ok {
			t.Errorf("%s: %q read as %s of %s", row.Why, row.Link, resource, did)
		}
	}
}

// A link has one spelling, but for its scheme's case, and names a resource
// alone. What is none is refused as no resource, and reaches no knowledge base.
func TestMCPATextThatIsNoResourcesLinkIsRefused(t *testing.T) {
	cs, fake := linkedFixture(t, "example.org:my-kb", localOf("did:web:example.org:my-kb"))
	const kb = "xyno:did:web:example.org:my-kb"
	for _, text := range []string{
		"xyno://example.org/my-kb/resources/r1", "xyno:did:web:example.org:%6Dy-kb/resources/r1", kb, kb + "/resources/r1/annotations/a1",
		kb + "/resources/__system__", kb + "/resources/r%31", kb + "/resources/r1?", kb + "/resources/r1#a1", kb + "/resources/r1\n",
	} {
		if got, err := read(t, cs, text); err == nil {
			t.Errorf("%q was read as %q", text, got)
		}
	}
	if sent := fake.RequestLog(); len(sent) != 0 {
		t.Errorf("texts that are no link sent %d requests", len(sent))
	}
}

// The recorded did is what the launcher was told: a codespace can be made
// again with another, so what is reached says which knowledge base it is.
func TestMCPALinkWhoseKnowledgeBaseIsNowAnotherIsRefused(t *testing.T) {
	cs, fake := linkedFixture(t, "example.org:another", localOf("did:web:example.org:my-kb"))
	_, err := read(t, cs, "xyno:did:web:example.org:my-kb/resources/r1")
	for _, want := range []string{"did:web:example.org:my-kb", "did:web:example.org:another"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a link whose knowledge base is now another was not refused naming %s: %v", want, err)
		}
	}
	if sent := requestsOf(fake, bus.BrowseResourceRequested.Request().Channel()); len(sent) != 0 {
		t.Errorf("another knowledge base was asked for the resource")
	}
}
