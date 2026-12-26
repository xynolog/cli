package launcher

import (
	"fmt"
	"os"
	"strings"

	"github.com/xynolog/cli/internal/launcher/provenance"
)

// xynologRelease: the release that builds and attests every image of Xynolog's
// own.
var xynologRelease = provenance.Release{Repository: "xynolog/images", Workflow: "publish-service-images.yml"}

// pinnedImage: img as it runs once verified, by the digest its attestation is
// of, the tag kept for a reader. An image its document already pins is run
// as it is.
func pinnedImage(img, digest string) string {
	if strings.Contains(img, "@") {
		return img
	}
	return img + "@" + digest
}

// verifiedImage: img, an image of Xynolog's own, as it runs once its attestation
// is verified, pinned by its digest. ok=false: refused, and said.
func verifiedImage(u *UI, img string) (string, bool) {
	digest, err := imageVerifier().Verify(img, xynologRelease)
	if err != nil {
		u.Fail("%s does not run: %v", img, err)
		fmt.Fprintf(os.Stderr, "  An image of Xynolog's runs only when a release built it: %s, run at a release tag (refs/tags/v…).\n", xynologRelease.Workflow)
		fmt.Fprintln(os.Stderr, "  Name a released image in the document, or build it on this machine as :local, which runs unverified.")
		return "", false
	}
	return pinnedImage(img, digest), true
}

// verifyStackImages verifies the image of each of svcs before anything of the
// stack is touched, and pins each in the plan to the digest that runs, so
// every later pull, run and record reads the verified one. An image built on
// this machine runs as it is, and is named in the start's warning. false: an
// image was refused, and nothing has been torn down.
func verifyStackImages(x executor, fc flowCtx, svcs []string) bool {
	var local []string
	verified := 0
	for _, svc := range svcs {
		img := fc.plan.Images[svc]
		if locallyBuilt(img) {
			local = append(local, img)
			continue
		}
		pinned, ok := x.verifyImage(img)
		if !ok {
			return false
		}
		fc.plan.Images[svc] = pinned
		verified++
	}
	if verified > 0 {
		x.say(sayOK, "Images verified %s", x.dim("(each built and signed by a Xynolog release; each runs by its digest)"))
	}
	warnUnverified(x, local)
	return true
}

// warnUnverified: every start that runs an image built on this machine says
// so. No release built it, so nothing vouches for it.
func warnUnverified(x executor, images []string) {
	if len(images) == 0 {
		return
	}
	x.say(sayWarn, "Unverified: %s — built on this machine (:local), not by a Xynolog release. For development only.", strings.Join(images, ", "))
	x.note("unverified: %s — built on this machine (:local) and never pulled; for development only", strings.Join(images, ", "))
}
