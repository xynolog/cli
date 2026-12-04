package launcher

// browserdoc.go — the Browser's document: the image the Browser runs, its
// memory, and the port it is published on. The Browser belongs to no
// knowledge base, so its document is one of the state home's
// (statehomedoc.go).

import (
	"fmt"

	"github.com/xynolog/cli"
	"github.com/xynolog/cli/internal/launcher/stack"
	"github.com/xynolog/sdk/go/api"
)

// browserDocument: the Browser's document as a command read it.
type browserDocument struct {
	path string
	spec api.BrowserSpec
	// fromCatalog: there was no document. This command wrote the catalog's,
	// or, in a dry run, plans with what a start would write.
	fromCatalog bool
}

// browserDocumentPath: where the Browser's document is kept; "" when there is
// no state home.
func browserDocumentPath() string {
	return stateHomeDocumentPath(stack.BrowserFile)
}

// catalogBrowser: the Browser's document as the launcher writes it, from its
// catalog, as `xynolog init` writes a knowledge base's.
func catalogBrowser() api.Browser {
	d := xynologDescriptor("browser")
	return api.Browser{
		ApiVersion: api.StackApiVersionXynologOrgV1alpha1,
		Kind:       api.BrowserKindBrowser,
		Metadata:   api.Metadata{Name: "browser"},
		Spec: api.BrowserSpec{
			Image:     api.Image(xynologImage("browser", cli.ImagesTag())),
			Resources: limits(d.mem),
			Port:      d.defaultPort,
		},
	}
}

// loadBrowserDocument: the Browser's document, written from the catalog first
// when there is none, unless preview (a dry run), which writes nothing.
func loadBrowserDocument(preview bool) (browserDocument, error) {
	read, path, fromCatalog, err := loadStateHomeDocument(stack.BrowserFile, "Browser", "the Browser's", catalogBrowser(), preview)
	return browserDocument{path: path, spec: read.Spec, fromCatalog: fromCatalog}, err
}

// readBrowserDocument: loadBrowserDocument for a command, which says where it
// wrote one and refuses one that does not hold.
func readBrowserDocument(u *UI, preview bool) (browserDocument, bool) {
	doc, err := loadBrowserDocument(preview)
	return doc, reportStateHomeDocument(u, "Browser", "the image, memory or port", doc.path, doc.fromCatalog, preview, err)
}

// endpoint: where a person opens the Browser the document describes.
func (d browserDocument) endpoint() string {
	return fmt.Sprintf("http://localhost:%d", d.spec.Port)
}
