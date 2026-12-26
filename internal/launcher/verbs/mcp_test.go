package verbs

// `xynolog mcp`'s tools, in process: the server `xynolog mcp` runs, reached
// by an MCP client over the go-sdk's in-memory transports, its sessions the
// launcher's (launcher.Sessions) over the fixture's sign-in, the bus a
// FaultyTransport that logs what each call sent, the gateway a stub that says
// who the token is.

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	launcher "github.com/xynolog/cli/internal/launcher"

	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/bus"
	"github.com/xynolog/sdk/go/mcptools"
	"github.com/xynolog/sdk/go/xynologtest"
)

// mcpClient is an MCP client of `xynolog mcp`'s server, in process.
func mcpClient(t *testing.T) *mcp.ClientSession {
	t.Helper()
	return mcpClientWith(t, nil)
}

// mcpClientWith is mcpClient, the client made with options.
func mcpClientWith(t *testing.T, options *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	return connectedTo(t, mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, options), nil)
}

// connectedTo is client's session with the MCP server, over the sign-ins on
// disk.
func connectedTo(t *testing.T, client *mcp.Client, options *mcp.ClientSessionOptions) *mcp.ClientSession {
	t.Helper()
	sessions := launcher.NewSessions(launcher.NewUI(false), jobChannels...)
	t.Cleanup(sessions.Close)
	server, err := newMCPServer(sessions)
	if err != nil {
		t.Fatal(err)
	}
	serverSide, clientSide := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, serverSide, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := client.Connect(ctx, clientSide, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// mcpFixture is a recorded local stack signed in to, whose gateway says who
// the token is (did:web:example.org:users:t) and whose bus is fake, and an
// MCP client of the server over it.
func mcpFixture(t *testing.T) (*mcp.ClientSession, *xynologtest.FaultyTransport, *gatewayStub) {
	t.Helper()
	gateway := newGatewayStub(t, func(string) bool { return true })
	gatewayFixture(t, gateway)
	fake := xynologtest.NewFaultyTransport(xynologtest.FaultyConfig{Channels: bus.BridgedChannels})
	t.Cleanup(launcher.UseTransport(func(xynolog.HTTPTransportConfig) xynolog.Transport { return fake }))
	return mcpClient(t), fake, gateway
}

// callTool calls the tool name with args, and gives its result.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: a protocol error, where a tool answers its own: %v", name, err)
	}
	return result
}

// said is every text a result gives, in order.
func said(result *mcp.CallToolResult) string {
	var texts []string
	for _, content := range result.Content {
		if text, isText := content.(*mcp.TextContent); isText {
			texts = append(texts, text.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// structured is a result's structured content, as an object.
func structured(t *testing.T, result *mcp.CallToolResult) map[string]any {
	t.Helper()
	written, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(written, &object); err != nil {
		t.Fatalf("structured content is not an object: %s", written)
	}
	return object
}

// refusedNaming: the call was refused before anything was sent, naming each
// of names.
func refusedNaming(t *testing.T, call string, result *mcp.CallToolResult, names ...string) {
	t.Helper()
	text := said(result)
	if !result.IsError {
		t.Fatalf("%s was not refused:\n%s", call, text)
	}
	if !strings.Contains(text, "nothing was sent") {
		t.Errorf("%s's refusal does not say nothing was sent:\n%s", call, text)
	}
	for _, name := range names {
		if !strings.Contains(text, name) {
			t.Errorf("%s's refusal does not name %s:\n%s", call, name, text)
		}
	}
}

// argumentNames is the JSON names of a tool's argument type's fields, those
// of an embedded generated type among them.
func argumentNames(of reflect.Type) []string {
	var names []string
	for i := 0; i < of.NumField(); i++ {
		field := of.Field(i)
		if field.Anonymous {
			names = append(names, argumentNames(field.Type)...)
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		names = append(names, name)
	}
	return names
}

// Every tool has its work, and every work its tool; each work reads exactly
// the arguments its tool's input schema names, kb aside.
func TestMCPHandlersAreTheTools(t *testing.T) {
	tools := map[string]bool{}
	for _, tool := range mcptools.Tools {
		tools[tool.Name] = true
		handler, has := mcpHandlers[tool.Name]
		if !has {
			t.Errorf("%s has no work", tool.Name)
			continue
		}
		var input struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal([]byte(tool.Input), &input); err != nil {
			t.Fatal(err)
		}
		var schema []string
		for name := range input.Properties {
			if name != "kb" {
				schema = append(schema, name)
			}
		}
		read := argumentNames(reflect.TypeOf(handler.arguments))
		sort.Strings(schema)
		sort.Strings(read)
		if !slices.Equal(schema, read) {
			t.Errorf("%s's schema names %v, and its work reads %v", tool.Name, schema, read)
		}
		if _, hasKb := input.Properties["kb"]; hasKb != takesKb(tool) {
			t.Errorf("%s calls %v, and its schema's kb is %v", tool.Name, tool.Calls, hasKb)
		}
	}
	for name := range mcpHandlers {
		if !tools[name] {
			t.Errorf("the work %s is no tool's", name)
		}
	}
}

// tools/list gives every tool (the MCP library lists them by name), each with
// its title and description, its input schema an object that names no
// argument it does not take, and its hints.
func TestMCPToolsAreListed(t *testing.T) {
	verbFixture(t)
	cs := mcpClient(t)
	listed, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Tools) != len(mcptools.Tools) {
		t.Fatalf("listed %d tools, want %d", len(listed.Tools), len(mcptools.Tools))
	}
	byName := map[string]mcptools.Tool{}
	for _, tool := range mcptools.Tools {
		byName[tool.Name] = tool
	}
	for _, tool := range listed.Tools {
		want, known := byName[tool.Name]
		if !known {
			t.Errorf("tools/list gives %s, which is no tool of mcptools.Tools", tool.Name)
			continue
		}
		if tool.Title != want.Title || tool.Description != want.Description {
			t.Errorf("%s is listed titled %q, want %q, with its description", tool.Name, tool.Title, want.Title)
		}
		written, _ := json.Marshal(tool.InputSchema)
		var input struct {
			Type                 string `json:"type"`
			AdditionalProperties *bool  `json:"additionalProperties"`
		}
		_ = json.Unmarshal(written, &input)
		if input.Type != "object" || input.AdditionalProperties == nil || *input.AdditionalProperties {
			t.Errorf("%s's input schema is not an object that refuses what it does not name: %s", tool.Name, written)
		}
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint != want.ReadOnly {
			t.Errorf("%s's readOnlyHint is not %v", tool.Name, want.ReadOnly)
		}
		if !want.ReadOnly && (tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint != want.Destructive) {
			t.Errorf("%s's destructiveHint is not %v", tool.Name, want.Destructive)
		}
	}
}
