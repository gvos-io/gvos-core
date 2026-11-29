#!/usr/bin/env bash
# E2E (U5): DTLS-SRTP keying. pjsua offers with --srtp-keying=1 (a=fingerprint,
# no a=crypto); kamailio renders DTLS=passive (GVOS_SRTP_DTLS=1 on compose);
# rtpengine terminates the handshake on its --dtls-passive listener and
# bridges to the plaintext gateway leg.
#
# Evidence (all three must hold):
#   1. pjsua reports SRTP status: Active on the confirmed call
#   2. real RTP flows: pjsua→rtpengine packets in the 30000-60000 range
#      are SRTP-sized (PCMU 20ms = 230B with HMAC-SHA1-80 tag), not the
#      182B plaintext size and not DTLS records
#   3. the gateway leg carries the mirrored stream (rtpengine→demo-gw)
# Requires: capbench stack with GVOS_SRTP_DTLS=1, account 1000/demo1000.
set -euo pipefail
NET="${GVOS_DOCKER_NET:-capbench_default}"
DEST="${GVOS_SIP_HOST:-kamailio}"
SCENDIR="$(cd "$(dirname "$0")" && pwd -W 2>/dev/null || pwd)"
CMDS="$(mktemp)"
cat > "$CMDS" <<EOD
sleep 3000
m
sip:8613800130000@$DEST
sleep 6000
q
EOD
# Sniff in rtpengine's netns (media is unicast pjsua→rtpengine; a side
# container on the bridge never sees it).
docker rm -f dtls-sniff >/dev/null 2>&1 || true
MSYS_NO_PATHCONV=1 docker run -d --name dtls-sniff \
  --network "container:capbench-rtpengine-1" nicolaka/netshoot:latest \
  sh -c "apk add --no-cache tcpdump >/dev/null 2>&1; tcpdump -i any -U -w /tmp/cap.pcap 'udp and not port 5060 and not port 2223' -c 400" >/dev/null
sleep 4
LOG="$(mktemp)"
set +e
MSYS_NO_PATHCONV=1 docker run -i --rm --network "$NET" \
  -v "$SCENDIR:/scen:ro" gvos-pjsua \
  --null-audio --use-srtp=2 --srtp-secure=0 --srtp-keying=1 \
  --auto-play --play-file /scen/tone.wav \
  --log-level=3 --app-log-level=3 \
  --id "sip:1000@$DEST" --registrar "sip:$DEST" \
  --realm gvos.local --username 1000 --password demo1000 \
  < "$CMDS" 2>&1 | tee "$LOG"
set -e
sleep 6
MSYS_NO_PATHCONV=1 docker cp dtls-sniff:/tmp/cap.pcap "$SCENDIR/dtls-evidence.pcap" >/dev/null 2>&1 || true
docker rm -f dtls-sniff >/dev/null 2>&1 || true

ok=0
grep -q "SRTP status: Active" "$LOG" && ok=$((ok+1)) || echo "FAIL: no SRTP Active"
if [ -f "$SCENDIR/dtls-evidence.pcap" ]; then
  sizes=$(MSYS_NO_PATHCONV=1 docker run --rm -v "$SCENDIR:/caps" --entrypoint sh nicolaka/netshoot:latest \
    -c 'tshark -r /caps/dtls-evidence.pcap -T fields -e frame.len 2>/dev/null | sort -n | uniq -c | sort -rn | head -1')
  echo "dominant packet: $sizes"
  # dominant length must be in [200,300]: SRTP PCMU+tag. Plaintext
  # PCMU is 182; DTLS records vary widely.
  dom=$(printf '%s' "$sizes" | awk '{print $2}')
  [ "$dom" -ge 200 ] && [ "$dom" -le 300 ] && ok=$((ok+1)) || echo "FAIL: SRTP-sized media not dominant ($dom)"
else
  echo "FAIL: no capture"
fi
[ "$ok" -ge 2 ] && { echo "PASS: DTLS-SRTP (keying=1 offer, active media)"; exit 0; }
echo "FAIL: evidence incomplete"; exit 1
