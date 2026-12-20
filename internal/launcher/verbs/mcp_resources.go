package verbs

// mcp_resources.go — a knowledge base's resources, as MCP resources. Each is
// named by its link, xynolog://<the knowledge base's did:web domain, each `:`
// a `/`>/resources/<id>, as every client that links to one writes it
// (protocol/specs/src/identifiers/link-cases.json): a knowledge base's key is
// of this machine, and a link is not. It is read through
// browse.resourceContent, and listed through browse.resources: the first page
// of each knowledge base this machine is signed in to. What a knowledge base
// holds is the signed-in person's, so a cache of it is theirs alone
// (mcpCacheable).

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	launcher "github.com/xynolog/cli/internal/launcher"

	xynolog "github.com/xynolog/sdk/go"
	"github.com/xynolog/sdk/go/api"
)

const (
	linkScheme    = "xynolog"
	linkResources = "/resources/"
	// mcpResourceTemplate takes every link to a resource, and more: it finds
	// the handler, and readResourceLink reads the link.
	mcpResourceTemplate = linkScheme + "://{+knowledgeBase}" + linkResources + "{resourceId}"
)

// didWebPart is a part of a did:web's domain, which `:` separates.
var didWebPart = regexp.MustCompile(`^(?:[A-Za-z0-9._-]|%[0-9A-Fa-f]{2})+$`)

// linkTo is the link to the knowledge base did, which every link to a resource
// of it begins with; false when no link names it: no did was recorded, or it
// holds what no did:web does, a part that is a step of a path (`..`) among it.
func linkTo(did api.KbDid) (string, bool) {
	domain := strings.Split(strings.TrimPrefix(did.String(), "did:web:"), ":")
	for _, part := range domain {
		name, err := url.PathUnescape(part)
		if !didWebPart.MatchString(part) || err != nil || name == "." || name == ".." {
			return "", false
		}
	}
	return linkScheme + "://" + strings.Join(domain, "/"), true
}

// resourceLink is the link to a resource of the knowledge base did; false
// when no link names that knowledge base.
func resourceLink(did api.KbDid, resource api.ResourceId) (string, bool) {
	kb, ok := linkTo(did)
	return kb + linkResources + resource.String(), ok
}

// readResourceLink is the resource link names, and the knowledge base it is
// of; false when link is none to a resource. It is read from its end, and only
// as it is written, but for its scheme, which may be in any case. It is read as
// text: net/url refuses a host with a port as did:web writes one.
func readResourceLink(link string) (did api.KbDid, resource api.ResourceId, ok bool) {
	scheme, named, _ := strings.Cut(link, "://")
	at := strings.LastIndex(named, linkResources)
	if !strings.EqualFold(scheme, linkScheme) || at < 0 {
		return did, resource, false
	}
	did, err := xynolog.KbDid(strings.ReplaceAll(named[:at], "/", ":"))
	if err != nil {
		return did, resource, false
	}
	if resource, err = api.ParseResourceId(named[at+len(linkResources):]); err != nil {
		return did, resource, false
	}
	written, ok := resourceLink(did, resource)
	return did, resource, ok && written == linkScheme+"://"+named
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
	if _, ok := linkTo(kb.Did); !ok {
		return "no did:web a link can name it by is recorded for it"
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
// base kb, by the did:web recorded for it now: none when no link names it.
func answerLinks(kb string, descriptor api.ResourceDescriptor) ([]*mcp.ResourceLink, error) {
	known, err := launcher.SignedInKnowledgeBases()
	if err != nil {
		return nil, err
	}
	at := slices.IndexFunc(known, func(of launcher.KnowledgeBase) bool { return of.Key == kb })
	if at < 0 {
		return nil, nil
	}
	link, ok := resourceLink(known[at].Did, descriptor.Id)
	if !ok {
		return nil, nil
	}
	return []*mcp.ResourceLink{{URI: link, Name: descriptor.Name, MIMEType: mediaTypeOf(descriptor)}}, nil
}

func addMCPResources(server *mcp.Server, sessions *launcher.Sessions) {
	server.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: mcpResourceTemplate,
		Name:        "resource",
		Title:       "A knowledge base's resource",
		Description: "A resource of a knowledge base this machine is signed in to: the knowledge base is its did:web's domain, with each `:` written `/`.",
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
				if scheme, named, isURI := strings.Cut(request.Params.URI, "://"); isURI {
					request.Params.URI = strings.ToLower(scheme) + "://" + named
				}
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
			link, _ := resourceLink(kb.Did, descriptor.Id)
			listed.Resources = append(listed.Resources, &mcp.Resource{URI: link, Name: descriptor.Name, MIMEType: mediaTypeOf(descriptor)})
		}
	}
	return listed, nil
}
