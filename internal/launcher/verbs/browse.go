package verbs

// browse.go — `xynolog browse`: the front end of the SDK's browse namespace.
// Each read is one of its queries, read once. This file holds no protocol
// knowledge of its own: what each read asks is the SDK's.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	launcher "github.com/xynolog/cli/internal/launcher"

	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"
)

const browseIDs = "xynolog browse [options] -- <resourceId>"

const browseUsage = `Usage: xynolog browse [<resourceId>] [options]

Read the knowledge base. With no resourceId, lists resources; with one,
shows that resource (add --annotations for its annotations).

Options:
  --resource <id>       The resource to show (bare)
  --entity-type <name>  Filter the list by entity type
  --limit <n>           Maximum results (default 20)
  --annotations         With a resourceId: show its annotations here
  --entity-types        List the KB's entity-type vocabulary
  --tag-schemas         List the KB's tag schemas and their categories
  --json                Raw JSON reply instead of a table
  --repo <owner/name>   Target a codespace stack
  --root <path>         Target the stack of the knowledge base at path
  --runtime <rt>        Target a stack here
  --help                Show this help

` + idsOrder + `

` + idsNote + `
  ` + browseIDs + `

Requires a session:  xynolog login
`

func Browse(args []string) int {
	u := launcher.NewUI(false)
	var resourceID, entityType, repo string
	var positional []string
	limit := 20
	annotations, entityTypes, tagSchemas, asJSON, wantLocal := false, false, false, false, false
	rootFlag := ""

options:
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
		case "--resource":
			if !idValue(u, "resource", val, &resourceID) {
				return 1
			}
		case "--entity-type":
			v, ok := val()
			if !ok {
				return 1
			}
			entityType = v
		case "--limit":
			v, ok := val()
			if !ok {
				return 1
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				u.Fail("--limit wants a positive number, got %q", v)
				return 1
			}
			limit = n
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
		case "--annotations":
			annotations = true
		case "--entity-types":
			entityTypes = true
		case "--tag-schemas":
			tagSchemas = true
		case "--json":
			asJSON = true
		case "--":
			// Every word after it is an id, whatever it begins with.
			positional = append(positional, args[i+1:]...)
			break options
		case "--help", "-h":
			fmt.Print(browseUsage)
			return 0
		default:
			if strings.HasPrefix(a, "-") {
				return unknownArgument(u, a, browseIDs)
			}
			positional = append(positional, a)
		}
	}
	if !fillIDs(u, browseIDs, positional, &resourceID) {
		return 1
	}
	if annotations && resourceID == "" {
		u.Fail("--annotations needs a resourceId: xynolog browse <resourceId> --annotations")
		return 1
	}
	var rid api.ResourceId
	if resourceID != "" {
		id, ok := parsed(u, "resource", resourceID, api.ParseResourceId)
		if !ok {
			return 1
		}
		rid = id
	}

	sess, ok := launcher.VerbSession(u, "browse", repo, rootFlag, wantLocal)
	if !ok {
		return 1
	}
	defer sess.Close()
	c := sess.Client()

	if annotations {
		list, ok := annotationsOf(u, c, rid)
		if !ok {
			return 1
		}
		if asJSON {
			return printJSON(u, list)
		}
		printAnnotations(u, list)
		return 0
	}

	if err := c.Reached(); err != nil {
		return busFail(u, "browse", err)
	}
	switch {
	case entityTypes:
		types, err := c.Browse.EntityTypes().Fresh(c.Context())
		if err != nil {
			return busFail(u, "browse", c.Refusal(err))
		}
		if asJSON {
			return printJSON(u, types)
		}
		if len(types) == 0 {
			u.Log("This KB declares no entity types yet.")
			return 0
		}
		for _, e := range types {
			fmt.Printf("  %s\n", e)
		}
	case tagSchemas:
		schemas, err := c.Browse.TagSchemas().Fresh(c.Context())
		if err != nil {
			return busFail(u, "browse", c.Refusal(err))
		}
		if asJSON {
			return printJSON(u, schemas)
		}
		if len(schemas) == 0 {
			u.Log("This KB declares no tag schemas yet.")
			return 0
		}
		// A schema's id and its categories' names are what a delegated
		// tagging pass is asked by:  xynolog mark --delegate --help
		for _, schema := range schemas {
			fmt.Printf("  %-24s %s %s\n", schema.Id, schema.Name, u.Dim("("+schema.Domain+")"))
			for _, category := range schema.Tags {
				fmt.Printf("    %-22s %s\n", category.Name, u.Dim(category.Description))
			}
		}
	case resourceID != "":
		resource, err := c.Browse.Resource(rid).Fresh(c.Context())
		if err != nil {
			return busFail(u, "browse", c.Refusal(err))
		}
		if asJSON {
			return printJSON(u, resource)
		}
		// How many annotations it has, which its description does not carry.
		list, ok := annotationsOf(u, c, rid)
		if !ok {
			return 1
		}
		fmt.Printf("  %s  %s\n", u.Bold(resource.Name), u.Dim(resource.Id.String()))
		if entityTypes := xynolog.ResourceEntityTypes(resource); len(entityTypes) > 0 {
			fmt.Printf("  %s\n", u.Dim("entity types: "+strings.Join(entityTypes, ", ")))
		}
		fmt.Printf("  %s\n", u.Dim(fmt.Sprintf("%d annotation(s)", len(list))))
	default:
		filters := api.BrowseResourcesRequest{Limit: &limit}
		if entityType != "" {
			filters.EntityType = &entityType
		}
		page, err := c.Browse.Resources(&filters).Fresh(c.Context())
		if err != nil {
			return busFail(u, "browse", c.Refusal(err))
		}
		if asJSON {
			return printJSON(u, page)
		}
		printResources(u, page.Resources, int(page.Total))
	}
	return 0
}

// annotationsOf reads a resource's annotations. A failure is printed here in
// the launcher's voice; ok=false means stop.
func annotationsOf(u *launcher.UI, c *launcher.VerbClient, resourceID api.ResourceId) ([]api.Annotation, bool) {
	list, err := c.Browse.Annotations(resourceID).Fresh(c.Context())
	var refused *xynolog.TransportError
	switch {
	case err == nil:
		return list, true
	case errors.As(err, &refused) && refused.Code == api.TransportErrorCodeNotFound:
		u.Fail("There is no resource %s in this knowledge base.", resourceID)
		return nil, false
	default:
		busFail(u, "browse", c.Refusal(err))
		return nil, false
	}
}

// printAnnotations prints a resource's annotations: each one's id and
// motivation, and how many there are.
func printAnnotations(u *launcher.UI, list []api.Annotation) {
	if len(list) == 0 {
		u.Log("No annotations on that resource.")
		return
	}
	for _, a := range list {
		fmt.Printf("  %-28s %s\n", a.Id, u.Dim(string(a.Motivation)))
	}
	fmt.Printf("\n  %s\n", u.Dim(fmt.Sprintf("%d annotation(s)", len(list))))
}

// busFail turns a bus error into the launcher's voice: a failure the peer
// answered with carries its own message, a timeout says what went
// unanswered, and a session the gateway refused and the issuer could not
// renew points at login rather than leaving the user guessing.
func busFail(u *launcher.UI, verb string, err error) int {
	var failed *xynolog.BusRequestError
	var rej *launcher.SessionRejected
	switch {
	case errors.As(err, &failed) && failed.Failure != nil:
		u.Fail("%s was rejected: %s", verb, failed.Message)
	case errors.As(err, &rej):
		return launcher.RejectedFail(u, verb, rej)
	default:
		u.Fail("%s failed: %v", verb, err)
	}
	return 1
}

// printResources prints one page of resources: the table `browse` lists and
// `match --search` finds.
func printResources(u *launcher.UI, resources []api.ResourceDescriptor, total int) {
	if len(resources) == 0 {
		u.Log("No resources match.")
		return
	}
	for _, res := range resources {
		types := ""
		if res.EntityTypes != nil && len(*res.EntityTypes) > 0 {
			types = u.Dim("(" + strings.Join(*res.EntityTypes, ", ") + ")")
		}
		fmt.Printf("  %-28s %s %s\n", res.Id, res.Name, types)
	}
	fmt.Printf("\n  %s\n", u.Dim(fmt.Sprintf("%d shown, %d total", len(resources), total)))
}

// printJSON prints v, a reply's generated type, as JSON: the --json form of
// what a verb read.
func printJSON(u *launcher.UI, v any) int {
	encoded, err := json.Marshal(v)
	if err != nil {
		u.Fail("the reply could not be written as JSON: %v", err)
		return 1
	}
	fmt.Println(string(encoded))
	return 0
}

// idsOrder: what each verb that takes ids says of how they are given, above
// idsNote in its help.
const idsOrder = "Each id may be given by its option or bare. Bare ids fill, in order,\nthe places no option filled."

// idValue puts the id an option gives into place: a resource, annotation or
// target, each of which a verb also takes bare. An id given twice, by any two
// of its options, is refused.
func idValue(u *launcher.UI, name string, val func() (string, bool), place *string) bool {
	v, ok := val()
	if !ok {
		return false
	}
	if *place != "" {
		u.Fail("The %s is given twice: %q and %q.", name, *place, v)
		return false
	}
	*place = v
	return true
}

// parsed holds the id given as the verb's name to its kind's rule. One the
// rule refuses is refused here, before any request carries it.
func parsed[T any](u *launcher.UI, name, text string, parse func(string) (T, error)) (T, bool) {
	id, err := parse(text)
	if err != nil {
		u.Fail("The %s is not an id: %v", name, err)
		var none T
		return none, false
	}
	return id, true
}

// fillIDs: the bare ids fill, in order, the places no option filled. A bare
// word with no place left is refused, showing form, the verb's ids in order.
func fillIDs(u *launcher.UI, form string, bare []string, places ...*string) bool {
	for _, place := range places {
		if *place == "" && len(bare) > 0 {
			*place, bare = bare[0], bare[1:]
		}
	}
	if len(bare) > 0 {
		u.Fail("Unexpected argument: %s", bare[0])
		fmt.Fprintf(os.Stderr, "  It has no place: every id is already given.\n    %s\n", form)
		return false
	}
	return true
}

// idsNote: what each verb that takes ids says of one that begins with "-",
// above the form that takes it. The verb's help says it, and so does its
// refusal of an unknown argument.
const idsNote = "An id may begin with -. Every word after -- is an id, never an option:"

// unknownArgument refuses a word that begins with "-" and is none of the
// verb's options. An id may begin with "-" too, so the refusal shows where one
// goes: after "--", in form, the verb's form for its ids.
func unknownArgument(u *launcher.UI, a, form string) int {
	u.Fail("Unknown argument: %s", a)
	fmt.Fprintf(os.Stderr, "  %s\n    %s\n", idsNote, form)
	return 1
}
