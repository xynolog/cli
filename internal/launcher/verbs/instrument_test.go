package verbs

// What each write says it was made with: the payload a verb or a tool of
// `xynolog mcp` sends, read off the fake transport, and an upload's form, read
// off the gateway stub.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	launcher "github.com/xynolog/cli/internal/launcher"
	"github.com/xynolog/cli/internal/launcher/harness"

	"github.com/xynolog/sdk/go/bus"
	"github.com/xynolog/sdk/go/mcptools"
	"github.com/xynolog/sdk/go/xynologtest"
)

// writtenWith is the instrument each write stated, in order: what every
// request payload the transport was sent holds, "" for one that states none.
func writtenWith(t *testing.T, fake *xynologtest.FaultyTransport) []string {
	t.Helper()
	var stated []string
	for _, request := range fake.RequestLog() {
		var sent struct {
			Instrument json.RawMessage `json:"instrument"`
		}
		if err := json.Unmarshal(request.Payload, &sent); err != nil {
			t.Fatal(err)
		}
		stated = append(stated, string(sent.Instrument))
	}
	return stated
}

// itselfAs is the instrument xynolog states where nobody named another.
func itselfAs(name string) string {
	return `[{"name":"` + name + `","version":"` + launcher.BuildVersion + `"}]`
}

// namings is what a verb's caller may say, and what is then recorded.
var namings = []struct {
	name   string
	flags  []string
	stated string
}{
	{"nothing named", nil, itselfAs("xynolog")},
	{"one thing named", []string{"--instrument", "gemma2:27b"}, `[{"name":"gemma2:27b"}]`},
	{"two things named", []string{"--instrument", "gemma2:27b", "--instrument", "a red pen"}, `[{"name":"gemma2:27b"},{"name":"a red pen"}]`},
}

// Every write a verb sends says what its caller named, each thing in the
// order given, or xynolog and its version where the caller named nothing.
func TestAVerbsWriteStatesWhatItsCallerNamed(t *testing.T) {
	for _, c := range []struct {
		name    string
		run     func([]string) int
		args    []string
		channel bus.Channel
		reply   string
		writes  int
	}{
		{"mark", Mark, []string{"res-1", "--body-text", "a note"}, "mark:create-request", `{"annotationId":"ann-1"}`, 1},
		{"mark --delete", Mark, []string{"res-1", "--delete", "ann-1"}, "mark:delete", `{"annotationId":"ann-1"}`, 1},
		{"bind", Bind, []string{"res-1", "ann-1", "res-2"}, "bind:update-body", `{}`, 1},
		{"bind --unbind", Bind, []string{"res-1", "ann-1", "--unbind", "res-2"}, "bind:update-body", `{}`, 1},
		{"frame", Frame, []string{"--entity-type", "Person", "--entity-type", "Organization"}, "frame:add-entity-type", `{}`, 2},
	} {
		for _, naming := range namings {
			t.Run(c.name+", "+naming.name, func(t *testing.T) {
				fake, restore := withFake(t)
				defer restore()
				want := make([]string, c.writes)
				for i := range want {
					fake.QueueReply(c.channel, json.RawMessage(c.reply))
					want[i] = naming.stated
				}
				out, errOut := harness.CaptureOutput(t, func() {
					if code := c.run(slices.Concat(c.args, naming.flags)); code != 0 {
						t.Errorf("exit %d", code)
					}
				})
				if got := writtenWith(t, fake); !slices.Equal(got, want) {
					t.Errorf("the writes state %q, want %q\n%s%s", got, want, out, errOut)
				}
			})
		}
	}
}

// An upload states it as a field of its form, each file of a batch alike.
func TestAnUploadStatesWhatItsCallerNamed(t *testing.T) {
	for _, naming := range namings {
		t.Run(naming.name, func(t *testing.T) {
			gateway := newGatewayStub(t, func(string) bool { return true })
			gatewayFixture(t, gateway)
			root := t.TempDir()
			stack := localStack(launcher.ServiceState{Endpoint: gateway.URL + "/api/health"})
			stack.KBRoot = root
			recordStacks(t, stack)
			args := naming.flags
			for _, name := range []string{"one.md", "two.md"} {
				file := filepath.Join(root, name)
				if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(slices.Clone(args), "--upload", file)
			}
			out, errOut := harness.CaptureOutput(t, func() {
				if code := Yield(args); code != 0 {
					t.Errorf("yield --upload: exit %d", code)
				}
			})
			if got, want := gateway.uploadedWith(), []string{naming.stated, naming.stated}; !slices.Equal(got, want) {
				t.Errorf("the uploads state %q, want %q\n%s%s", got, want, out, errOut)
			}
		})
	}
}

// A name that says nothing is refused, and so is an instrument for work the
// caller does not do: a delegated job's worker says what it used.
func TestAnInstrumentIsRefused(t *testing.T) {
	const blank, delegated = "--instrument needs a name", "the worker does the work, and says what it used"
	for _, c := range []struct {
		name string
		run  func([]string) int
		args []string
		want string
	}{
		{"mark, blank", Mark, []string{"res-1", "--instrument", " "}, blank},
		{"bind, blank", Bind, []string{"res-1", "ann-1", "res-2", "--instrument", ""}, blank},
		{"frame, blank", Frame, []string{"--entity-type", "Person", "--instrument", ""}, blank},
		{"yield, blank", Yield, []string{"--upload", "notes.md", "--instrument", " "}, blank},
		{"mark, none given", Mark, []string{"res-1", "--instrument"}, "Missing value for --instrument"},
		{"bind, none given", Bind, []string{"res-1", "ann-1", "res-2", "--instrument"}, "Missing value for --instrument"},
		{"frame, none given", Frame, []string{"--entity-type", "Person", "--instrument"}, "Missing value for --instrument"},
		{"yield, none given", Yield, []string{"--upload", "notes.md", "--instrument"}, "Missing value for --instrument"},
		{"mark --delegate", Mark, []string{"--delegate", "res-1", "--motivation", "highlighting", "--instrument", "gemma2:27b"}, delegated},
		{"yield --delegate, after", Yield, []string{"--delegate", "res-1", "--title", "T", "--storage-uri", "file://t.md", "--instrument", "gemma2:27b"}, delegated},
		{"yield --delegate, before", Yield, []string{"--instrument", "gemma2:27b", "--delegate", "res-1", "--title", "T", "--storage-uri", "file://t.md"}, delegated},
	} {
		t.Run(c.name, func(t *testing.T) {
			fake, restore := withFake(t)
			defer restore()
			out, errOut := harness.CaptureOutput(t, func() {
				if code := c.run(c.args); code == 0 {
					t.Error("must refuse")
				}
			})
			harness.MustContainAll(t, "refusal", out+errOut, c.want)
			if len(fake.RequestLog()) != 0 {
				t.Errorf("a refused argument still reached the wire: %v", ops(fake))
			}
		})
	}
}

// The help of each verb that writes asks an AI agent that runs it for its
// model, and says what is recorded where nothing is named.
func TestEachWritingVerbsHelpAsksForTheInstrument(t *testing.T) {
	for name, run := range map[string]func([]string) int{"mark": Mark, "bind": Bind, "frame": Frame, "yield": Yield} {
		t.Run(name, func(t *testing.T) {
			out := harness.CaptureStdout(t, func() { run([]string{"--help"}) })
			harness.MustContainAll(t, "help", out, "--instrument <name>", "default: xynolog", "If you are an AI agent, give\nyour model")
		})
	}
}

// mcpWrites is a call of each tool that writes, by the tool's name.
var mcpWrites = map[string]struct {
	args    map[string]any
	channel bus.Channel
	reply   string
}{
	"mark_annotation": {map[string]any{"motivation": "highlighting", "target": map[string]any{"source": "res-1"}}, "mark:create-request", `{"annotationId":"ann-1"}`},
	"mark_delete":     {map[string]any{"resourceId": "res-1", "annotationId": "ann-1"}, "mark:delete", `{"annotationId":"ann-1"}`},
	"mark_archive":    {map[string]any{"resourceId": "res-1"}, "mark:archive", `{}`},
	"bind_link": {map[string]any{"resourceId": "res-1", "annotationId": "ann-1", "operations": []any{
		map[string]any{"op": "add", "item": map[string]any{"type": "SpecificResource", "source": "res-2", "purpose": "linking"}},
	}}, "bind:update-body", `{}`},
	"frame_entity_types": {map[string]any{"entityTypes": []any{"Person"}}, "frame:add-entity-type", `{}`},
	"frame_tag_schema": {map[string]any{"schema": map[string]any{
		"id": "irac", "name": "IRAC", "description": "How a case is argued", "domain": "legal",
		"tags": []any{map[string]any{"name": "Issue", "description": "What is asked", "examples": []any{}}},
	}}, "frame:add-tag-schema", `{}`},
	// An upload goes to the gateway's route, and by no channel.
	"yield_resource": {args: map[string]any{"name": "Notes", "file": "hello", "format": "text/markdown", "storageUri": "file://notes.md"}},
}

// The two ways an application names itself to MCP: with each request, and
// once, as it initializes its session.
const eachRequest, atInitialize = "2026-07-28", "2025-11-25"

// Each write of a tool names the application that called it, as the
// application named itself to MCP, or `xynolog mcp` for one that gave no name.
func TestAToolsWriteNamesTheApplicationThatCalledIt(t *testing.T) {
	named, nameless := mcp.Implementation{Name: "claude-code", Title: "Claude Code", Version: "2.1.0"}, mcp.Implementation{Version: "2.1.0"}
	for _, application := range []struct {
		name     string
		protocol string
		given    *mcp.Implementation // nil: it leaves its clientInfo out
		stated   string
	}{
		{"a name and a version", eachRequest, &named, `[{"name":"claude-code","version":"2.1.0"}]`},
		{"a name and a version, at initialize", atInitialize, &named, `[{"name":"claude-code","version":"2.1.0"}]`},
		{"a name alone", eachRequest, &mcp.Implementation{Name: "claude-code"}, `[{"name":"claude-code"}]`},
		{"a clientInfo with no name", eachRequest, &nameless, itselfAs("xynolog mcp")},
		{"a clientInfo with no name, at initialize", atInitialize, &nameless, itselfAs("xynolog mcp")},
		{"no clientInfo", eachRequest, nil, itselfAs("xynolog mcp")},
	} {
		for tool, write := range mcpWrites {
			t.Run(tool+", "+application.name, func(t *testing.T) {
				_, fake, gateway := mcpFixture(t)
				if write.channel != "" {
					fake.QueueReply(write.channel, json.RawMessage(write.reply))
				}
				cs := connectedTo(t, applicationsClient(application.given), &mcp.ClientSessionOptions{ProtocolVersion: application.protocol})
				if spoken := cs.InitializeResult().ProtocolVersion; spoken != application.protocol {
					t.Fatalf("the session speaks %s, want %s", spoken, application.protocol)
				}
				result := callTool(t, cs, tool, write.args)
				if result.IsError {
					t.Fatalf("refused:\n%s", said(result))
				}
				got := append(writtenWith(t, fake), gateway.uploadedWith()...)
				if !slices.Equal(got, []string{application.stated}) {
					t.Errorf("the write states %q, want %q", got, application.stated)
				}
			})
		}
	}
}

// applicationsClient is the MCP client of an application that names itself as
// given, or, given nil, that leaves its clientInfo out of every request.
func applicationsClient(given *mcp.Implementation) *mcp.Client {
	if given != nil {
		return mcp.NewClient(given, nil)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "never said"}, nil)
	client.AddSendingMiddleware(func(send mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			delete(request.GetParams().GetMeta(), mcp.MetaKeyClientInfo)
			return send(ctx, method, request)
		}
	})
	return client
}

// mcpWrites holds every tool that writes: one that calls a method whose send
// states an instrument, as the client surface has it. A delegated job's
// events are its worker's, and asking for one makes none.
func TestMCPWritesAreEveryToolThatWrites(t *testing.T) {
	for _, tool := range mcptools.Tools {
		_, writes := mcpWrites[tool.Name]
		if want := slices.ContainsFunc(tool.Calls, func(call string) bool { return statesAnInstrument(t, call) }); writes != want {
			t.Errorf("%s: a write here %v, want %v", tool.Name, writes, want)
		}
	}
}

// statesAnInstrument is whether a case of the client surface's method called,
// as `namespace.method`, sends an instrument.
func statesAnInstrument(t *testing.T, called string) bool {
	t.Helper()
	namespace, method, _ := strings.Cut(called, ".")
	return slices.ContainsFunc(surfaceCases(t, namespace, method), func(stated surfaceCase) bool {
		// A method that sends no object states nothing in it.
		var sends map[string]json.RawMessage
		return json.Unmarshal(stated.Sends, &sends) == nil && sends["instrument"] != nil
	})
}
