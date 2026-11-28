#!/usr/bin/env bash
# Operator level proof: a VdiInstance becomes a desktop pod, its owner's
# VdiPairing carries the PIN, a headless Moonlight receives video, and
# its owner's VdiClaim stops and starts it.
# Needs the manager running (make run or a deployment). ML=moonlight-cli
# takes the client built locally from github.com/epheo/deskube-images.
set -euo pipefail
NS=${NS:-deskube-dev}
NAME=${NAME:-desk-op}
IMAGE=${IMAGE:-ghcr.io/epheo/deskube-desktop:main}
OWNER=${OWNER:-$(oc whoami)}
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

# A claim left by a run that failed would keep the desktop stopped.
oc -n "$NS" delete vdiclaim "$NAME" --ignore-not-found

echo "== instance"
oc -n "$NS" apply -f - <<EOF
apiVersion: vdi.desku.be/v1alpha1
kind: VdiInstance
metadata:
  name: $NAME
spec:
  image: $IMAGE
  imagePullPolicy: ${PULL:-Always}
  owner: $OWNER
  resources:
    requests: {cpu: "${CPU:-2}", memory: 4Gi}
    limits: {memory: 4Gi$GPU_LIMIT}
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

echo "== pair through a VdiPairing"
ml pair -port "$PORT" "$HOST" > "$WORK/pair.log" 2>&1 &
PAIR=$!
PIN=""
for _ in $(seq 1 30); do
  PIN=$(grep -o -E "PIN[^0-9]*[0-9]{4}" "$WORK/pair.log" | grep -o -E "[0-9]{4}$" | head -1 || true)
  [ -n "$PIN" ] && break
  sleep 1
done
[ -n "$PIN" ] || { cat "$WORK/pair.log"; echo "no PIN from client"; exit 1; }
sleep 2
if grep -q "Already paired" "$WORK/pair.log"; then
  # The pairing lives in the home volume and outlives the pod.
  echo "  client already paired, nothing to approve"
else
  # create, not apply: apply reads the request first, and only admins may.
  REQ=$(oc -n "$NS" create -o name -f - <<EOF
apiVersion: vdi.desku.be/v1alpha1
kind: VdiPairing
metadata:
  generateName: $NAME-
spec:
  desktopName: $NAME
  user: $OWNER
  pin: "$PIN"
  clientName: e2e
EOF
)
  REQ=${REQ#*/}
  # status.pairing may still report an earlier request.
  for _ in $(seq 1 30); do
    preq=$(oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.pairing.request}' 2>/dev/null || true)
    pphase=$(oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.pairing.phase}' 2>/dev/null || true)
    [ "$preq" = "$REQ" ] && { [ "$pphase" = Paired ] || [ "$pphase" = Failed ]; } && break
    sleep 2
  done
  oc -n "$NS" get vdiinstance "$NAME" -o jsonpath='{.status.pairing}{"\n"}'
  wait $PAIR || true
  grep -q "Succesfully paired" "$WORK/pair.log" || { cat "$WORK/pair.log"; exit 1; }
fi

echo "== stream (25s)"
timeout 25 podman run --rm --network host -v "$CACHE:/root/.cache/moonlight:Z" -i --entrypoint stdbuf "$ML" \
  -oL -eL moonlight stream -port "$PORT" -platform fake -viewonly -app Desktop \
  -width 1920 -height 1080 -fps 60 -bitrate 10000 -verbose "$HOST" > "$WORK/stream.log" 2>&1 || true
timeout 20 podman run --rm --network host -v "$CACHE:/root/.cache/moonlight:Z" -i "$ML" quit -port "$PORT" "$HOST" > /dev/null 2>&1 || true
grep -E "first audio packet|Video frames" "$WORK/stream.log"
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
# The first packet proves little; count what arrived. A still desktop sends few frames.
GOT=$(sed -n 's/.*Video frames received: .* s, \([0-9]*\)\..* fps.*/\1/p' "$WORK/stream.log" | head -1)
if [ "${GOT:-0}" -ge "${MIN_FPS:-5}" ]; then echo "RESULT: PASS"; else echo "RESULT: FAIL, ${GOT:-no} fps received"; exit 1; fi
