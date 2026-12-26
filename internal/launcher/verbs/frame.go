package verbs

// frame.go — `xynolog frame`: writes to the KB's SCHEMA layer. Where every
// other verb acts on content (resources, annotations, references, attention),
// Frame acts on what kinds of things exist. See protocol/contract/flows/FRAME.md.
//
// Reads deliberately live on Browse — `xynolog browse --entity-types` is the
// live read of the vocabulary this verb writes to. The asymmetry is the
// protocol's, not this file's.

import (
	"fmt"
	"os"
	"slices"
	"strings"

	launcher "github.com/xynolog/cli/internal/launcher"
)

const frameUsage = `Usage: xynolog frame --entity-type <name> [--entity-type <name> ...]

Grow the knowledge base's schema vocabulary — the entity types every other
flow is expressed in (Person, Organization, Concept, ...). Read the current
vocabulary back with:  xynolog browse --entity-types

The vocabulary is grow-only, and adding a type it has changes nothing, so
re-running this is always safe: it says which types were new, and which were
there.

Options:
  --entity-type <name>  Add this entity type (repeatable)
  --instrument <name>   What you do this with (repeatable; default: xynolog)
  --repo <owner/name>   Target a codespace stack
  --root <path>         Target the stack of the knowledge base at path
  --runtime <rt>        Target a stack here
  --help                Show this help

` + instrumentNote + `

Requires a session:  xynolog login
`

func Frame(args []string) int {
	u := launcher.NewUI(false)
	var entityTypes, instruments []string
	var repo string
	wantLocal := false
	rootFlag := ""

	for i := 0; i < len(args); i++ {
		a := args[i]
		val := func() (string, bool) {
			if i+1 >= len(args) {
				u.Fail("Missing value for %s", a)
				return "", false
			}
			i++
			return args[i], true
		}
		switch a {
		case "--entity-type":
			v, ok := val()
			if !ok {
				return 1
			}
			v = strings.TrimSpace(v)
			if v == "" {
				u.Fail("--entity-type needs a name.")
				return 1
			}
			entityTypes = append(entityTypes, v)
		case "--instrument":
			v, ok := val()
			if !ok || !instrumentNamed(u, v, &instruments) {
				return 1
			}
		case "--repo":
			v, ok := val()
			if !ok {
				return 1
			}
			repo = v
		case "--root":
			v, ok := val()
			if !ok {
				return 1
			}
			rootFlag = v
		case "--runtime":
			if _, ok := val(); !ok {
				return 1
			}
			wantLocal = true
		case "--help", "-h":
			fmt.Print(frameUsage)
			return 0
		default:
			if strings.HasPrefix(a, "-") {
				u.Fail("Unknown argument: %s", a)
				return 1
			}
			// Frame owns more than one schema primitive in the protocol
			// (entity types, tag schemas), though this verb writes only the
			// first, so a bare operand has no unambiguous meaning. Refusing
			// keeps the door open; guessing would nail it shut.
			u.Fail("frame takes no bare arguments; say what %q is:  --entity-type %s", a, a)
			return 1
		}
	}
	if len(entityTypes) == 0 {
		fmt.Print(frameUsage)
		return 1
	}

	sess, ok := launcher.VerbSession(u, "frame", repo, rootFlag, wantLocal)
	if !ok {
		return 1
	}
	defer sess.Close()
	c := sess.Client()
	if err := c.Reached(); err != nil {
		return busFail(u, "frame", err)
	}

	added, err := c.Frame.AddEntityTypes(c.Context(), entityTypes, madeWith(instruments))
	if err != nil {
		code := busFail(u, "frame", c.Refusal(err))
		if len(added) > 0 {
			fmt.Fprintf(os.Stderr, "  %s\n", addedBefore(added))
			fmt.Fprintln(os.Stderr, "  Re-running is safe — adding an entity type the vocabulary has changes nothing.")
		}
		return code
	}
	if len(added) > 0 {
		u.Ok("Added to the vocabulary: %s", strings.Join(added, ", "))
	}
	if there := alreadyThere(entityTypes, added); len(there) > 0 {
		u.Ok("In the vocabulary already: %s", strings.Join(there, ", "))
	}
	u.Log("%s", u.Dim("xynolog browse --entity-types shows the vocabulary"))
	return 0
}

// addedBefore says which entity types were new to the vocabulary when a
// failure ended the adding of several.
func addedBefore(added []string) string {
	return "Added before the failure: " + strings.Join(added, ", ")
}

// alreadyThere is the entity types of given that the vocabulary had, each
// once: those that are not among added, the new ones.
func alreadyThere(given, added []string) []string {
	there := []string{}
	for _, entityType := range given {
		if !slices.Contains(added, entityType) && !slices.Contains(there, entityType) {
			there = append(there, entityType)
		}
	}
	return there
}
