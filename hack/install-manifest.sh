#!/usr/bin/env bash
# Renders config/default into one install manifest, every image pinned
# by digest: the operator and the door as given, the web bridge as the
# manager's code pins it. A release publishes it as install.yaml.
# Usage: hack/install-manifest.sh <out> <operator>@sha256:<hex> <door>@sha256:<hex>
set -euo pipefail
out=$1 operator=$2 door=$3
KUSTOMIZE=${KUSTOMIZE:-bin/kustomize}
YQ=${YQ:-bin/yq}

fail() { echo "${*//$'\n'/ }" >&2; exit 1; }

# The default the manager itself prints, not a copy that could drift.
bridge=$(go run ./cmd/main.go -help 2>&1 |
  sed -n '/^  -bridge-image /{n;s/.*(default "\(.*\)")$/\1/p;}')

pinned='^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+@sha256:[0-9a-f]{64}$'
for ref in "$operator" "$door" "$bridge"; do
  [[ $ref =~ $pinned ]] || fail "not pinned by digest: '$ref'. Pass IMG and DOOR_IMG as <image>@sha256:<digest>."
done

tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
manager='select(.kind == "Deployment" and .metadata.name == "deskube-controller-manager")
  | .spec.template.spec.containers[] | select(.name == "manager")'
"$KUSTOMIZE" build config/default |
  OPERATOR=$operator DOOR=$door BRIDGE=$bridge "$YQ" "($manager) |= (.image = strenv(OPERATOR)
    | .args += [\"--door-image=\" + strenv(DOOR), \"--relay-image=\" + strenv(DOOR),
      \"--bridge-image=\" + strenv(BRIDGE)])" >"$tmp"

# What every release holds. A string under a key named image is a pod's
# image: the CRDs' own image fields are schemas, maps.
q() { "$YQ" ea "$1" "$tmp"; }
images=$(q '[.. | select(tag == "!!map" and has("image")) | .image | select(tag == "!!str")] | .[]')
[ "$images" = "$operator" ] || fail "the manifest runs other images than $operator: $images"
want=$(printf -- '--door-image=%s\n--relay-image=%s\n--bridge-image=%s' "$door" "$door" "$bridge")
args=$(q "[$manager | .args[] | select(test(\"^--(door|relay|bridge)-image=\"))] | .[]")
[ "$args" = "$want" ] || fail "the manager's image flags are not the release's: $args"
crds=$(q '[select(.kind == "CustomResourceDefinition")] | length')
bases=(config/crd/bases/*.yaml)
[ "$crds" = "${#bases[@]}" ] || fail "$crds CRDs, not one per config/crd/bases file"
policies=$(q '[select(.kind == "ValidatingAdmissionPolicy") | .metadata.name] | sort | .[]')
bound=$(q '[select(.kind == "ValidatingAdmissionPolicyBinding" and (.spec.validationActions | contains(["Deny"])))
  | .spec.policyName] | sort | .[]')
[ -n "$policies" ] || fail "no admission policy: config/policy is not optional"
[ "$policies" = "$bound" ] || fail "not every admission policy is bound to deny: policies $policies; bound $bound"

mv "$tmp" "$out"
trap - EXIT
