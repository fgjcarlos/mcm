#!/usr/bin/env bash
# release-version.sh <git ref> prints the version that .github/workflows/release.yml
# publishes for a ref, as GitHub Actions outputs.
#
#   refs/tags/v1.2.3        version=1.2.3        prerelease=false
#   refs/tags/v1.2.3-rc.1   version=1.2.3-rc.1   prerelease=true
#   refs/heads/<any>        version=0.0.0-dev    prerelease=true   (a rehearsal)
#
# Any other tag is an error: "v1.2" or "vnext" must not publish an image.
set -euo pipefail

ref="${1:?usage: release-version.sh <git ref>}"
case "$ref" in
    refs/tags/*) tag="${ref#refs/tags/}" ;;
    *) printf 'version=0.0.0-dev\nprerelease=true\n'; exit 0 ;;
esac

number='(0|[1-9][0-9]*)'
if [[ ! "$tag" =~ ^v${number}\.${number}\.${number}(-[0-9A-Za-z]+(\.[0-9A-Za-z]+)*)?$ ]]; then
    echo "release-version: tag '$tag' is not vMAJOR.MINOR.PATCH[-PRERELEASE]" >&2
    exit 1
fi
prerelease=false
[ -z "${BASH_REMATCH[4]}" ] || prerelease=true
printf 'version=%s\nprerelease=%s\n' "${tag#v}" "$prerelease"
