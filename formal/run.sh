#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Locate java (prefer JAVA_HOME, then Homebrew openjdk@21, then PATH).
if [[ -n "${JAVA_HOME:-}" && -x "$JAVA_HOME/bin/java" ]]; then
  JAVA="$JAVA_HOME/bin/java"
elif [[ -x /opt/homebrew/opt/openjdk@21/bin/java ]]; then
  JAVA="/opt/homebrew/opt/openjdk@21/bin/java"
elif [[ -x /usr/local/opt/openjdk@21/bin/java ]]; then
  JAVA="/usr/local/opt/openjdk@21/bin/java"
else
  JAVA="java"
fi

# Locate and resolve tla2tools.jar to an absolute path before changing directories.
if [[ -n "${TLA2TOOLS_JAR:-}" && -f "$TLA2TOOLS_JAR" ]]; then
  JAR="$(cd "$(dirname "$TLA2TOOLS_JAR")" && pwd)/$(basename "$TLA2TOOLS_JAR")"
elif [[ -f "$HOME/.local/share/tla/tla2tools.jar" ]]; then
  JAR="$HOME/.local/share/tla/tla2tools.jar"
else
  echo "error: tla2tools.jar not found. Set TLA2TOOLS_JAR or download it to ~/.local/share/tla/tla2tools.jar" >&2
  exit 1
fi

TMP_ROOT="$(mktemp -d)"
trap 'rm -rf "$TMP_ROOT"' EXIT

run_tlc() {
  local label="$1"
  local spec="$2"
  local cfg="$3"
  local expect="$4" # pass | fail
  local expect_inv="${5:-}"
  local workdir
  workdir="$(mktemp -d "$TMP_ROOT/run.XXXXXX")"

  # Copy spec beside meta so TLC can never emit _TTrace_ files into the checkout.
  cp "$SCRIPT_DIR/$spec" "$workdir/$spec"

  set +e
  local out
  out="$(
    cd "$workdir"
    "$JAVA" -XX:+UseParallelGC -cp "$JAR" tlc2.TLC \
      -deadlock -noGenerateSpecTE -cleanup -metadir "$workdir/meta" \
      -config "$cfg" \
      "$workdir/$spec" 2>&1
  )"
  local rc=$?
  set -e

  local summary
  summary="$(printf '%s\n' "$out" | { grep -E 'Error: Invariant|Model checking completed|states generated' || true; } | tr '\n' ' ' | sed 's/  */ /g')"

  if [[ "$expect" == "pass" ]]; then
    if [[ $rc -ne 0 ]]; then
      echo "[FAIL] $label (expected pass, got exit $rc): $summary" >&2
      printf '%s\n' "$out" >&2
      return 1
    fi
    echo "[PASS] $label — $summary"
    return 0
  fi

  # TLC exits 12 specifically for safety / invariant violations.
  if [[ $rc -ne 12 ]]; then
    echo "[FAIL] $label (expected invariant violation exit 12, got exit $rc): $summary" >&2
    printf '%s\n' "$out" >&2
    return 1
  fi
  if [[ -n "$expect_inv" && "$out" != *"Invariant $expect_inv is violated"* ]]; then
    echo "[FAIL] $label (expected $expect_inv, got different failure): $summary" >&2
    printf '%s\n' "$out" >&2
    return 1
  fi
  echo "[OK: counterexample] $label — $summary"
}

run_tlc_single_inv() {
  local label="$1"
  local spec="$2"
  local base_cfg="$3"
  local inv="$4"
  local expect="$5"
  local tmpcfg="$TMP_ROOT/single_$(basename "$base_cfg")"
  local count
  count="$(grep -c '^INVARIANTS$' "$SCRIPT_DIR/$base_cfg" || true)"
  if [[ "$count" != "1" ]]; then
    echo "error: expected exactly 1 INVARIANTS block in $base_cfg, found ${count:-0}" >&2
    return 1
  fi
  awk -v inv="$inv" '
    /^INVARIANTS$/ { print; print "    TypeOK"; print "    " inv; skip=1; next }
    skip && NF==0 { skip=0 }
    skip { next }
    { print }
  ' "$SCRIPT_DIR/$base_cfg" > "$tmpcfg"
  run_tlc "$label" "$spec" "$tmpcfg" "$expect" "$inv"
}

if [[ $# -eq 2 ]]; then
  run_tlc "$1 ($2)" "$1" "$SCRIPT_DIR/$2" "pass"
  exit $?
fi

echo "Running ShareBridge TLA+ / TLC checks..."
echo ""

# RelayFallback
run_tlc_single_inv "RelayFallback bug1 (7s < 10s)"                   "RelayFallback.tla" "RelayFallback_bug1.cfg"          "FallbackNeverExpires"           "fail"
run_tlc_single_inv "RelayFallback pre-#97 (fallback never expires)"  "RelayFallback.tla" "RelayFallback_current.cfg"       "FallbackNeverExpires"           "pass"
run_tlc_single_inv "RelayFallback pre-#97 (select race)"             "RelayFallback.tla" "RelayFallback_current.cfg"       "NoActiveSessionKilledByTimeout" "fail"
run_tlc_single_inv "RelayFallback pre-#97 (direct cleanup)"          "RelayFallback.tla" "RelayFallback_current.cfg"       "NoStalePendingAfterDirect"      "fail"
run_tlc_single_inv "RelayFallback unit pre-#97 (foreign JTI)"        "RelayFallback.tla" "RelayFallback_registry_unit.cfg" "NoForeignJTIBound"              "fail"
run_tlc_single_inv "RelayFallback unit pre-#97 (JTI replay)"         "RelayFallback.tla" "RelayFallback_registry_unit.cfg" "NoJTIRecycledWhileUnexpired"    "fail"
run_tlc            "RelayFallback safe"                              "RelayFallback.tla" "$SCRIPT_DIR/RelayFallback_safe.cfg" "pass"

echo ""

# SignalingLifecycle
run_tlc_single_inv "SignalingLifecycle pre-#97 (client mismatch)"    "SignalingLifecycle.tla" "SignalingLifecycle_current.cfg"    "NoWrongCodeReturnedByClient" "fail"
run_tlc_single_inv "SignalingLifecycle pre-#97 (daemon mismatch)"    "SignalingLifecycle.tla" "SignalingLifecycle_current.cfg"    "NoWrongCodeAcceptedByDaemon" "pass"
run_tlc_single_inv "SignalingLifecycle pre-#97 (same-code stale)"    "SignalingLifecycle.tla" "SignalingLifecycle_current.cfg"    "NoSameCodeStaleAck"          "fail"
run_tlc_single_inv "SignalingLifecycle pre-#97 (pending removal)"    "SignalingLifecycle.tla" "SignalingLifecycle_current.cfg"    "NoLostPendingRemoval"        "pass"
run_tlc_single_inv "SignalingLifecycle multigateway (Bug 2)"         "SignalingLifecycle.tla" "SignalingLifecycle_multigateway.cfg" "NoSilentDisplacement"        "fail"
run_tlc            "SignalingLifecycle safe"                         "SignalingLifecycle.tla" "$SCRIPT_DIR/SignalingLifecycle_safe.cfg" "pass"

echo ""

# DownloadQuota
run_tlc_single_inv "DownloadQuota pre-#98 (snapshot copy)"           "DownloadQuota.tla" "DownloadQuota_current.cfg"     "ShareLimitNeverExceeded" "fail"
run_tlc_single_inv "DownloadQuota shared-only (check-then-add)"      "DownloadQuota.tla" "DownloadQuota_shared_only.cfg" "ShareLimitNeverExceeded" "fail"
run_tlc            "DownloadQuota safe (atomic reserve)"             "DownloadQuota.tla" "$SCRIPT_DIR/DownloadQuota_safe.cfg" "pass"

echo ""

# MultilaneDRR
run_tlc            "MultilaneDRR safe"                               "MultilaneDRR.tla" "$SCRIPT_DIR/MultilaneDRR_safe.cfg" "pass"
run_tlc_single_inv "MultilaneDRR mutant (control burst)"             "MultilaneDRR.tla" "MultilaneDRR_burst_mutant.cfg" "ControlBurstBounded"  "fail"
run_tlc_single_inv "MultilaneDRR mutant (cancel byte leak)"          "MultilaneDRR.tla" "MultilaneDRR_leak_mutant.cfg"  "BytesMatchAccounting" "fail"

echo ""

# RelayNoise
run_tlc_single_inv "RelayNoise pre-#99 (nonce order)"                "RelayNoise.tla" "RelayNoise_current.cfg" "StrictNonceOrder"     "pass"
run_tlc_single_inv "RelayNoise pre-#99 (deliver after close)"        "RelayNoise.tla" "RelayNoise_current.cfg" "NoDeliveryAfterClose" "fail"
run_tlc            "RelayNoise safe"                                 "RelayNoise.tla" "$SCRIPT_DIR/RelayNoise_safe.cfg" "pass"

echo ""
echo "All TLC checks matched expectations."
