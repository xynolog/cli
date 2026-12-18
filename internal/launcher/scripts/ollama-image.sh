#!/bin/sh
# ollama-image.sh — the Ollama every check of an inference driver against a
# real server runs, printed: the image the launcher starts for the inference
# role when no Ollama on the host answers, by its tag and digest, from its
# row of internal/launcher/descriptors.go.
#
# A driver is verified against the server an operator gets. The launcher's
# descriptor names that server once, so whatever starts one for a test asks
# here: images' checks against a real Ollama, at the commit images' cli
# submodule pins, and a developer who starts a container for one of them.
#
# With no such row it prints nothing and fails, so a check that cannot name
# its server stops. It is plain sh: an image with no bash can run it.
set -eu
cd "$(dirname "$0")/../../.."

image=$(sed -n 's/^.*role: "inference", driver: "ollama",.* image: "\(ollama\/ollama:[^"]*\)".*$/\1/p' internal/launcher/descriptors.go)
if [ -z "$image" ]; then
  echo "ollama-image.sh: internal/launcher/descriptors.go has no inference row with driver \"ollama\" and an image \"ollama/ollama:…\"" >&2
  exit 1
fi
echo "$image"
