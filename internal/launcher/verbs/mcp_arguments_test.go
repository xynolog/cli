package verbs

// The TypeScript server's bug, as cases `xynolog mcp` must not repeat (the
// user: "tool arguments are unvalidated, and it invents a 'Generated'
// title"). A call is held to its tool's input schema, which is the spec's,
// before anything is sent; a refusal names every fault; a value the caller
// did not state is not sent, and where the SDK's surface states what a call
// that states nothing sends (protocol/specs/src/client/surface.json), that is what is
// sent, for every SDK alike.

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/xynolog/sdk/go/bus"
)

func TestMCPAGenerationWithoutItsTitleOrStorageUriIsRefused(t *testing.T) {
	cs, fake, _ := mcpFixture(t)
	for _, missing := range []string{"title", "storageUri"} {
		args := map[string]any{"resourceId": "res-1", "annotationId": "ann-1", "title": "Derived", "storageUri": "file://generated/out.md"}
		delete(args, missing)
		refusedNaming(t, "yield_generate without "+missing, callTool(t, cs, "yield_generate", args), "`"+missing+"`")
	}
	if sent := fake.RequestLog(); len(sent) != 0 {
		t.Errorf("a refused generation sent %d requests, the first on %s", len(sent), sent[0].Channel)
	}
	for _, frame := range fake.Emitted() {
		if strings.Contains(string(frame.Payload), "Generated") {
			t.Errorf("a title the caller never gave was sent on %s: %s", frame.Channel, frame.Payload)
		}
	}
}

func TestMCPAGatherSendsTheWindowStatedAndRefusesOneOutOfBounds(t *testing.T) {
	cs, fake, _ := mcpFixture(t)
	gathering := bus.GatherRequested.Request().Channel()

	// Nothing stated: the tool states no option of its own, and the SDK sends
	// none, so the gatherer decides the window and each context.
	callTool(t, cs, "gather_annotation", map[string]any{"resourceId": "res-1", "annotationId": "ann-1"})
	gathers := requestsOf(fake, gathering)
	if len(gathers) != 1 {
		t.Fatalf("gathered %d times, want once", len(gathers))
	}
	payload := string(gathers[0].Payload)
	for _, unstated := range []string{"contextWindow", "includeSourceContext", "includeTargetContext"} {
		if strings.Contains(payload, unstated) {
			t.Errorf("a gather that stated no %s sent one: %s", unstated, payload)
		}
	}

	// What is stated is sent, a false among it.
	callTool(t, cs, "gather_annotation", map[string]any{"resourceId": "res-1", "annotationId": "ann-1",
		"options": map[string]any{"contextWindow": 500, "includeSourceContext": false, "includeTargetContext": true}})
	if gathers = requestsOf(fake, gathering); len(gathers) != 2 {
		t.Fatalf("gathered %d times, want twice", len(gathers))
	}
	for _, stated := range []string{`"contextWindow":500`, `"includeSourceContext":false`, `"includeTargetContext":true`} {
		if !strings.Contains(string(gathers[1].Payload), stated) {
			t.Errorf("a gather that stated %s did not send it: %s", stated, gathers[1].Payload)
		}
	}

	for _, outside := range []int{50, 9000} {
		refusedNaming(t, "a window outside 100 to 5000", callTool(t, cs, "gather_annotation", map[string]any{"resourceId": "res-1", "annotationId": "ann-1",
			"options": map[string]any{"contextWindow": outside}}), "`options.contextWindow`")
	}
	// A gather inside a composite is held to the same schema, under `gather`.
	refusedNaming(t, "match_link_targets with a window of 50", callTool(t, cs, "match_link_targets", map[string]any{"resourceId": "res-1", "referenceId": "ann-1",
		"gather": map[string]any{"contextWindow": 50}}), "`gather.contextWindow`")
	if gathers = requestsOf(fake, gathering); len(gathers) != 2 {
		t.Errorf("a refused window was sent: %d gathers", len(gathers))
	}
}

func TestMCPAListSendsTheOffsetStated(t *testing.T) {
	cs, fake, _ := mcpFixture(t)
	callTool(t, cs, "browse_resources", map[string]any{"offset": 20})
	callTool(t, cs, "match_resources", map[string]any{"search": "cat", "offset": 20})
	for _, channel := range []bus.Channel{bus.BrowseResourcesRequested.Request().Channel(), bus.MatchResourcesRequested.Request().Channel()} {
		sent := requestsOf(fake, channel)
		if len(sent) != 1 || !strings.Contains(string(sent[0].Payload), `"offset":20`) {
			t.Errorf("%s did not send the offset stated: %v", channel, sent)
		}
	}
	for _, tool := range []map[string]any{{"offset": -1}, {"offset": 1.5}} {
		refusedNaming(t, "browse_resources with an offset of "+jsonText(tool["offset"]), callTool(t, cs, "browse_resources", tool), "`offset`")
	}
}

// browse_related asks for the page its caller states, states none where its
// caller does not, and answers where the page stands among them all, and what
// each entry of it is: an annotation or a conversation.
func TestMCPARelationsPageIsTheOneStated(t *testing.T) {
	cs, fake, gateway := mcpFixture(t)
	gateway.documents["/resources/res-1/jsonld"] = `{"resource":{"@context":"https://schema.org/","@id":"res-1","name":"Cited","representations":[]},"annotations":[]}`
	asked := bus.GatherReferencedByRequested.Request().Channel()
	const referring = `[{"kind":"annotation","id":"ann-9","resourceName":"Citing","target":{"source":"res-9","selector":{"exact":"as it says"}}},` +
		`{"kind":"conversation","conversationId":"c-1","title":"What it says"}]`
	page := func(offset, limit int) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"referencedBy":%s,"total":120,"offset":%d,"limit":%d}`, referring, offset, limit))
	}
	for _, c := range []struct {
		stated        map[string]any
		offset, limit int
	}{
		{map[string]any{}, 0, 50},
		{map[string]any{"offset": 100, "limit": 20}, 100, 20},
	} {
		fake.QueueReply(asked, page(c.offset, c.limit))
		args := clone(c.stated)
		args["resourceId"] = "res-1"
		result := callTool(t, cs, "browse_related", args)
		if result.IsError {
			t.Fatalf("browse_related stating %v failed:\n%s", c.stated, said(result))
		}

		sent := requestsOf(fake, asked)
		var payload map[string]any
		if err := json.Unmarshal(sent[len(sent)-1].Payload, &payload); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"offset", "limit"} {
			want, stated := c.stated[name]
			got, has := payload[name]
			if has != stated || stated && got != float64(want.(int)) {
				t.Errorf("stating %v, it sent %s", c.stated, sent[len(sent)-1].Payload)
			}
		}

		answer := structured(t, result)
		for name, want := range map[string]int{"total": 120, "offset": c.offset, "limit": c.limit} {
			if answer[name] != float64(want) {
				t.Errorf("stating %v, its answer's %s is %v, want %d", c.stated, name, answer[name], want)
			}
		}
		var want any
		if err := json.Unmarshal([]byte(referring), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(answer["referencedBy"], want) {
			t.Errorf("stating %v, its answer lists %s, want the page's %s", c.stated, jsonText(answer["referencedBy"]), referring)
		}
	}
	if sent := requestsOf(fake, asked); len(sent) != 2 {
		t.Errorf("asked %d times, want once for each page", len(sent))
	}

	for _, limit := range []int{0, 101} {
		refusedNaming(t, "browse_related with a limit of "+jsonText(limit), callTool(t, cs, "browse_related", map[string]any{"resourceId": "res-1", "limit": limit}), "`limit`")
	}
}

func TestMCPAListSendsEveryFilterStated(t *testing.T) {
	cs, fake, _ := mcpFixture(t)
	callTool(t, cs, "browse_resources", map[string]any{"archived": true, "entityType": "Person", "limit": 7})
	sent := requestsOf(fake, bus.BrowseResourcesRequested.Request().Channel())
	if len(sent) != 1 {
		t.Fatalf("%d requests, want one", len(sent))
	}
	for _, stated := range []string{`"archived":true`, `"entityType":"Person"`, `"limit":7`} {
		if !strings.Contains(string(sent[0].Payload), stated) {
			t.Errorf("a list that stated %s did not send it: %s", stated, sent[0].Payload)
		}
	}
}

func TestMCPAListSendsNoFilterItWasNotGiven(t *testing.T) {
	cs, fake, _ := mcpFixture(t)
	callTool(t, cs, "browse_resources", map[string]any{})
	callTool(t, cs, "match_resources", map[string]any{"search": "cat"})
	for _, channel := range []bus.Channel{bus.BrowseResourcesRequested.Request().Channel(), bus.MatchResourcesRequested.Request().Channel()} {
		sent := requestsOf(fake, channel)
		if len(sent) != 1 {
			t.Fatalf("%d requests on %s, want one", len(sent), channel)
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(sent[0].Payload, &payload); err != nil {
			t.Fatal(err)
		}
		for _, unstated := range []string{"archived", "entityType"} {
			if _, has := payload[unstated]; has {
				t.Errorf("%s carries %s, which the call did not state: %s", channel, unstated, sent[0].Payload)
			}
		}
	}

	// match_resources' limit is the spec's: a whole number from 1 to 200.
	for _, limit := range []any{"ten", 0, 2.5} {
		refusedNaming(t, "match_resources with a limit of "+jsonText(limit), callTool(t, cs, "match_resources", map[string]any{"search": "cat", "limit": limit}), "`limit`")
	}
	// browse_resources' is a whole number from 1, with no greatest.
	for _, limit := range []any{"ten", 0, 2.5} {
		refusedNaming(t, "browse_resources with a limit of "+jsonText(limit), callTool(t, cs, "browse_resources", map[string]any{"limit": limit}), "`limit`")
	}
	if len(fake.RequestLog()) != 2 {
		t.Errorf("a refused limit was sent: %d requests", len(fake.RequestLog()))
	}
}

func jsonText(value any) string {
	written, _ := json.Marshal(value)
	return string(written)
}

// frame_entity_types answers with the entity types that were new to the
// vocabulary and those it had, and frame_tag_schema with whether it changed.
// An equal tag schema, and no entity type at all, change nothing.
func TestMCPAFrameToolSaysWhatChanged(t *testing.T) {
	schema := map[string]any{"schema": map[string]any{
		"id": "irac", "name": "IRAC", "description": "How a case is argued", "domain": "legal",
		"tags": []any{map[string]any{"name": "Issue", "description": "What is asked", "examples": []any{}}},
	}}
	types := func(names ...string) map[string]any {
		return map[string]any{"entityTypes": append([]string{}, names...)}
	}
	for _, c := range []struct {
		tool    string
		args    map[string]any
		channel bus.Channel
		changed []bool
		want    string
	}{
		{"frame_entity_types", types("Person", "Place"), "frame:add-entity-type", []bool{false, true}, `{"added":["Place"],"alreadyThere":["Person"]}`},
		{"frame_entity_types", types("Person"), "frame:add-entity-type", []bool{true}, `{"added":["Person"],"alreadyThere":[]}`},
		{"frame_entity_types", types("Person"), "frame:add-entity-type", []bool{false}, `{"added":[],"alreadyThere":["Person"]}`},
		{"frame_entity_types", types("Person", "Person"), "frame:add-entity-type", []bool{true, false}, `{"added":["Person"],"alreadyThere":[]}`},
		{"frame_entity_types", types("Person", "Person"), "frame:add-entity-type", []bool{false, false}, `{"added":[],"alreadyThere":["Person"]}`},
		{"frame_entity_types", types(), "frame:add-entity-type", nil, `{"added":[],"alreadyThere":[]}`},
		{"frame_tag_schema", schema, "frame:add-tag-schema", []bool{true}, `{"changed":true}`},
		{"frame_tag_schema", schema, "frame:add-tag-schema", []bool{false}, `{"changed":false}`},
	} {
		t.Run(c.want, func(t *testing.T) {
			cs, fake, _ := mcpFixture(t)
			for _, vocabulary := range c.changed {
				fake.QueueReply(c.channel, changed(vocabulary))
			}
			result := callTool(t, cs, c.tool, c.args)
			if result.IsError {
				t.Fatalf("%s failed:\n%s", c.tool, said(result))
			}
			if got := jsonText(structured(t, result)); got != c.want {
				t.Errorf("%s of %s answered %s, want %s", c.tool, jsonText(c.args), got, c.want)
			}
		})
	}
}

// A refusal part way tells which entity types were new until then, since
// those stay, and names no other as there.
func TestMCPAFrameToolRefusedPartWaySaysWhatWasNewUntilThen(t *testing.T) {
	for _, c := range []struct {
		changed []bool
		want    string
	}{
		{[]bool{true, false}, "The knowledge base refused it: vocabulary is frozen\nAdded before the failure: Person"},
		{[]bool{false, false}, "The knowledge base refused it: vocabulary is frozen"},
	} {
		cs, fake, _ := mcpFixture(t)
		for _, vocabulary := range c.changed {
			fake.QueueReply("frame:add-entity-type", changed(vocabulary))
		}
		fake.RefuseWhen(func(_ bus.Channel, payload json.RawMessage) json.RawMessage {
			if !strings.Contains(string(payload), "Place") {
				return nil
			}
			return json.RawMessage(`{"message":"vocabulary is frozen"}`)
		})
		result := callTool(t, cs, "frame_entity_types", map[string]any{"entityTypes": []string{"Person", "Organization", "Place", "Event"}})
		if !result.IsError || said(result) != c.want {
			t.Errorf("changing %v, then refused, answered (an error: %t) %q, want %q", c.changed, result.IsError, said(result), c.want)
		}
	}
}

// Every id is held to its kind's rule, mark's and bind's included, and a
// required one left out is named.
func TestMCPAnIdThatBreaksItsRuleOrIsMissingIsRefused(t *testing.T) {
	cs, fake, _ := mcpFixture(t)
	operations := []any{map[string]any{"op": "remove"}}
	for _, c := range []struct {
		tool string
		args map[string]any
		ids  []string
	}{
		{"browse_resource", map[string]any{"resourceId": "res-1"}, []string{"resourceId"}},
		{"browse_annotations", map[string]any{"resourceId": "res-1"}, []string{"resourceId"}},
		{"gather_annotation", map[string]any{"resourceId": "res-1", "annotationId": "ann-1"}, []string{"resourceId", "annotationId"}},
		{"mark_delete", map[string]any{"resourceId": "res-1", "annotationId": "ann-1"}, []string{"resourceId", "annotationId"}},
		{"mark_archive", map[string]any{"resourceId": "res-1"}, []string{"resourceId"}},
		{"bind_link", map[string]any{"resourceId": "res-1", "annotationId": "ann-1", "operations": operations}, []string{"resourceId", "annotationId"}},
		{"job_status", map[string]any{"jobId": "job-1"}, []string{"jobId"}},
		{"job_cancel", map[string]any{"jobId": "job-1"}, []string{"jobId"}},
		{"beckon_attention", map[string]any{"resourceId": "res-1"}, []string{"resourceId"}},
	} {
		for _, id := range c.ids {
			broken := clone(c.args)
			broken[id] = "not an id!"
			refusedNaming(t, c.tool+" with a broken "+id, callTool(t, cs, c.tool, broken), "`"+id+"`")
			missing := clone(c.args)
			delete(missing, id)
			refusedNaming(t, c.tool+" without "+id, callTool(t, cs, c.tool, missing), "`"+id+"`", "is required")
		}
	}
	// mark's resource is its target's source.
	refusedNaming(t, "mark_annotation with a broken source", callTool(t, cs, "mark_annotation", map[string]any{
		"motivation": "highlighting", "target": map[string]any{"source": "not an id!"},
	}), "`target.source`")
	if sent := fake.RequestLog(); len(sent) != 0 {
		t.Errorf("a refused id was sent: %d requests, the first on %s", len(sent), sent[0].Channel)
	}
}

// A beckon names its resource and may name no annotation: it then focuses
// the resource as a whole, and the focus sent names the resource and nothing
// else. An annotation it does name is held to the rule of an id.
func TestMCPABeckonAtAResourceAloneFocusesIt(t *testing.T) {
	cs, fake, _ := mcpFixture(t)
	result := callTool(t, cs, "beckon_attention", map[string]any{"resourceId": "res-1"})
	if result.IsError {
		t.Fatalf("a beckon at a resource alone was refused:\n%s", said(result))
	}
	var focuses []json.RawMessage
	for _, frame := range fake.Emitted() {
		if frame.Channel == bus.BeckonFocus.Channel() {
			focuses = append(focuses, frame.Payload)
		}
	}
	if len(focuses) != 1 {
		t.Fatalf("%d beckon:focus emits, want one", len(focuses))
	}
	var focus map[string]any
	if err := json.Unmarshal(focuses[0], &focus); err != nil {
		t.Fatal(err)
	}
	if len(focus) != 1 || focus["resourceId"] != "res-1" {
		t.Errorf("the focus names the resource and nothing else, got %v", focus)
	}

	refusedNaming(t, "beckon_attention with a broken annotationId", callTool(t, cs, "beckon_attention",
		map[string]any{"resourceId": "res-1", "annotationId": "not an id!"}), "`annotationId`")
}

func clone(args map[string]any) map[string]any {
	cloned := map[string]any{}
	for name, value := range args {
		cloned[name] = value
	}
	return cloned
}

func TestMCPAnArgumentTheSchemaDoesNotNameIsRefused(t *testing.T) {
	cs, fake, _ := mcpFixture(t)
	refusedNaming(t, "browse_resource with a colour", callTool(t, cs, "browse_resource", map[string]any{"resourceId": "res-1", "colour": "red"}), "`colour`", "is not an argument this takes")
	if sent := fake.RequestLog(); len(sent) != 0 {
		t.Errorf("a refused call sent %d requests", len(sent))
	}
}

// A resource's media type is the caller's: the spec requires it, so a
// resource yielded with none is refused, and never given text/plain and a
// .txt name.
func TestMCPAResourceWithNoMediaTypeIsRefused(t *testing.T) {
	cs, _, gateway := mcpFixture(t)
	refusedNaming(t, "yield_resource with no format", callTool(t, cs, "yield_resource", map[string]any{
		"name": "Notes", "file": "hello", "storageUri": "file://notes.md",
	}), "`format`")
	for _, s := range gateway.bearers() {
		if s.route == "/resources" {
			t.Errorf("a resource with no media type was uploaded")
		}
	}
}

func TestMCPSeveralFaultsAreRefusedTogether(t *testing.T) {
	cs, _, _ := mcpFixture(t)
	refusedNaming(t, "a gather with four faults", callTool(t, cs, "gather_annotation", map[string]any{
		"resourceId": "not an id!", "options": map[string]any{"contextWindow": 50}, "colour": "red",
	}), "`resourceId`", "`annotationId`", "`options.contextWindow`", "`colour`")
}
