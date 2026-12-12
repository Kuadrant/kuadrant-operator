#!/usr/bin/env bash
set -euo pipefail

: "${env:?env must be set to the release directory}"
source "$env/utils/release/shared.sh"
release_make_args

release_bundle_metadata

cd "$env" || exit 1
make bundle "${RELEASE_MAKE_ARGS[@]}" "BUNDLE_METADATA_OPTS=$release_bundle_metadata_opts"
operator-sdk bundle validate bundle
