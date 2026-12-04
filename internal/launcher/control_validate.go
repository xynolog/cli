package launcher

// control_validate.go — every control message, held to its schema: a request's
// params before anything is done with them, and each result, error and
// notification before it is sent. The schemas are protocol/specs/src/control's
// own text, as the Go SDK's schematexts carries it.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"github.com/xynolog/sdk/go/api"
	"github.com/xynolog/sdk/go/control"
	"github.com/xynolog/sdk/go/schematexts"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// controlSchemas: each schema a message is checked against, compiled once.
type controlSchemas struct {
	mu       sync.Mutex
	compiler *jsonschema.Compiler
	compiled map[string]*jsonschema.Schema
}

func compileControlSchemas() (*controlSchemas, error) {
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.AssertVocabs()
	compiler.RegisterVocabulary(codesVocabulary)
	for id, text := range schematexts.ControlSchemas {
		document, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
		if err != nil {
			return nil, fmt.Errorf("%s: %v", id, err)
		}
		if err := compiler.AddResource(id, document); err != nil {
			return nil, err
		}
	}
	s := &controlSchemas{compiler: compiler, compiled: map[string]*jsonschema.Schema{}}
	ids := []string{control.ErrorDataSchema}
	for _, m := range control.Methods {
		ids = append(ids, m.ParamsSchema, m.ResultSchema)
	}
	for _, n := range control.Notifications {
		ids = append(ids, n.ParamsSchema)
	}
	for _, id := range ids {
		if _, err := s.schema(id); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// codesVocabulary: Protocol's x-xynolog-codes, which names the vocabularies of
// errors/codes.json a schema's text is a code of. Its URL is only the name the
// compiler keeps it by: no metaschema names it.
var codesVocabulary = &jsonschema.Vocabulary{
	URL: "x-xynolog-codes",
	Compile: func(_ *jsonschema.CompilerContext, schema map[string]any) (jsonschema.SchemaExt, error) {
		value, ok := schema["x-xynolog-codes"]
		if !ok {
			return nil, nil
		}
		names, ok := value.([]any)
		if !ok {
			return nil, fmt.Errorf("x-xynolog-codes is %v, not a list of vocabularies", value)
		}
		held := &codeOf{}
		for _, name := range names {
			vocabulary, isName := name.(string)
			codes, known := api.CodeVocabularies[vocabulary]
			if !isName || !known {
				return nil, fmt.Errorf("x-xynolog-codes names %v, which is no vocabulary of errors/codes.json", name)
			}
			held.vocabularies = append(held.vocabularies, vocabulary)
			held.codes = append(held.codes, codes...)
		}
		return held, nil
	},
}

// codeOf: a text held to be a code of vocabularies.
type codeOf struct{ vocabularies, codes []string }

func (c *codeOf) Validate(ctx *jsonschema.ValidatorContext, v any) {
	if code, ok := v.(string); ok && !slices.Contains(c.codes, code) {
		ctx.AddError(&notACode{vocabularies: c.vocabularies})
	}
}

// notACode: the fault of a text that is no code of the vocabularies its
// schema's x-xynolog-codes names.
type notACode struct{ vocabularies []string }

func (*notACode) KeywordPath() []string { return []string{"x-xynolog-codes"} }

func (k *notACode) LocalizedString(p *message.Printer) string {
	return p.Sprintf("is no code of %s", strings.Join(k.vocabularies, " or "))
}

func (s *controlSchemas) schema(id string) (*jsonschema.Schema, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if compiled, ok := s.compiled[id]; ok {
		return compiled, nil
	}
	compiled, err := s.compiler.Compile(id)
	if err != nil {
		return nil, err
	}
	s.compiled[id] = compiled
	return compiled, nil
}

// checkParams: a request's params refused, or nil: not an object, written to a
// version this launcher does not speak, or not what the method's schema
// admits.
func (s *controlSchemas) checkParams(method control.MethodRow, params json.RawMessage) *controlFailure {
	invalid := func(message string, fields []api.FieldFault) *controlFailure {
		return &controlFailure{code: api.ControlErrorCodeInvalidParams, message: message, fields: fields, rpcCode: api.ControlRpcCodeInvalidParams}
	}
	trimmed := bytes.TrimSpace(params)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return invalid(method.Name+"'s params are an object", []api.FieldFault{{Field: "", Message: "is not an object"}})
	}
	var stated struct {
		APIVersion *json.RawMessage `json:"apiVersion"`
	}
	if err := json.Unmarshal(trimmed, &stated); err != nil {
		return invalid(method.Name+"'s params are not JSON: "+err.Error(), nil)
	}
	if stated.APIVersion != nil {
		var version string
		if json.Unmarshal(*stated.APIVersion, &version) == nil && version != string(api.ApiVersionControlXynologOrgV1alpha1) {
			return &controlFailure{code: api.ControlErrorCodeUnsupportedApiVersion, rpcCode: api.ControlRpcCodeInvalidParams,
				message:   fmt.Sprintf("this launcher speaks %s, not %s", api.ApiVersionControlXynologOrgV1alpha1, version),
				supported: []string{string(api.ApiVersionControlXynologOrgV1alpha1)}}
		}
	}
	if fault := s.check(method.ParamsSchema, trimmed); fault != nil {
		return invalid(method.Name+"'s params: "+fault.message, fault.fields)
	}
	return nil
}

// check holds text to the schema id names: nil when it holds, else each fault.
func (s *controlSchemas) check(id string, text []byte) *controlFailure {
	schema, err := s.schema(id)
	if err != nil {
		return &controlFailure{message: err.Error()}
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(text))
	if err != nil {
		return &controlFailure{message: "not JSON: " + err.Error()}
	}
	invalid := schema.Validate(instance)
	if invalid == nil {
		return nil
	}
	var refused *jsonschema.ValidationError
	if !errors.As(invalid, &refused) {
		return &controlFailure{message: invalid.Error()}
	}
	fields := schemaFaults(refused)
	said := make([]string, len(fields))
	for i, f := range fields {
		at := f.Field
		if at == "" {
			at = "(the whole)"
		}
		said[i] = at + " " + f.Message
	}
	return &controlFailure{message: strings.Join(said, "; "), fields: fields}
}

var controlEnglish = message.NewPrinter(language.English)

// schemaFaults: each place a validation error tree refuses, as a JSON pointer
// and what is wrong there. Under a `oneOf` it names the choice, not each
// branch's misses.
func schemaFaults(root *jsonschema.ValidationError) []api.FieldFault {
	var faults []api.FieldFault
	add := func(location []string, said string) {
		faults = append(faults, api.FieldFault{Field: jsonPointer(location), Message: said})
	}
	var walk func(*jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		location := e.InstanceLocation
		switch k := e.ErrorKind.(type) {
		case *kind.AdditionalProperties:
			for _, name := range k.Properties {
				add(append(append([]string{}, location...), name), "is not a member this takes")
			}
		case *kind.Required:
			for _, name := range k.Missing {
				add(append(append([]string{}, location...), name), "is required, and is missing")
			}
		case *kind.Type:
			add(location, fmt.Sprintf("wants %s, and is %s", strings.Join(k.Want, " or "), k.Got))
		case *kind.OneOf:
			if k.Subschemas == nil {
				add(location, "is none of the forms it can take")
			} else {
				add(location, "is more than one of the forms it can take, and must be exactly one")
			}
			return
		case *kind.Const, *kind.Enum, *kind.Pattern, *kind.Minimum, *kind.Maximum, *kind.MinLength, *kind.Not, *notACode:
			add(location, e.ErrorKind.LocalizedString(controlEnglish))
		}
		for _, cause := range e.Causes {
			walk(cause)
		}
	}
	walk(root)
	if len(faults) == 0 {
		faults = []api.FieldFault{{Field: "", Message: root.Error()}}
	}
	return faults
}

// jsonPointer: RFC 6901's pointer to location.
func jsonPointer(location []string) string {
	var b strings.Builder
	for _, step := range location {
		b.WriteString("/")
		b.WriteString(strings.ReplaceAll(strings.ReplaceAll(step, "~", "~0"), "/", "~1"))
	}
	return b.String()
}
