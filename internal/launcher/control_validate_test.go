package launcher

import (
	"slices"
	"testing"

	"github.com/xynolog/sdk/go/api"
	"github.com/xynolog/sdk/go/control"
)

// A control error's code is held to the vocabulary its schema's
// x-xynolog-codes names: each code of control passes, and a code of another
// vocabulary is refused where it stands.
func TestControlErrorCodesAreOfTheVocabularyTheirSchemaNames(t *testing.T) {
	schemas, err := compileControlSchemas()
	if err != nil {
		t.Fatalf("the control schemas do not compile: %v", err)
	}
	for _, code := range api.CodeVocabularies["control"] {
		if fault := schemas.check(control.ErrorDataSchema, []byte(`{"code":"`+code+`","retryable":false}`)); fault != nil {
			t.Errorf("%s, a code of control, is refused: %s", code, fault.message)
		}
	}
	foreign := api.CodeVocabularies["busRequest"][0]
	if slices.Contains(api.CodeVocabularies["control"], foreign) {
		t.Fatalf("%s is a code of control as well as of busRequest", foreign)
	}
	fault := schemas.check(control.ErrorDataSchema, []byte(`{"code":"`+foreign+`","retryable":false}`))
	if fault == nil {
		t.Fatalf("%s, a code of busRequest, is taken as a control error's code", foreign)
	}
	want := []api.FieldFault{{Field: "/code", Message: "is no code of control"}}
	if !slices.Equal(fault.fields, want) {
		t.Errorf("the fault is %v, not %v", fault.fields, want)
	}
}
