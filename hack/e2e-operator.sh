#!/usr/bin/env bash
# Operator level proof: a VdiInstance becomes a desktop pod, its owner's
# VdiPairing carries the PIN, a headless Moonlight receives video, and
# its owner's VdiClaim stops and starts it.
# ADMIN=1 starts it with no owner: an admin pairs and streams, then
# OWNER becomes its first owner, finds that client unpaired, and pairs.
# Needs the manager running (make run or a deployment). ML=moonlight-cli
# takes the client built locally from github.com/epheo/deskube-images.
# CLASS names a VdiClass, which then gives the image and resources: a VM
# run names one on a RuntimeClass labeled vdi.desku.be/isolation: VM,
# with ISOLATION=VM to check status.isolation.
# Without CLASS, IMAGE and CPU, the request, apply; 2 CPUs may not fit a
# busy node. deskube-desktop needs nestedSandboxes on runc: NESTED=
# turns it off for an image that does not.
# APP is the Moonlight app the image offers.
set -euo pipefail
NS=${NS:-deskube-dev}
NAME=${NAME:-desk-op${ADMIN:+-admin}}
IMAGE=${IMAGE:-ghcr.io/epheo/deskube-desktop:main}
APP=${APP:-Desktop}
OWNER=${OWNER:-$(oc whoami)}
SPEC_OWNER=$OWNER
[ -z "${ADMIN:-}" ] || SPEC_OWNER=""
WORK=${WORK:-$(mktemp -d)}
CACHE=$WORK/moonlight-cache
ML=${ML:-ghcr.io/epheo/deskube-moonlight-cli:main}
# GPU=nvidia.com/gpu.shared asks one of that resource for the desktop.
GPU_LIMIT=${GPU:+", $GPU: \"1\""}
mkdir -p "$CACHE"

ml() { podman run --rm --network host -v "$CACHE:/root/.cache/moonlight:Z" -i "$ML" "$@"; }
wait_phase() {
  for _ in $(seq 1 60); do
    phase=$(oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.phase}' 2>/dev/null || true)
    [ "$phase" = "$1" ] && return 0
    sleep 5
  done
  echo "  phase=$phase, want $1"
  return 1
}
# The owner's start and stop. spec.running stays as declared.
claim() {
  oc -n "$NS" apply -f - <<EOF
apiVersion: vdi.desku.be/v1alpha1
kind: VdiClaim
metadata:
  name: $NAME
spec:
  desktopName: $NAME
  user: $OWNER
  running: $1
EOF
}
# pair hands the PIN the client shows to the operator in a VdiPairing.
# $1 true asks as an admin; $2 unpaired fails a client still paired.
pair() {
  ml pair -port "$PORT" "$HOST" > "$WORK/pair.log" 2>&1 &
  local client=$! pin="" req user=$OWNER
  for _ in $(seq 1 30); do
    pin=$(grep -o -E "PIN[^0-9]*[0-9]{4}" "$WORK/pair.log" | grep -o -E "[0-9]{4}$" | head -1 || true)
    [ -n "$pin" ] && break
    sleep 1
  done
  [ -n "$pin" ] || { cat "$WORK/pair.log"; echo "no PIN from client"; exit 1; }
  sleep 2
  if grep -q "Already paired" "$WORK/pair.log"; then
    [ "${2:-}" = unpaired ] && { echo "  the client is still paired"; exit 1; }
    # The pairing lives in the home volume and outlives the pod.
    echo "  client already paired, nothing to approve"
    return
  fi
  [ "$1" = true ] && user=$(oc whoami)
  # create, not apply: apply reads the request first, and only admins may.
  req=$(oc -n "$NS" create -o name -f - <<EOF
apiVersion: vdi.desku.be/v1alpha1
kind: VdiPairing
metadata:
  generateName: $NAME-
spec:
  desktopName: $NAME
  user: $user
  admin: $1
  pin: "$pin"
  clientName: e2e
EOF
)
  req=${req#*/}
  # status.pairing may still report an earlier request.
  for _ in $(seq 1 30); do
    preq=$(oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.pairing.request}' 2>/dev/null || true)
    pphase=$(oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.pairing.phase}' 2>/dev/null || true)
    [ "$preq" = "$req" ] && { [ "$pphase" = Paired ] || [ "$pphase" = Failed ]; } && break
    sleep 2
  done
  oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.pairing}{"\n"}'
  wait "$client" || true
  grep -q "Succesfully paired" "$WORK/pair.log" || { cat "$WORK/pair.log"; exit 1; }
}
# stream receives 25 seconds of video, logged to $1.
stream() {
  echo "== stream (25s)"
  timeout 25 podman run --rm --network host -v "$CACHE:/root/.cache/moonlight:Z" -i --entrypoint stdbuf "$ML" \
    -oL -eL moonlight stream -port "$PORT" -platform fake -viewonly -app "$APP" \
    -width 1920 -height 1080 -fps 60 -bitrate 10000 -verbose "$HOST" > "$1" 2>&1 || true
  timeout 20 podman run --rm --network host -v "$CACHE:/root/.cache/moonlight:Z" -i "$ML" quit -port "$PORT" "$HOST" > /dev/null 2>&1 || true
  grep -E "first audio packet|Video frames" "$1"
}
# The first packet proves little; count what arrived. A still desktop sends few frames.
fps() { sed -n 's/.*Video frames received: .* s, \([0-9]*\)\..* fps.*/\1/p' "$1" | head -1; }
# clients counts what Sunshine holds paired, asked from inside the desktop.
clients() {
  oc -n "$NS" exec deploy/"$NAME" -c desktop -- sh -c \
    'curl -sk -u admin:"$(cat "$DESKUBE_ADMIN_PASSWORD_FILE")" "https://127.0.0.1:$((DESKUBE_PORT + 1))/api/clients/list"' |
    grep -o '"uuid"' | wc -l
}

# A claim left by a run that failed would keep the desktop stopped.
oc -n "$NS" delete vdiclaim "$NAME" --ignore-not-found
# An owner is set once: a desktop with no owner is a new one.
[ -z "${ADMIN:-}" ] || oc -n "$NS" delete vdiinstance "$NAME" --ignore-not-found --wait

echo "== instance"
if [ -n "${CLASS:-}" ]; then
  SPEC="  className: $CLASS"
  NESTED=${NESTED:-}
else
  SPEC="  image: $IMAGE
  imagePullPolicy: ${PULL:-Always}
  resources:
    requests: {cpu: \"${CPU:-2}\", memory: 4Gi}
    limits: {memory: 4Gi$GPU_LIMIT}"
  NESTED=${NESTED-1}
fi
[ -z "$NESTED" ] || SPEC="$SPEC
  nestedSandboxes: true"
oc -n "$NS" apply -f - <<EOF
apiVersion: vdi.desku.be/v1alpha1
kind: VdiInstance
metadata:
  name: $NAME
spec:
  owner: "$SPEC_OWNER"
$SPEC
EOF
for _ in $(seq 1 60); do
  phase=$(oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.phase}' 2>/dev/null || true)
  addr=$(oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.address}' 2>/dev/null || true)
  echo "  phase=$phase address=$addr"
  [ "$phase" = Ready ] && break
  sleep 5
done
[ "$phase" = Ready ] || { oc -n "$NS" get vdiinstance "$NAME" -o yaml | sed -n '/^status:/,$p'; exit 1; }
HOST=${addr%:*}; PORT=${addr##*:}
isolation=$(oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.isolation}')
echo "  isolation=$isolation"
[ -z "${ISOLATION:-}" ] || [ "$isolation" = "$ISOLATION" ] || { echo "RESULT: FAIL, isolation $isolation, want $ISOLATION"; exit 1; }

if [ -n "${ADMIN:-}" ]; then
  echo "== pair as an admin, on a desktop with no owner"
  pair true
  stream "$WORK/admin.log"
  GOT=$(fps "$WORK/admin.log")
  [ "${GOT:-0}" -ge "${MIN_FPS:-5}" ] || { echo "RESULT: FAIL, ${GOT:-no} fps received as an admin"; exit 1; }
  [ "$(clients)" -ge 1 ] || { echo "Sunshine lists no client after the admin's pairing"; exit 1; }

  echo "== $OWNER becomes its first owner"
  oc -n "$NS" patch vdiinstance "$NAME" --type merge -p "{\"spec\":{\"owner\":\"$OWNER\"}}"
  # clientsOf takes the owner's mark once every client is unpaired.
  for _ in $(seq 1 60); do
    of=$(oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.clientsOf}')
    [ -n "$of" ] && [ "$of" != before-owner ] && break
    sleep 5
  done
  wait_phase Ready
  [ "$(clients)" = 0 ] || { echo "the admin's client is still paired"; exit 1; }
fi

echo "== pair through a VdiPairing"
pair false ${ADMIN:+unpaired}
stream "$WORK/stream.log"
echo "== session state seen by the operator"
sleep 3
oc -n "$NS" get vdiinstance "$NAME"

echo "== stop and start through a claim"
claim false
wait_phase Stopped
[ "$(oc -n "$NS" get vdiclaim "$NAME" -o jsonpath='{.status.phase}')" = Bound ] || {
  oc -n "$NS" get vdiclaim "$NAME" -o yaml | sed -n '/^status:/,$p'; exit 1; }
[ "$(oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.spec.running}')" = true ] || {
  echo "spec.running was written"; exit 1; }
claim true
wait_phase Ready
oc -n "$NS" delete vdiclaim "$NAME"
echo "logs in $WORK"
GOT=$(fps "$WORK/stream.log")
if [ "${GOT:-0}" -ge "${MIN_FPS:-5}" ]; then echo "RESULT: PASS"; else echo "RESULT: FAIL, ${GOT:-no} fps received"; exit 1; fi
