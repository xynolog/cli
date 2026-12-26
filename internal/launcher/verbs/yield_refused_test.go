package verbs

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
)

// An upload the gateway refuses is told in the gateway's words, whatever the
// status: which place is taken, or what is wrong with the request.
func TestARefusedUploadSaysWhatTheGatewaySaid(t *testing.T) {
	for _, refused := range []refusedUpload{
		{status: http.StatusBadRequest, why: "storageUri: a hidden place"},
		{status: http.StatusConflict, why: "Another file is at this storage URI: file://notes.md"},
		{status: http.StatusInternalServerError, why: "The archivist did not answer"},
	} {
		t.Run(http.StatusText(refused.status), func(t *testing.T) {
			gateway := newGatewayStub(t, func(string) bool { return true })
			gateway.refusesUploads = refused
			file := filepath.Join(uploadingFrom(t, gateway), "notes.md")
			if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
				t.Fatal(err)
			}
			out, errOut := harness.CaptureOutput(t, func() {
				if code := Yield([]string{"--upload", file}); code == 0 {
					t.Error("a refused upload exits 0")
				}
			})
			harness.MustContainAll(t, "the refusal", errOut, "Upload of "+file+" failed: ", refused.why)
			if strings.Contains(out+errOut, "Is the stack up?") {
				t.Errorf("a gateway that answered is taken for one that did not:\n%s%s", out, errOut)
			}
		})
	}
}

// A gateway that is not there refused nothing: the user is told it could not
// be reached, and what to look at.
func TestAnUploadToAGatewayThatIsGoneSaysSo(t *testing.T) {
	gateway := newGatewayStub(t, func(string) bool { return true })
	gateway.refusesUploads = refusedUpload{hangsUp: true}
	file := filepath.Join(uploadingFrom(t, gateway), "notes.md")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, errOut := harness.CaptureOutput(t, func() {
		if code := Yield([]string{"--upload", file}); code == 0 {
			t.Error("an upload nobody answered exits 0")
		}
	})
	harness.MustContainAll(t, "the failure", errOut, "Gateway unreachable", "Is the stack up?  xynolog status")
}
