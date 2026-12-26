package verbs

// instrument.go — what a write was made with, which the record keeps beside
// who made it. Who is the sign-in's, and the gateway says it. What is the
// caller's to say: whoever runs a verb names each thing they used
// (--instrument), and an AI application names itself to `xynolog mcp`. Where
// neither says, the write was made with xynolog, and says so.

import (
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	launcher "github.com/xynolog/cli/internal/launcher"

	"github.com/xynolog/sdk/go/api"
)

// instrumentNote is what each verb that writes says of --instrument, below
// its options.
const instrumentNote = `The record keeps what a write was made with, beside who made it. Name each
thing you used with an --instrument of its own. If you are an AI agent, give
your model, by the identifier its provider gives it (e.g. gemma2:27b).`

// instrumentNamed adds the thing value names to named, and refuses a value
// that names nothing.
func instrumentNamed(u *launcher.UI, value string, named *[]string) bool {
	name := strings.TrimSpace(value)
	if name == "" {
		u.Fail("--instrument needs a name.")
		return false
	}
	*named = append(*named, name)
	return true
}

// instrumentDelegated refuses an --instrument given with --delegate.
func instrumentDelegated(u *launcher.UI) int {
	u.Fail("--instrument says what you made something with; with --delegate the worker does the work, and says what it used.")
	return 1
}

// madeWith is the instrument of a verb's write: each thing its caller named,
// in the order given, or xynolog where the caller named none.
func madeWith(named []string) *[]api.Instrument {
	if len(named) == 0 {
		return itself("xynolog")
	}
	used := make([]api.Instrument, len(named))
	for i, name := range named {
		used[i].Name = name
	}
	return &used
}

// calledBy is the instrument of a tool's write: the application that called
// the tool, as it named itself to MCP, or `xynolog mcp` for one that gave no
// name.
func calledBy(application *mcp.Implementation) *[]api.Instrument {
	if application == nil || strings.TrimSpace(application.Name) == "" {
		return itself("xynolog mcp")
	}
	used := api.Instrument{Name: application.Name}
	if application.Version != "" {
		used.Version = &application.Version
	}
	return &[]api.Instrument{used}
}

// itself is this program as an instrument, called name.
func itself(name string) *[]api.Instrument {
	version := launcher.BuildVersion
	return &[]api.Instrument{{Name: name, Version: &version}}
}
