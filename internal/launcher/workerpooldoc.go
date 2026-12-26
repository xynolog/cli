package launcher

// workerpooldoc.go — the worker's document: the image the worker runs, its
// memory and its log level. They are shared, not any knowledge base's,
// so the document is one of the state home's (statehomedoc.go). A knowledge
// base's jobs are done when its Inference document gives a job an engine
// (workerPlan); the worker that does them runs as this document says.

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/xynolog/cli"
	"github.com/xynolog/cli/internal/launcher/stack"
	"github.com/xynolog/sdk/go/api"
)

// workerPoolDocument: the worker's document as a command read it.
type workerPoolDocument struct {
	path string
	spec api.WorkerPoolSpec
	// fromCatalog: there was no document. This command wrote the catalog's,
	// or, in a dry run, plans with what a start would write.
	fromCatalog bool
}

// workerPoolDocumentPath: where the worker's document is kept; "" when there
// is no state home.
func workerPoolDocumentPath() string {
	return stateHomeDocumentPath(stack.WorkerPoolFile)
}

// catalogWorkerPool: the worker's document as the launcher writes it, from
// its catalog.
func catalogWorkerPool() api.WorkerPool {
	return api.WorkerPool{
		ApiVersion: api.StackApiVersionXynologOrgV1alpha1,
		Kind:       api.WorkerPoolKindWorkerPool,
		Metadata:   api.Metadata{Name: "workers"},
		Spec: api.WorkerPoolSpec{
			LogLevel: api.LogLevelInfo,
			Worker: api.WorkerPoolSpecWorker{
				Image:     api.Image(xynologImage("worker", cli.ImagesTag())),
				Resources: limits(xynologDescriptor("worker").mem),
			},
		},
	}
}

// loadWorkerPoolDocument: the worker's document, written from the catalog
// first when there is none, unless preview (a dry run), which writes nothing.
func loadWorkerPoolDocument(preview bool) (workerPoolDocument, error) {
	read, path, fromCatalog, err := loadStateHomeDocument(stack.WorkerPoolFile, "WorkerPool", "the worker's", catalogWorkerPool(), preview)
	return workerPoolDocument{path: path, spec: read.Spec, fromCatalog: fromCatalog}, err
}

// readWorkerPoolDocument: loadWorkerPoolDocument for a command, which says
// where it wrote one and refuses one that does not hold.
func readWorkerPoolDocument(u *UI, preview bool) (workerPoolDocument, bool) {
	doc, err := loadWorkerPoolDocument(preview)
	return doc, reportStateHomeDocument(u, "Worker", "the image, memory or log level", doc.path, doc.fromCatalog, preview, err)
}

// runWorkerAs: the plan's worker runs as doc says — from its image, with its
// memory, at its log level.
func (p *launchPlan) runWorkerAs(doc workerPoolDocument) {
	p.Worker = doc
	p.Images["worker"] = string(doc.spec.Worker.Image)
	p.Memory["worker"] = string(doc.spec.Worker.Resources.Limits.Memory)
}

// tellWhenBehind warns of a document whose worker is older than the images
// this launcher goes with. The launcher makes the worker's account and writes
// its configuration for the worker of its own release, so an older one may
// start and do no job.
func (d workerPoolDocument) tellWhenBehind(u *UI) {
	if release, behind := d.behind(cli.ImagesTag()); behind {
		u.Warn("The worker's document names the images release %s, and this launcher goes with %s. An older worker may do no job: write %s in %s.",
			release, cli.ImagesTag(), cli.ImagesTag(), u.Bold(d.path))
	}
}

// behind: the release d's worker is at, when that is one of Xynolog's older
// than launcher, the release a launcher goes with.
func (d workerPoolDocument) behind(launcher string) (release string, behind bool) {
	tag, xynologs := strings.CutPrefix(string(d.spec.Worker.Image), xynologImage("worker", ""))
	tag, _, _ = strings.Cut(tag, "@")
	have, want := releaseNumbers(tag), releaseNumbers(launcher)
	if !xynologs || have == nil || want == nil || slices.Compare(have, want) >= 0 {
		return "", false
	}
	return tag, true
}

var releaseTag = regexp.MustCompile(`^([0-9]{2})\.([0-9]{1,2})\.([0-9]{1,6})$`)

// releaseNumbers: a release's year, month and number (YY.M.N), to compare; nil
// for a tag that names no release.
func releaseNumbers(tag string) []int {
	parts := releaseTag.FindStringSubmatch(tag)
	if parts == nil {
		return nil
	}
	numbers := make([]int, 0, 3)
	for _, digits := range parts[1:] {
		n, _ := strconv.Atoi(digits) // digits alone, and few enough to fit
		numbers = append(numbers, n)
	}
	return numbers
}
