package launcher

// The state home's documents, where one cannot be kept or does not hold, asked
// of the worker's: the failure is the command's, no document is left half
// written, and one a person wrote is never replaced.

import (
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
	"github.com/xynolog/cli/internal/launcher/stack"
)

// With no home there is no state home, and nowhere to keep a document: refused,
// never one kept somewhere else.
func TestWithNoStateHomeAStateHomeDocumentIsRefused(t *testing.T) {
	harness.Home(t)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if _, err := loadWorkerPoolDocument(false); err == nil {
		t.Fatal("a document was found or kept with no state home")
	}
}

// A document that does not hold is refused, live or in a dry run, with its
// file and the line of the place it does not, and is left as it is.
func TestAStateHomeDocumentThatDoesNotHoldIsRefusedByLine(t *testing.T) {
	harness.Home(t)
	path := brokenWorkerPoolDocument(t)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, preview := range []bool{false, true} {
		_, err := loadWorkerPoolDocument(preview)
		var refused *stack.Refused
		if !errors.As(err, &refused) || refused.File != path || len(refused.Refusals) != 1 || refused.Refusals[0].Line != 10 {
			t.Errorf("preview %v: a memory in no unit a container takes was answered %v, want a refusal of %s on line 10", preview, err, path)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Errorf("a refused document was replaced:\n%s", after)
	}
}

// A document whose temporary file cannot be written is refused, and none is
// kept.
func TestAStateHomeDocumentThatCannotBeWrittenIsRefused(t *testing.T) {
	harness.Home(t)
	path := workerPoolDocumentPath()
	if err := os.MkdirAll(path+".tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := loadWorkerPoolDocument(false); err == nil {
		t.Fatal("a document that could not be written was answered as written")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a document that could not be written is kept at %s (%v)", path, err)
	}
}
