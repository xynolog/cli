#!/bin/sh
# nats-image.sh — the NATS broker every check of a service against a real
# broker runs, printed: the image the launcher starts for the messaging role,
# by its tag and digest, from its row of internal/launcher/descriptors.go.
#
# A service is verified against the broker an operator gets. The launcher's
# descriptor names that broker once, so whatever runs one for a test asks
# here: images' scripts/test-service-suites.sh, which copies its nats-server
# into the image Protocol's service suites run in, at the commit images'
# cli submodule pins.
#
# With no such row it prints nothing and fails, so a check that cannot name
# its broker stops. It is plain sh: an image with no bash can run it.
set -eu
cd "$(dirname "$0")/../../.."

image=$(sed -n 's/^.*role: "messaging", driver: "jetstream",.* image: "\(nats:[^"]*\)".*$/\1/p' internal/launcher/descriptors.go)
if [ -z "$image" ]; then
  echo "nats-image.sh: internal/launcher/descriptors.go has no messaging row with driver \"jetstream\" and an image \"nats:…\"" >&2
  exit 1
fi
echo "$image"
