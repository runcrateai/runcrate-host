package vm

// The throwaway VM scripts. They run as user-data in our image, post one
// JSON object to the metadata server and power the VM off.

const ephemeralPrelude = `#!/bin/bash
set -u
export CUDA_DEVICE_ORDER=PCI_BUS_ID
out=/run/rc-ephemeral
mkdir -p "$out"
post() { curl -fsS --retry 5 --retry-delay 2 --max-time 30 -X POST -H 'Content-Type: application/json' --data-binary @"$1" http://169.254.169.254/runcrate/v1/ephemeral-result; }
# NVSwitch nodes need Fabric Manager before CUDA can start.
if lspci -nd 10de: 2>/dev/null | grep -q ' 0680:'; then systemctl start nvidia-fabricmanager.service || true; sleep 10; fi
# Progress goes to the serial console (runcrate-host console <vm>), so a
# stuck run shows where it stopped.
say() { echo "rc-ephemeral: $*" > /dev/ttyS0 2>/dev/null || true; }
# fail MESSAGE: post {"ok":false,"error":MESSAGE} and power off.
fail() { python3 -c 'import json,sys; print(json.dumps({"ok": False, "error": sys.argv[1][:500], "gpus": []}))' "$1" > "$out/result.json"; say "failed: $1"; post "$out/result.json"; sync; poweroff; exit 0; }
say start
for i in $(seq 90); do nvidia-smi -L >/dev/null 2>&1 && break; sleep 2; done
# A driver that can't take the card (too old, too new for it) is an image
# problem, not a GPU one: name it, with the kernel's reason.
drv_err=""
if ! timeout 60 nvidia-smi -L >/dev/null 2>&1; then
  why=$(dmesg 2>/dev/null | grep -E 'NVRM: ' | grep -v -E 'NVRM: (Please|in this|specific|README)' | sed 's/^\[[^]]*\] *//' | tr -s ' ' | head -n 4 | tr '\n' ' ')
  drv_err="the NVIDIA driver in the VM did not start: ${why:-nvidia-smi found no GPU}"
fi
say "driver: ${drv_err:-ok}"
`

// gpuModeReset restores persistent card state a previous tenant may have
// altered (MIG instances & mode, pending/disabled ECC on MIG-capable
// datacenter GPUs, pending ECC toggles on non-MIG workstation GPUs, compute
// mode, clock locks) and sets mode_err if any GPU still has MIG enabled, an
// unresolved pending ECC/MIG transition, or ECC disabled on a MIG-capable
// datacenter GPU. Non-MIG workstation GPUs (e.g. RTX A4000) ship with GDDR6
// ECC disabled by default and do not support in-VM nvidia-smi -r resets; we
// preserve their native ECC mode while cancelling any pending ECC toggle.
// Used by both ScrubScript and BenchScript so a benchmark cannot clear a scrub
// hold on a card whose modes failed to reset.
const gpuModeReset = `
mode_err=""
modes() { nvidia-smi --query-gpu=index,ecc.mode.current,ecc.mode.pending,mig.mode.current,mig.mode.pending --format=csv,noheader 2>/dev/null; }
mode_lines=$(modes || true)
saw_gpu=0
saw_malformed=0
while IFS= read -r line; do
  [[ "$line" =~ [^[:space:]] ]] || continue
  IFS='|' read -r i ec ep mc mp <<< "$(printf '%s\n' "$line" | awk -F',[[:space:]]*' 'NF == 5 {for(k=1;k<=5;k++) gsub(/^[[:space:]]+|[[:space:]]+$/, "", $k); printf "%s|%s|%s|%s|%s\n", $1, $2, $3, $4, $5}')"
  if ! [[ "$i" =~ ^[0-9]+$ ]]; then
    saw_malformed=$((saw_malformed + 1))
    continue
  fi
  saw_gpu=$((saw_gpu + 1))
  nvidia-smi mig -i "$i" -dci >/dev/null 2>&1 || true
  nvidia-smi mig -i "$i" -dgi >/dev/null 2>&1 || true
  nvidia-smi -i "$i" -mig 0 >/dev/null 2>&1 || true
  case "$mc:$mp" in
    Enabled:*|Disabled:*|*:Enabled|*:Disabled)
      nvidia-smi -i "$i" -e 1 >/dev/null 2>&1 || true
      ;;
    *)
      if [ "$ec" = "Enabled" ] && [ "$ep" = "Disabled" ]; then
        nvidia-smi -i "$i" -e 1 >/dev/null 2>&1 || true
      elif [ "$ec" = "Disabled" ] && [ "$ep" = "Enabled" ]; then
        nvidia-smi -i "$i" -e 0 >/dev/null 2>&1 || true
      fi
      ;;
  esac
  nvidia-smi -i "$i" -c DEFAULT >/dev/null 2>&1 || true
  nvidia-smi -i "$i" -rgc >/dev/null 2>&1 || true
  nvidia-smi -i "$i" -rmc >/dev/null 2>&1 || true
  nvidia-smi -i "$i" -rac >/dev/null 2>&1 || true
done <<< "$mode_lines"
if [ "$saw_malformed" -ne 0 ]; then
  mode_err="GPU modes could not be reset: malformed nvidia-smi mode row"
elif [ "$saw_gpu" -eq 0 ]; then
  mode_err="GPU modes could not be reset: no GPUs returned by nvidia-smi"
else
  # Pending ECC or MIG changes take effect on a GPU reset. Only reset MIG-capable
  # datacenter GPUs whose pending transition moves strictly toward target
  # (ECC=Enabled, MIG=Disabled), never non-MIG cards or un-cancelled downgrades.
  # Stop daemons holding /dev/nvidia* first so nvidia-smi -r succeeds, then restart them.
  need_reset=$(modes | awk -F',[[:space:]]*' '
    /^[[:space:]]*$/ { next }
    NF != 5 { next }
    { for(k=1;k<=5;k++) gsub(/^[[:space:]]+|[[:space:]]+$/, "", $k) }
    $1 ~ /^[0-9]+$/ && ($4 == "Enabled" || $4 == "Disabled") && ($5 == "Enabled" || $5 == "Disabled") && ($2 != $3 || $4 != $5) && ($2 == $3 || $3 == "Enabled") && ($4 == $5 || $5 == "Disabled") { print $1 }
  ')
  if [ -n "$need_reset" ]; then
    systemctl stop nvidia-fabricmanager.service nvidia-persistenced.service >/dev/null 2>&1 || true
    while IFS= read -r i; do
      [ -n "$i" ] || continue
      nvidia-smi -r -i "$i" >/dev/null 2>&1 || true
    done <<< "$need_reset"
    systemctl start nvidia-persistenced.service >/dev/null 2>&1 || true
    if lspci -nd 10de: 2>/dev/null | grep -q ' 0680:'; then systemctl start nvidia-fabricmanager.service || true; sleep 10; fi
  fi
  bad=$(modes | awk -F',[[:space:]]*' '
    function na(v) { return v == "[N/A]" || v == "N/A" || v == "[Not Supported]" }
    function mig_capable(v) { return v == "Enabled" || v == "Disabled" }
    function ok_mig(cur, pend) { return (cur == "Disabled" && pend == "Disabled") || (na(cur) && na(pend)) }
    function ok_ecc_dc(cur, pend) { return (cur == "Enabled" && pend == "Enabled") || (na(cur) && na(pend)) }
    function ok_ecc_nonmig(cur, pend) { return (na(cur) && na(pend)) || ((cur == "Enabled" || cur == "Disabled") && cur == pend) }
    /^[[:space:]]*$/ { next }
    {
      seen++
      if (NF != 5) {
        printf "malformed nvidia-smi mode row; "
        next
      }
      for(k=1;k<=5;k++) gsub(/^[[:space:]]+|[[:space:]]+$/, "", $k)
      if ($1 !~ /^[0-9]+$/) {
        printf "malformed nvidia-smi mode row; "
        next
      }
      ecc_ok = (mig_capable($4) || mig_capable($5)) ? ok_ecc_dc($2, $3) : ok_ecc_nonmig($2, $3)
      mig_ok = ok_mig($4, $5)
      if (!ecc_ok || !mig_ok) {
        if ($2 != $3 || $4 != $5) {
          printf "gpu %s: ecc %s (pending %s), mig %s (pending %s); ", $1, $2, $3, $4, $5
        } else {
          printf "gpu %s: ecc %s, mig %s; ", $1, $2, $4
        }
      }
    }
    END { if (seen == 0) printf "no GPUs returned by nvidia-smi; " }
  ')
  if [ -n "$bad" ]; then
    mode_err="GPU modes could not be reset: ${bad%; }"
  fi
fi
`

// ScrubScript puts back what a tenant may have changed and persists on the
// card (MIG mode, ECC off, compute mode, clock locks), then overwrites every
// GPU's memory with zeros.
const ScrubScript = ephemeralPrelude + `
[ -z "$drv_err" ] || fail "$drv_err"
` + gpuModeReset + `
[ -z "$mode_err" ] || fail "$mode_err"
say scrub
# Inside the host's 15 min budget for a scrub VM (the prelude can take 4).
if ! timeout 480 /usr/local/bin/rc-gpubench --scrub > "$out/result.json" 2> "$out/err.txt"; then
  [ -s "$out/result.json" ] || fail "rc-gpubench --scrub failed or timed out: $(head -c 300 "$out/err.txt")"
fi
say posting
post "$out/result.json"
sync
poweroff
`

// BenchScript runs the isolation checks (see isolationScript), resets/checks
// GPU modes, tests every GPU and gathers nvidia-smi and the NVLink topology.
func BenchScript(t IsolationTargets) string {
	return ephemeralPrelude + isolationScript(t) + benchGPUs
}

const benchGPUs = `
say "isolation checks done"
mode_err=""
if [ -z "$drv_err" ]; then
` + gpuModeReset + `
fi
if [ -n "$drv_err" ]; then
  python3 -c 'import json,sys; print(json.dumps({"ok": False, "error": sys.argv[1][:500], "gpus": []}))' "$drv_err" > "$out/gpus.json"
elif [ -n "$mode_err" ]; then
  python3 -c 'import json,sys; print(json.dumps({"ok": False, "error": sys.argv[1][:500], "mode_error": True, "gpus": []}))' "$mode_err" > "$out/gpus.json"
else
  say gpubench
  # Well inside the host's 30 min budget, so a wedged GPU still reports.
  timeout 900 /usr/local/bin/rc-gpubench > "$out/gpus.json" 2> "$out/err.txt"
  if [ $? -eq 124 ]; then
    python3 -c 'import json; print(json.dumps({"ok": False, "error": "rc-gpubench did not finish in 15 min (a GPU may be hung)", "gpus": []}))' > "$out/gpus.json"
  else
    timeout 120 nvidia-smi -q > "$out/smi.txt" 2>&1 || true
    timeout 120 nvidia-smi topo -m > "$out/topo.txt" 2>&1 || true
    timeout 120 nvidia-smi nvlink -s > "$out/nvlink.txt" 2>&1 || true
  fi
fi
python3 - "$out" > "$out/result.json" <<'PY'
import json, sys, subprocess, os
d = sys.argv[1]
def rd(n, cap=200000):
    try:
        return open(os.path.join(d, n), errors="replace").read()[:cap]
    except OSError:
        return ""
try:
    g = json.loads(rd("gpus.json") or "{}")
except ValueError:
    g = {"ok": False, "error": rd("err.txt", 2000), "gpus": []}
per = []
for gpu in g.get("gpus", []):
    try:
        q = subprocess.run(["nvidia-smi", "-q", "-i", str(gpu.get("ordinal", 0))], capture_output=True, text=True, timeout=60).stdout
    except Exception as e:
        q = str(e)
    gpu["nvidia_smi"] = q[:60000]
    per.append(gpu)
g["gpus"] = per
g["topo"] = rd("topo.txt", 20000)
g["nvlink"] = rd("nvlink.txt", 50000)
g["stderr"] = rd("err.txt", 4000)
iso = []
for line in rd("iso.txt", 20000).splitlines():
    f = line.split("\t", 2)
    if len(f) == 3:
        iso.append({"name": f[0][:64], "ok": f[1] == "true", "detail": f[2][:200]})
g["isolation"] = iso[:32]
print(json.dumps(g))
PY
[ -s "$out/result.json" ] || fail "the benchmark result could not be assembled"
say posting
post "$out/result.json" || say "post failed"
sync
poweroff
`
