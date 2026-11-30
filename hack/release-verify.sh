#!/usr/bin/env bash
# What a release checks before it publishes its install manifest:
# - the operator and the door it pins were built from the tag's commit,
#   and are what the version's tag names: no stale default ships;
# - the web bridge it pins resolves, as deskube-images built it.
# Prints the three images. Needs skopeo, logged in if the registry asks.
# Usage: hack/release-verify.sh <version> <commit> <install.yaml>
set -euo pipefail
version=$1 commit=$2 manifest=$3
YQ=${YQ:-bin/yq}

fail() { echo "$*" >&2; exit 1; }

manager='select(.kind == "Deployment" and .metadata.name == "deskube-controller-manager")
  | .spec.template.spec.containers[] | select(.name == "manager")'
flag() { "$YQ" ea "[$manager | .args[] | select(test(\"^--$1=\")) | sub(\"^--$1=\", \"\")] | .[]" "$manifest"; }
operator=$("$YQ" ea "[$manager | .image] | .[]" "$manifest")
door=$(flag door-image)
bridge=$(flag bridge-image)

label() { jq -r --arg l "$2" '.Labels[$l] // ""' <<<"$1"; }

# The labels docker/metadata-action wrote in the run that built it.
built_here() {
  local ref=$1 info tagged
  [[ $ref == *@sha256:* ]] || fail "not pinned by digest: '$ref'"
  info=$(skopeo inspect "docker://$ref") || fail "$ref does not resolve"
  [ "$(label "$info" org.opencontainers.image.revision)" = "$commit" ] ||
    fail "$ref was built from $(label "$info" org.opencontainers.image.revision), not $commit"
  [ "$(label "$info" org.opencontainers.image.version)" = "$version" ] ||
    fail "$ref is version $(label "$info" org.opencontainers.image.version), not $version"
  # The pins are index digests. The digest of the bytes the tag serves,
  # not skopeo's .Digest, which could name the platform's manifest.
  tagged=$(skopeo inspect --raw "docker://${ref%@*}:$version" | sha256sum) ||
    fail "${ref%@*}:$version does not resolve"
  tagged=sha256:${tagged%% *}
  [ "$tagged" = "${ref#*@}" ] || fail "${ref%@*}:$version is $tagged, not the ${ref#*@} pinned"
}
built_here "$operator"
built_here "$door"

info=$(skopeo inspect "docker://$bridge") || fail "$bridge does not resolve"
[ "$(label "$info" org.opencontainers.image.source)" = https://github.com/epheo/deskube-images ] ||
  fail "$bridge is not deskube-images' bridge"

printf '%s\n' "$operator" "$door" "$bridge"
