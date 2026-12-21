package verbs

// mcp_resources.go — a knowledge base's resources, as MCP resources. Each is
// named by its link, xyno:<the knowledge base's did:web>/resources/<id>, as
// every client that links to one writes it
// (protocol/specs/src/identifiers/link-cases.json): a knowledge base's key is
// of this machine, and a link is not. It is read through
// browse.resourceContent, and listed through browse.resources: the first page
// of each knowledge base this machine is signed in to. What a knowledge base
// holds is the signed-in person's, so a cache of it is theirs alone
// (mcpCacheable).

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	launcher "github.com/xynolog/cli/internal/launcher"

	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"
)

const (
	linkScheme    = "xyno:"
	linkResources = "/resources/"
	// mcpResourceTemplate takes every link to a resource, and more: it finds
	// the handler, and readResourceLink reads the link.
	mcpResourceTemplate = linkScheme + "{+knowledgeBase}" + linkResources + "{resourceId}"
	// systemResource is the resource id that names no resource, and no link
	// holds: a knowledge base's own events are filed under it.
	systemResource = "__system__"
)

// resourceLink is the link to a resource of the knowledge base did.
func resourceLink(did api.KbDid, resource api.ResourceId) string {
	return linkScheme + did.String() + linkResources + resource.String()
}

// lowerScheme is uri with its scheme in lower case, as a link is written: a
// link's scheme may be in any case.
func lowerScheme(uri string) string {
	scheme, named, isURI := strings.Cut(uri, ":")
	if !isURI {
		return uri
	}
	return strings.ToLower(scheme) + ":" + named
}

// readResourceLink is the resource link names, and the knowledge base it is
// of; false when link, its scheme in lower case, is none to a resource. The
// first `/` ends the knowledge base's did, which holds none. link is read as
// text: net/url takes some texts that are no link, and respells them.
func readResourceLink(link string) (did api.KbDid, resource api.ResourceId, ok bool) {
	named, isLink := strings.CutPrefix(link, linkScheme)
	end := strings.Index(named, "/")
	if !isLink || end < 0 {
		return did, resource, false
	}
	did, err := api.ParseKbDid(named[:end])
	if err != nil {
		return did, resource, false
	}
	id, isResource := strings.CutPrefix(named[end:], linkResources)
	if !isResource || id == systemResource {
		return did, resource, false
	}
	resource, err = api.ParseResourceId(id)
	return did, resource, err == nil
}

// signedInCopies is the keys of the knowledge bases of known whose recorded
// did:web is did.
func signedInCopies(known []launcher.KnowledgeBase, did api.KbDid) []string {
	var keys []string
	for _, kb := range known {
		if kb.Did == did {
			keys = append(keys, kb.Key)
		}
	}
	return keys
}

// linkedKb is the key of the knowledge base a link names by did: the one this
// machine is signed in to. With several copies of it, the link is refused,
// naming them, as a call that names no kb is (chosenKb).
func linkedKb(did api.KbDid) (string, error) {
	known, err := launcher.SignedInKnowledgeBases()
	if err != nil {
		return "", err
	}
	keys := signedInCopies(known, did)
	switch len(keys) {
	case 0:
		return "", &mcpRefusal{fmt.Sprintf("No knowledge base this machine signed in to is %s. knowledge_bases lists the ones it did.", did)}
	case 1:
		return keys[0], nil
	}
	return "", &mcpRefusal{"The link was not read: " + severalCopies(did, keys) + ". browse_resource reads a resource of the one its `kb` names."}
}

// severalCopies is why a link to did names none of keys, its copies.
func severalCopies(did api.KbDid, keys []string) string {
	return fmt.Sprintf("this machine is signed in to several copies of %s (%s), and a link does not say which", did, quotedKeys(keys))
}

// unlinked is why no link names a resource of kb, one of known; "" when one
// does.
func unlinked(known []launcher.KnowledgeBase, kb launcher.KnowledgeBase) string {
	if kb.Did.IsZero() {
		return "no did:web is recorded for it, and a link names a knowledge base by its did:web"
	}
	if copies := signedInCopies(known, kb.Did); len(copies) > 1 {
		return severalCopies(kb.Did, copies)
	}
	return ""
}

// mediaTypeOf is a resource's media type: the first of the formats it is
// available in; "" when it states none.
func mediaTypeOf(descriptor api.ResourceDescriptor) string {
	if descriptor.AvailableFormats == nil || len(*descriptor.AvailableFormats) == 0 {
		return ""
	}
	return (*descriptor.AvailableFormats)[0]
}

// answerLinks is the link a tool's answer gives to a resource of the knowledge
// base kb, by the did:web recorded for it now: none when none is.
func answerLinks(kb string, descriptor api.ResourceDescriptor) ([]*mcp.ResourceLink, error) {
	known, err := launcher.SignedInKnowledgeBases()
	if err != nil {
		return nil, err
	}
	at := slices.IndexFunc(known, func(of launcher.KnowledgeBase) bool { return of.Key == kb })
	if at < 0 || known[at].Did.IsZero() {
		return nil, nil
	}
	return []*mcp.ResourceLink{{URI: resourceLink(known[at].Did, descriptor.Id), Name: descriptor.Name, MIMEType: mediaTypeOf(descriptor)}}, nil
}

func addMCPResources(server *mcp.Server, sessions *launcher.Sessions) {
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: mcpResourceTemplate,
		Name:        "resource",
		Title:       "A knowledge base's resource",
		Description: "A resource of a knowledge base this machine is signed in to: the knowledge base is its did:web, whole.",
	}, func(ctx context.Context, request *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return readMCPResource(ctx, sessions, request.Params.URI)
	})
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			switch request := request.(type) {
			case *mcp.ListResourcesRequest:
				return listMCPResources(ctx, sessions)
			case *mcp.ReadResourceRequest:
				// The template is matched as text, and a link's scheme may be
				// in any case.
				request.Params.URI = lowerScheme(request.Params.URI)
			}
			return next(ctx, method, request)
		}
	})
}

func readMCPResource(ctx context.Context, sessions *launcher.Sessions, uri string) (*mcp.ReadResourceResult, error) {
	did, resource, ok := readResourceLink(uri)
	if !ok {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	kb, err := linkedKb(did)
	if err != nil {
		return nil, err
	}
	session, err := mcpSession(sessions, kb)
	if err != nil {
		return nil, err
	}
	c := session.Client()
	// The record says what the stack was when it was made; a codespace made
	// again may be another knowledge base's.
	reached, err := c.Browse.Kb(ctx)
	if err != nil {
		return nil, c.Refusal(err)
	}
	now, err := xynolog.KbDid(reached.Domain)
	if err != nil {
		return nil, err
	}
	if now != did {
		return nil, &mcpRefusal{fmt.Sprintf("The link is to %s, which `%s` is recorded as, and %s answers there.", did, kb, now)}
	}
	descriptor, err := c.Browse.Resource(resource).Fresh(ctx)
	if err != nil {
		return nil, c.Refusal(err)
	}
	text, err := c.Browse.ResourceContent(ctx, resource)
	if err != nil {
		return nil, c.Refusal(err)
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: mediaTypeOf(descriptor), Text: text}}}, nil
}

// listMCPResources is the first page of each knowledge base's resources. One
// that cannot be listed is left out, and why is said on stderr: the list is a
// convenience, and every tool says for itself what it could not reach.
func listMCPResources(ctx context.Context, sessions *launcher.Sessions) (*mcp.ListResourcesResult, error) {
	known, err := launcher.SignedInKnowledgeBases()
	if err != nil {
		return nil, err
	}
	listed := &mcp.ListResourcesResult{Resources: []*mcp.Resource{}, Cacheable: mcp.Cacheable{CacheScope: "private"}}
	for _, kb := range known {
		if why := unlinked(known, kb); why != "" {
			fmt.Fprintf(os.Stderr, "xynolog mcp: %s's resources are not listed: %s\n", kb.Key, why)
			continue
		}
		session, err := mcpSession(sessions, kb.Key)
		if err != nil {
			fmt.Fprintf(os.Stderr, "xynolog mcp: %s's resources are not listed: %v\n", kb.Key, err)
			continue
		}
		c := session.Client()
		page, err := c.Browse.Resources(&api.BrowseResourcesRequest{}).Fresh(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "xynolog mcp: %s's resources are not listed: %v\n", kb.Key, c.Refusal(err))
			continue
		}
		for _, descriptor := range page.Resources {
			listed.Resources = append(listed.Resources, &mcp.Resource{URI: resourceLink(kb.Did, descriptor.Id), Name: descriptor.Name, MIMEType: mediaTypeOf(descriptor)})
		}
	}
	return listed, nil
}
