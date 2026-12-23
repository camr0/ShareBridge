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

# Locate tla2tools.jar.
if [[ -n "${TLA2TOOLS_JAR:-}" && -f "$TLA2TOOLS_JAR" ]]; then
  JAR="$TLA2TOOLS_JAR"
elif [[ -f "$HOME/.local/share/tla/tla2tools.jar" ]]; then
  JAR="$HOME/.local/share/tla/tla2tools.jar"
else
  echo "error: tla2tools.jar not found. Set TLA2TOOLS_JAR or download it to ~/.local/share/tla/tla2tools.jar" >&2
  exit 1
fi

run_tlc() {
  local label="$1"
  local spec="$2"
  local cfg="$3"
  local expect="$4" # pass | fail
  local expect_inv="${5:-}"
  local workdir
  workdir="$(mktemp -d)"

  set +e
  local out
  out="$(
    cd "$workdir"
    "$JAVA" -XX:+UseParallelGC -cp "$JAR" tlc2.TLC \
      -deadlock -cleanup -metadir "$workdir/meta" \
      -config "$cfg" \
      "$SCRIPT_DIR/$spec" 2>&1
  )"
  local rc=$?
  set -e
  rm -rf "$workdir"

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

  if [[ $rc -eq 0 ]]; then
    echo "[FAIL] $label (expected invariant violation, but passed): $summary" >&2
    return 1
  fi
  if [[ -n "$expect_inv" ]] && ! printf '%s\n' "$out" | grep -q "Invariant $expect_inv is violated"; then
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
  local tmpdir tmpcfg
  tmpdir="$(mktemp -d)"
  tmpcfg="$tmpdir/check.cfg"
  awk -v inv="$inv" '
    /^INVARIANTS/ { print; print "    TypeOK"; print "    " inv; skip=1; next }
    skip && NF==0 { skip=0 }
    skip { next }
    { print }
  ' "$SCRIPT_DIR/$base_cfg" > "$tmpcfg"
  run_tlc "$label" "$spec" "$tmpcfg" "$expect" "$inv"
  local rc=$?
  rm -rf "$tmpdir"
  return $rc
}

if [[ $# -eq 2 ]]; then
  run_tlc "$1 ($2)" "$1" "$SCRIPT_DIR/$2" "pass"
  exit $?
fi

echo "Running ShareBridge TLA+ / TLC checks..."
echo ""

# RelayFallback
run_tlc_single_inv "RelayFallback bug1 (7s < 10s)"   "RelayFallback.tla" "RelayFallback_bug1.cfg"    "FallbackNeverExpires"            "fail"
run_tlc_single_inv "RelayFallback current (select)"  "RelayFallback.tla" "RelayFallback_current.cfg" "NoActiveSessionKilledByTimeout"  "fail"
run_tlc_single_inv "RelayFallback current (jti)"     "RelayFallback.tla" "RelayFallback_current.cfg" "NoForeignJTIBound"               "fail"
run_tlc_single_inv "RelayFallback current (replay)"  "RelayFallback.tla" "RelayFallback_current.cfg" "NoJTIForgottenBeforeExpiry"      "fail"
run_tlc_single_inv "RelayFallback current (cleanup)" "RelayFallback.tla" "RelayFallback_current.cfg" "NoStalePendingAfterDirect"       "fail"
run_tlc            "RelayFallback safe"              "RelayFallback.tla" "$SCRIPT_DIR/RelayFallback_safe.cfg" "pass"

echo ""

# SignalingLifecycle
run_tlc_single_inv "SignalingLifecycle current (stale ack)"   "SignalingLifecycle.tla" "SignalingLifecycle_current.cfg"    "NoMismatchedRegisterAck" "fail"
run_tlc_single_inv "SignalingLifecycle multiagent (Bug 2)"    "SignalingLifecycle.tla" "SignalingLifecycle_multiagent.cfg" "NoSilentDisplacement"    "fail"
run_tlc            "SignalingLifecycle safe"                  "SignalingLifecycle.tla" "$SCRIPT_DIR/SignalingLifecycle_safe.cfg" "pass"

echo ""
echo "All TLC checks matched expectations."
