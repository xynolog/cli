#!/bin/sh
# ollama-model.sh — the model every check of an inference driver against a
# real Ollama runs, printed: the one `xynolog init` binds when its caller
# names none, defaultOllamaModel in internal/launcher/initcmd.go, by its name
# and tag.
#
# A driver is verified with the model an operator gets. The launcher chooses
# that model once, so whatever pulls one for a test asks here: images' checks
# against a real Ollama, at the commit images' cli submodule pins, and a
# developer who pulls a model for one of them.
#
# With no such constant it prints nothing and fails, so a check that cannot
# name its model stops. It is plain sh: an image with no bash can run it.
set -eu
cd "$(dirname "$0")/../../.."

model=$(sed -n 's/^const defaultOllamaModel = "\([^"]*\)"$/\1/p' internal/launcher/initcmd.go)
if [ -z "$model" ]; then
  echo "ollama-model.sh: internal/launcher/initcmd.go has no 'const defaultOllamaModel = \"…\"' line" >&2
  exit 1
fi
echo "$model"
