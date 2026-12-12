#!/usr/bin/env bash
set -euo pipefail

# Run with the repository-pinned yq and operator-sdk on PATH.
# Use the real SDK for metadata, but reuse the checked-in bundle manifests.
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
mkdir "$fixture/bin"
cp -R "$root/utils" "$root/bundle" "$root/release.yaml" "$fixture/"
yq -i '.olm = {"channels": ["alpha"], "default-channel": "alpha"}' "$fixture/release.yaml"
cat > "$fixture/bin/make" <<'MAKE'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  bundle)
    for arg in "$@"; do
      case "$arg" in
        BUNDLE_METADATA_OPTS=*)
          # The Makefile expands these flags as separate SDK arguments.
          operator-sdk generate bundle -q --metadata --package kuadrant-operator \
            --output-dir bundle ${arg#*=}
          ;;
      esac
    done
    ;;
  helm-build)
    printf '%s\n' "$@" > helm-args.txt
    ;;
  *)
    exit 2
    ;;
esac
MAKE
chmod +x "$fixture/bin/make"
export PATH="$fixture/bin:$PATH"
unset CHANNELS DEFAULT_CHANNEL BUNDLE_METADATA_OPTS VERSION AUTHORINO_VERSION RELATED_IMAGE_AUTHORINO
release="$fixture/utils/release"
export env="$fixture"
annotations="$fixture/bundle/metadata/annotations.yaml"
assert_channels() {
  [[ "$(yq '.annotations."operators.operatorframework.io.bundle.channels.v1"' "$annotations")" == "$1" ]]
  [[ "$(yq '.annotations."operators.operatorframework.io.bundle.channel.default.v1"' "$annotations")" == "$2" ]]
}
run_metadata_steps() {
  "$BASH" "$release/operator/make_bundles.sh"
  "$BASH" "$release/post-validation/verify_default_olm_channel.sh"
}
run_metadata_steps
assert_channels alpha alpha
CHANNELS=stable DEFAULT_CHANNEL=stable run_metadata_steps
assert_channels stable stable
if DEFAULT_CHANNEL=alpha "$BASH" "$release/post-validation/verify_default_olm_channel.sh"; then
  echo 'Post-validation accepted a mismatched default channel' >&2
  exit 1
fi
CHANNELS=alpha,stable DEFAULT_CHANNEL= run_metadata_steps
assert_channels alpha,stable null
CHANNELS=stable DEFAULT_CHANNEL=stable BUNDLE_METADATA_OPTS='--channels=candidate --default-channel candidate' \
  run_metadata_steps
assert_channels candidate candidate
BUNDLE_METADATA_OPTS= run_metadata_steps
assert_channels alpha null
yq -i 'del(.olm.default-channel)' "$fixture/release.yaml"
run_metadata_steps
assert_channels alpha null

AUTHORINO_VERSION=1.2.3 VERSION=2.3.4 RELATED_IMAGE_AUTHORINO= "$BASH" "$release/operator/make_chart.sh"
grep -qx 'AUTHORINO_VERSION=1.2.3' "$fixture/helm-args.txt"
grep -qx 'VERSION=2.3.4' "$fixture/helm-args.txt"
grep -qx 'RELATED_IMAGE_AUTHORINO=' "$fixture/helm-args.txt"
if grep -q '^IMG=' "$fixture/helm-args.txt"; then
  echo 'Chart generation replaced an image derived from an explicit version' >&2
  exit 1
fi
echo 'Release metadata regression tests passed'
