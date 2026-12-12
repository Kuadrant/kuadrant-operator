#!/usr/bin/env bash
set -euo pipefail

: "${env:?env must be set to the release directory}"
source "$env/utils/release/shared.sh"
release_bundle_metadata

# Raw metadata flags replace the entire channel configuration. The bundle
# step already validates them using operator-sdk; there is no release.yaml
# expectation to compare against in this mode.
if [[ ${release_caller_BUNDLE_METADATA_OPTS+x} ]]; then
  echo "Using operator-sdk validation for caller-supplied bundle metadata"
  exit 0
fi

echo "Verifying OLM default channel"

annotations="$env/bundle/metadata/annotations.yaml"
if [[ "$release_bundle_default_channel" == "null" || -z "$release_bundle_default_channel" ]]; then
  has_default_channel=$(yq '.annotations | has("operators.operatorframework.io.bundle.channel.default.v1")' "$annotations")
  if [[ "$has_default_channel" == "true" ]]; then
    >&2 echo "🚨 OLM default channel is set in bundle and should not be"
    exit 1
  fi
else
  bundle_default_channel=$(yq '.annotations."operators.operatorframework.io.bundle.channel.default.v1"' "$annotations")
  if [[ "$bundle_default_channel" != "$release_bundle_default_channel" ]]; then
    >&2 echo "🚨 Expected OLM default channel ($release_bundle_default_channel) does not match bundle annotations ($bundle_default_channel)"
    exit 1
  fi
fi

echo "✅ OLM default channel verified"
