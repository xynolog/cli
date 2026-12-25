package launcher

// control_census_test.go — the census gates of the control API: each
// hand-written statement of a shape the pinned Xynolog Control API schemas
// own, held to them so either side growing without the other fails.

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"

	"github.com/xynolog/sdk/go/api"
	"github.com/xynolog/sdk/go/control"
)

func readControlSpec(t *testing.T, name string, into any) {
	t.Helper()
	text, err := os.ReadFile(harness.ProtocolSpec(t, "control", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(text, into); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// cliOption: one row of protocol/specs/src/control/cli.json.
type cliOption struct {
	Name    string   `json:"name"`
	Fields  []string `json:"fields"`
	Method  string   `json:"method"`
	CliOnly string   `json:"cliOnly"`
	Notes   string   `json:"notes"`
}

type cliCommand struct {
	Parser      string               `json:"parser"`
	Method      string               `json:"method"`
	CliOnly     string               `json:"cliOnly"`
	Positionals []cliOption          `json:"positionals"`
	Flags       map[string]cliOption `json:"flags"`
}

func readCLITable(t *testing.T) map[string]cliCommand {
	var table struct {
		Commands map[string]cliCommand `json:"commands"`
	}
	readControlSpec(t, "cli.json", &table)
	return table.Commands
}

// packageFiles: the package's own source, parsed, its tests aside.
func packageFiles(t *testing.T) []*ast.File {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	fset := gotoken.NewFileSet()
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	return files
}

// parsedFlags: every flag a case of the function name's switches reads.
func parsedFlags(t *testing.T, files []*ast.File, name string) []string {
	t.Helper()
	var fn *ast.FuncDecl
	for _, f := range files {
		for _, d := range f.Decls {
			if decl, ok := d.(*ast.FuncDecl); ok && decl.Recv == nil && decl.Name.Name == name {
				fn = decl
			}
		}
	}
	if fn == nil {
		t.Fatalf("no function %s in the package: cli.json names it as a parser", name)
	}
	seen := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		clause, ok := n.(*ast.CaseClause)
		if !ok {
			return true
		}
		for _, expr := range clause.List {
			ast.Inspect(expr, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == gotoken.STRING {
					if v, err := strconv.Unquote(lit.Value); err == nil && strings.HasPrefix(v, "-") {
						seen[v] = true
					}
				}
				return true
			})
		}
		return true
	})
	var out []string
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// methodParams: each method's params schema, by name.
func methodParams(t *testing.T) map[string]string {
	var table struct {
		Methods []struct {
			Name   string `json:"name"`
			Params string `json:"params"`
		} `json:"methods"`
	}
	readControlSpec(t, "methods.json", &table)
	out := map[string]string{}
	for _, m := range table.Methods {
		out[m.Name] = controlSchemaFile(t, m.Params)
	}
	return out
}

// controlSchemaIDs: each $id a schema of the control directory states, and the
// file that states it. Its tables state none; an $id two files state is
// refused.
var controlSchemaIDs = sync.OnceValues(func() (map[string]string, error) {
	specs, err := harness.ProtocolSpecs()
	if err != nil {
		return nil, err
	}
	names, err := filepath.Glob(filepath.Join(specs, "control", "*.json"))
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	for _, name := range names {
		text, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		var schema struct {
			ID string `json:"$id"`
		}
		if err := json.Unmarshal(text, &schema); err != nil {
			return nil, fmt.Errorf("%s: %v", name, err)
		}
		if schema.ID == "" {
			continue
		}
		if other, twice := files[schema.ID]; twice {
			return nil, fmt.Errorf("%s and %s both state the $id %s", other, filepath.Base(name), schema.ID)
		}
		files[schema.ID] = filepath.Base(name)
	}
	return files, nil
})

// controlSchemaFile: the file of the control directory whose schema states id.
func controlSchemaFile(t *testing.T, id string) string {
	t.Helper()
	files, err := controlSchemaIDs()
	if err != nil {
		t.Fatal(err)
	}
	file, ok := files[id]
	if !ok {
		t.Fatalf("no schema of the control directory states the $id %s", id)
	}
	return file
}

// schemaProperty: the schema of the member path names in the schema file
// names, following each $ref to a file of its own. ok=false: no such member.
func schemaProperty(t *testing.T, file string, path []string) (map[string]any, bool) {
	t.Helper()
	schema := schemaAt(t, file)
	for _, step := range path {
		properties, _ := schema["properties"].(map[string]any)
		next, ok := properties[step].(map[string]any)
		if !ok {
			return nil, false
		}
		schema = referenced(t, next)
	}
	return schema, true
}

// schemaAt: the schema of a file of protocol/specs/src/control, its own $ref
// followed.
func schemaAt(t *testing.T, file string) map[string]any {
	t.Helper()
	var schema map[string]any
	readControlSpec(t, file, &schema)
	return referenced(t, schema)
}

// referenced: schema, or, when it is a $ref to the $id of another schema of
// the control directory, that schema.
func referenced(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()
	ref, isRef := schema["$ref"].(string)
	if !isRef || strings.Contains(ref, "#") {
		return schema
	}
	files, err := controlSchemaIDs()
	if err != nil {
		t.Fatal(err)
	}
	file, inControl := files[ref]
	if !inControl {
		return schema
	}
	return schemaAt(t, file)
}

// splitField: a cli.json field, <method>.<path>, as its method — one of
// params', whose names are of two parts or three — and path; "" when it is of
// none of them.
func splitField(params map[string]string, field string) (string, []string) {
	parts := strings.Split(field, ".")
	for n := range parts {
		if method := strings.Join(parts[:n], "."); params[method] != "" {
			return method, parts[n:]
		}
	}
	return "", nil
}

// Each command's options, as its parser's switches read them, are cli.json's,
// both ways; each states what it is in the API, once; each field it names is
// a member of its method's params; each method it names is a method.
func TestControlCLICensus(t *testing.T) {
	files := packageFiles(t)
	params := methodParams(t)
	for name, cmd := range readCLITable(t) {
		t.Run(name, func(t *testing.T) {
			if (cmd.Method == "") == (cmd.CliOnly == "") {
				t.Errorf("states a method or why it has none (cliOnly), and not both")
			}
			if _, ok := params[cmd.Method]; cmd.Method != "" && !ok {
				t.Errorf("names the method %s, which methods.json has none of", cmd.Method)
			}
			var stated []string
			for flag := range cmd.Flags {
				stated = append(stated, flag)
			}
			sort.Strings(stated)
			if parsed := parsedFlags(t, files, cmd.Parser); !slices.Equal(parsed, stated) {
				t.Errorf("%s reads %v; cli.json states %v", cmd.Parser, parsed, stated)
			}
			options := slices.Clone(cmd.Positionals)
			for flag, o := range cmd.Flags {
				o.Name = flag
				options = append(options, o)
			}
			for _, o := range options {
				kinds := 0
				for _, set := range []bool{len(o.Fields) > 0, o.Method != "", o.CliOnly != ""} {
					if set {
						kinds++
					}
				}
				if kinds != 1 {
					t.Errorf("%s states %d of fields, method and cliOnly; each option states one", o.Name, kinds)
				}
				if _, ok := params[o.Method]; o.Method != "" && !ok {
					t.Errorf("%s selects %s, which methods.json has none of", o.Name, o.Method)
				}
				for _, field := range o.Fields {
					method, path := splitField(params, field)
					file, ok := params[method]
					if !ok {
						t.Errorf("%s maps %s, which is of no method of methods.json", o.Name, field)
						continue
					}
					if _, ok := schemaProperty(t, file, path); !ok {
						t.Errorf("%s maps %s, which %s has no member at", o.Name, field, file)
					}
				}
			}
		})
	}
}

// sampleParams: params of method with the one member field names set, for
// each value that member can take as far as the argv census asks: both of a
// flag's, the first of an enumeration, a placeholder for any other string. A
// target is set whole, as each kind of it is.
func sampleParams(t *testing.T, file string, path []string) []map[string]any {
	t.Helper()
	base := func() map[string]any { return map[string]any{"apiVersion": api.ApiVersionControlXynologOrgV1alpha1} }
	if path[0] == "target" {
		p := base()
		switch path[1] {
		case "root":
			p["target"] = map[string]any{"kind": "local", "root": "sample-root"}
		default:
			p["target"] = map[string]any{"kind": "codespace", "repo": "owner/name"}
		}
		return []map[string]any{p}
	}
	schema, ok := schemaProperty(t, file, path)
	if !ok {
		t.Fatalf("%s has no member %v", file, path)
	}
	var values []any
	switch {
	case schema["type"] == "boolean":
		values = []any{true, false}
	case schema["enum"] != nil:
		values = []any{schema["enum"].([]any)[0]}
	default:
		values = []any{"sample"}
	}
	var out []map[string]any
	for _, v := range values {
		p := base()
		p[path[0]] = v
		out = append(out, p)
	}
	return out
}

// The command line a control request is turned into names each option whose
// field the request sets: every field cli.json maps to a flag of start or stop
// reaches that flag through startArgs or stopArgs, and a request that sets none
// is the bare command.
func TestControlArgvCensus(t *testing.T) {
	commands := readCLITable(t)
	params := methodParams(t)
	builders := map[string]func(text []byte) []string{
		"stack.start": func(text []byte) []string {
			var p api.StackStartParams
			if err := json.Unmarshal(text, &p); err != nil {
				t.Fatal(err)
			}
			return startArgs(p)
		},
		"stack.stop": func(text []byte) []string {
			var p api.StackStopParams
			if err := json.Unmarshal(text, &p); err != nil {
				t.Fatal(err)
			}
			return stopArgs(p)
		},
	}
	for _, name := range []string{"start", "stop"} {
		cmd := commands[name]
		build := builders[cmd.Method]
		bare, _ := json.Marshal(map[string]any{"apiVersion": api.ApiVersionControlXynologOrgV1alpha1})
		if args := build(bare); len(args) != 0 {
			t.Errorf("%s of no options is %v, want the bare command", cmd.Method, args)
		}
		for flag, o := range cmd.Flags {
			for _, field := range o.Fields {
				method, path := splitField(params, field)
				reached := false
				for _, sample := range sampleParams(t, params[method], path) {
					text, _ := json.Marshal(sample)
					reached = reached || slices.Contains(build(text), flag)
				}
				if !reached {
					t.Errorf("%s maps %s to %s, and no request setting it is given %s", name, flag, field, flag)
				}
			}
		}
	}
}

// schemaEnum: the enumeration of the schema file names.
func schemaEnum(t *testing.T, file string, path ...string) []string {
	t.Helper()
	schema, ok := schemaProperty(t, file, path)
	if !ok {
		t.Fatalf("%s has no member %v", file, path)
	}
	var out []string
	for _, v := range schema["enum"].([]any) {
		out = append(out, v.(string))
	}
	return out
}

// The runtimes Runtime.json admits are the ones the launcher drives, in its
// order.
func TestControlRuntimesAreTheLaunchers(t *testing.T) {
	if got := schemaEnum(t, "Runtime.json"); !slices.Equal(got, runtimeOrder) {
		t.Errorf("Runtime.json admits %v; the launcher drives %v", got, runtimeOrder)
	}
}

// Each thing a setting can apply to, as Setting.json names it, is what some
// setting of the settings table applies to.
func TestControlSettingsApplyAsTheTableSays(t *testing.T) {
	applied := map[api.SettingAppliesTo]bool{}
	for _, s := range settingsTable {
		applied[s.appliesTo] = true
	}
	for _, appliesTo := range schemaEnum(t, "Setting.json", "appliesTo") {
		if !applied[api.SettingAppliesTo(appliesTo)] {
			t.Errorf("Setting.json names %q, and no setting of the settings table applies to it", appliesTo)
		}
	}
}

// The kinds a UI says its lines as are Progress.json's, both ways: UI.say's
// (its writer, then its kind), UI.said's and a request's progress (the kind
// first).
func TestControlProgressKindsAreTheUIs(t *testing.T) {
	said := map[string]bool{}
	for _, f := range packageFiles(t) {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			at := -1
			switch sel.Sel.Name {
			case "say":
				if len(call.Args) == 4 {
					if _, writer := call.Args[0].(*ast.SelectorExpr); writer {
						at = 1
					}
				}
			case "said", "progress":
				at = 0
			}
			if at < 0 || len(call.Args) <= at {
				return true
			}
			if lit, ok := call.Args[at].(*ast.BasicLit); ok && lit.Kind == gotoken.STRING {
				kind, _ := strconv.Unquote(lit.Value)
				said[kind] = true
			}
			return true
		})
	}
	var got []string
	for kind := range said {
		got = append(got, kind)
	}
	sort.Strings(got)
	want := schemaEnum(t, "Progress.json", "kind")
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("the UI says its lines as %v; Progress.json's kinds are %v", got, want)
	}
}

// Every code of errors/codes.json's control group is one the launcher fails with:
// the launcher names as many of api's ControlErrorCode constants as the group
// has codes. The compiler holds each name to a constant, and api writes one
// per code.
func TestEveryControlCodeIsUsed(t *testing.T) {
	named := map[string]bool{}
	for _, f := range packageFiles(t) {
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "api" &&
					strings.HasPrefix(sel.Sel.Name, "ControlErrorCode") && sel.Sel.Name != "ControlErrorCode" {
					named[sel.Sel.Name] = true
				}
			}
			return true
		})
	}
	text, err := os.ReadFile(harness.ProtocolSpec(t, "errors", "codes.json"))
	if err != nil {
		t.Fatal(err)
	}
	var codes api.ErrorsCodes
	if err := json.Unmarshal(text, &codes); err != nil {
		t.Fatal(err)
	}
	if len(named) != len(codes.Control.Codes) {
		t.Errorf("the launcher fails with %d of the control group's %d codes: %v", len(named), len(codes.Control.Codes), slices.Sorted(maps.Keys(named)))
	}
}

// Each method of methods.json has a handler, and each handler a method.
func TestEveryControlMethodHasAHandler(t *testing.T) {
	var methods, handled []string
	for _, m := range control.Methods {
		methods = append(methods, m.Name)
	}
	for name := range controlHandlers {
		handled = append(handled, name)
	}
	sort.Strings(methods)
	sort.Strings(handled)
	if !slices.Equal(methods, handled) {
		t.Errorf("methods.json's methods are %v; the handlers are %v", methods, handled)
	}
}

// isControlTable: whether name is one of control/'s tables, which Protocol's
// layout names in kebab case (specs/README.md, "Layout").
func isControlTable(name string) bool {
	return name[0] >= 'a' && name[0] <= 'z'
}

// isControlTableSchema: whether name is the schema of one of the tables among
// files, which the layout names Control and the table's name in Pascal case.
func isControlTableSchema(name string, files []string) bool {
	for _, file := range files {
		if table := filepath.Base(file); isControlTable(table) && name == "Control"+pascal(strings.TrimSuffix(table, ".json"))+".json" {
			return true
		}
	}
	return false
}

// pascal: a kebab-case name in Pascal case.
func pascal(kebab string) string {
	var b strings.Builder
	for _, part := range strings.Split(kebab, "-") {
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return b.String()
}

// applyingKeywords: the JSON Schema keywords that never refuse a value
// themselves: they identify or annotate a schema, or apply one whose own
// keywords refuse. discriminator is OpenAPI's annotation naming the oneOf
// member a value states, which the validator does not read; the oneOf refuses.
var applyingKeywords = []string{"$comment", "$id", "$ref", "$schema", "description", "discriminator", "items", "properties", "title"}

// schemaKeywords: the keywords schema uses, its subschemas' included.
func schemaKeywords(schema map[string]any, into map[string]bool) {
	for keyword, value := range schema {
		into[keyword] = true
		switch keyword {
		case "properties":
			for _, member := range value.(map[string]any) {
				schemaKeywords(member.(map[string]any), into)
			}
		case "items", "not", "additionalProperties":
			if sub, ok := value.(map[string]any); ok {
				schemaKeywords(sub, into)
			}
		case "oneOf":
			for _, form := range value.([]any) {
				schemaKeywords(form.(map[string]any), into)
			}
		}
	}
}

// faultKindsOfSchemaFaults: the types schemaFaults's type switch names, each
// as the keyword it is the fault of: kind.X's is x's name, and a fault type of
// the launcher's own states its keyword in its KeywordPath.
func faultKindsOfSchemaFaults(t *testing.T) []string {
	f, err := parser.ParseFile(gotoken.NewFileSet(), "control_validate.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var keywords []string
	ast.Inspect(f, func(n ast.Node) bool {
		decl, ok := n.(*ast.FuncDecl)
		if !ok || decl.Name.Name != "schemaFaults" {
			return true
		}
		ast.Inspect(decl.Body, func(n ast.Node) bool {
			clause, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			for _, expr := range clause.List {
				star, ok := expr.(*ast.StarExpr)
				if !ok {
					t.Fatalf("schemaFaults has a case that is no pointer type: %T", expr)
				}
				switch typ := star.X.(type) {
				case *ast.SelectorExpr:
					keywords = append(keywords, strings.ToLower(typ.Sel.Name[:1])+typ.Sel.Name[1:])
				case *ast.Ident:
					keywords = append(keywords, keywordPathOf(t, f, typ.Name))
				default:
					t.Fatalf("schemaFaults has a case of %T", typ)
				}
			}
			return true
		})
		return false
	})
	sort.Strings(keywords)
	return keywords
}

// keywordPathOf: the keyword the launcher's fault type typ states, as the one
// string its KeywordPath method returns.
func keywordPathOf(t *testing.T, f *ast.File, typ string) string {
	t.Helper()
	for _, decl := range f.Decls {
		method, ok := decl.(*ast.FuncDecl)
		if !ok || method.Name.Name != "KeywordPath" || method.Recv == nil {
			continue
		}
		receiver, ok := method.Recv.List[0].Type.(*ast.StarExpr)
		if !ok || receiver.X.(*ast.Ident).Name != typ {
			continue
		}
		returned := method.Body.List[0].(*ast.ReturnStmt).Results[0].(*ast.CompositeLit)
		if len(returned.Elts) != 1 {
			t.Fatalf("%s's KeywordPath names %d keywords, not one", typ, len(returned.Elts))
		}
		keyword, err := strconv.Unquote(returned.Elts[0].(*ast.BasicLit).Value)
		if err != nil {
			t.Fatal(err)
		}
		return keyword
	}
	t.Fatalf("%s, a case of schemaFaults, has no KeywordPath method", typ)
	return ""
}

// The keywords that can refuse a value in the control schemas are exactly the
// ones the launcher's schemaFaults says a fault for: a schema that grows a
// keyword fails here, not as a fault nobody locates.
func TestControlFaultKeywordsAreTheSchemas(t *testing.T) {
	names, err := filepath.Glob(harness.ProtocolSpec(t, "control", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	for _, name := range names {
		// The directory's tables, and the schema Protocol states each by.
		if base := filepath.Base(name); isControlTable(base) || isControlTableSchema(base, names) {
			continue
		}
		var schema map[string]any
		readControlSpec(t, filepath.Base(name), &schema)
		schemaKeywords(schema, used)
	}
	var refusing []string
	for keyword := range used {
		if !slices.Contains(applyingKeywords, keyword) {
			refusing = append(refusing, keyword)
		}
	}
	sort.Strings(refusing)
	if launcher := faultKindsOfSchemaFaults(t); !slices.Equal(launcher, refusing) {
		t.Errorf("the control schemas refuse by %v; the launcher's schemaFaults says faults of %v", refusing, launcher)
	}
}

// TestEveryHandlerSendsWhatItsRowLists holds each handler to its method's
// sends both ways. A notification other than progress is sent where its
// handler calls notify with its name, so the names a handler's body notifies
// are its row's. Progress is said through the request's UI, which says
// nothing for a method whose row lists none (controlRequest.ui), so a row that
// lists progress has a handler that takes its UI.
func TestEveryHandlerSendsWhatItsRowLists(t *testing.T) {
	const progress = "notifications/progress"
	fset := gotoken.NewFileSet()
	funcs := map[string]*ast.FuncDecl{}
	handlerOf := map[string]string{}
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range sources {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					funcs[d.Name.Name] = d
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "controlHandlers" {
						continue
					}
					for _, elt := range vs.Values[0].(*ast.CompositeLit).Elts {
						kv := elt.(*ast.KeyValueExpr)
						method, err := strconv.Unquote(kv.Key.(*ast.BasicLit).Value)
						if err != nil {
							t.Fatal(err)
						}
						handlerOf[method] = kv.Value.(*ast.Ident).Name
					}
				}
			}
		}
	}
	if len(handlerOf) != len(controlHandlers) {
		t.Fatalf("read %d handlers from controlHandlers' literal; it holds %d", len(handlerOf), len(controlHandlers))
	}
	for _, m := range control.Methods {
		fn := funcs[handlerOf[m.Name]]
		if fn == nil {
			t.Errorf("%s: no function %q handles it", m.Name, handlerOf[m.Name])
			continue
		}
		var notified []string
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "notify" && len(call.Args) > 1 {
				if lit, ok := call.Args[1].(*ast.BasicLit); ok {
					name, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					notified = append(notified, name)
				}
			}
			return true
		})
		listed := slices.DeleteFunc(slices.Clone(m.Sends), func(s string) bool { return s == progress })
		sort.Strings(listed)
		sort.Strings(notified)
		if notified = slices.Compact(notified); !slices.Equal(notified, listed) {
			t.Errorf("%s: %s notifies %v; its row lists %v besides progress", m.Name, fn.Name.Name, notified, listed)
		}
		takesUI := fn.Type.Params.List[len(fn.Type.Params.List)-1].Names[0].Name != "_"
		if slices.Contains(m.Sends, progress) && !takesUI {
			t.Errorf("%s: its row lists progress, and %s takes no UI to say it through", m.Name, fn.Name.Name)
		}
	}
}

// TestARequestSendsOnlyWhatItsRowLists: a request's UI says each line as
// progress when its method's row lists progress, and nothing over the stream
// when it lists none; a notification its row does not list is not sent, and
// the diagnostic stream says so.
func TestARequestSendsOnlyWhatItsRowLists(t *testing.T) {
	var id api.RequestId
	if err := json.Unmarshal([]byte("1"), &id); err != nil {
		t.Fatal(err)
	}
	for _, m := range control.Methods {
		s, protocol := codecServer(t)
		req := &controlRequest{id: id, method: m, server: s}
		req.ui().Log("a line")
		sent := len(protocol.lines())
		if want := slices.Contains(m.Sends, "notifications/progress"); (sent == 1) != want || sent > 1 {
			t.Errorf("%s: its UI sent %d lines for one; its row lists progress: %v", m.Name, sent, want)
		}
	}
	s, protocol := codecServer(t)
	about := &controlRequest{id: id, method: control.LauncherAbout.MethodRow, server: s}
	s.notify(about, "notifications/userAction", api.UserAction{RequestId: id, VerificationUri: "https://issuer.example/device", UserCode: "ABCD-EFGH", ExpiresInSeconds: 600})
	if lines := protocol.lines(); len(lines) != 0 {
		t.Errorf("launcher.about sent %v, which its row lists none of", lines)
	}
	if diag := s.diag.(*lockedBuffer).lines(); len(diag) != 1 || !strings.Contains(diag[0], "notifications/userAction") {
		t.Errorf("the diagnostic stream says %q; want one line naming notifications/userAction", diag)
	}
}
