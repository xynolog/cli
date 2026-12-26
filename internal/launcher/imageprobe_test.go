package launcher

import (
	"testing"

	"github.com/xynolog/cli/internal/launcher/harness"
	"github.com/xynolog/cli/internal/launcher/images"
)

// The launcher's health probe for one of Xynolog's own services is a MIRROR
// of that service's image, which declares the same route twice — as the
// HEALTHCHECK the container runtime runs, and as the SUPERVISE_PROBE its
// entrypoint watches.
//
// Nothing checked it. Eight images, eight probes, agreeing by hand — and the
// suite could not have noticed them disagreeing, because the fake answered
// 200 to every path on every port.
//
// The image is what actually runs, so the image wins any disagreement. That
// is the whole of what this test says.
func TestLauncherProbesWhatTheImageDeclares(t *testing.T) {
	root, err := harness.Images()
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range stackServices {
		declared, err := images.HealthURL(root, role)
		if err != nil {
			t.Errorf("%v", err)
			continue
		}
		if got := healthEndpoint(role, driverXynolog, nil, exposure{}); got != declared {
			t.Errorf("%s: the launcher probes %s, the image declares %s — one of them is wrong and only the image is running",
				role, got, declared)
		}
	}
}
