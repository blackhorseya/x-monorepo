#!/usr/bin/env bash
# Runs .goreleaser.yaml's `signs` command exactly as goreleaser will, against a throwaway file and
# key instead of the keyless OIDC flow, so a flag the installed cosign no longer honours fails a
# PR and not the release (#119: cosign v3 ignores --output-signature and wants --bundle). The
# release job and ci.yml's release-snapshot job install the same cosign-installer version — keep
# them equal or this proves nothing. Locally: scripts/cosign-smoke.sh (needs cosign, openssl,
# python3).
#
# Second case (#195): the same artifact signed twice with the same key. RSA PKCS#1 v1.5 signatures
# are deterministic, so the second Rekor POST is byte-identical to the first and Rekor answers 409
# "equivalent entry already exists" — what v0.36.0's first release attempt hit when the cosign
# client re-sent a POST Rekor had already committed. cosign v3.0.6 (sigstore-go v1.1.4) fails the
# whole sign on it; v3.1.4 (sigstore-go v1.3.0, PR #647) fetches the existing entry and the
# bundle still verifies. Hits the public Rekor, like the first case.
set -euo pipefail
self_dir=${0%/*}; [ "$self_dir" != "$0" ] || self_dir=.   # dirname without a $(…)
cd "$self_dir/.." || exit 1
. "$self_dir/best-effort.sh" || exit 1   # capture: the status of the second sign next to what cosign printed
work=$(mktemp -d) || exit $?; trap 'rm -rf "$work"' EXIT

# key_step <step> <command…>: one key generation / import step inside $work. Its output (cosign and openssl name the files they
# wrote, or the error; no key material) is shown only when it fails.
in_work() { ( cd "$work" && "$@" ); }
key_step() {
  local step=$1 step_out step_rc; shift
  capture -2 step_out step_rc in_work "$@" || exit 1
  [ "$step_rc" = 0 ] || { printf '%s\n' "$step_out" >&2; echo "FAIL: $step did not complete (exit $step_rc)" >&2; exit "$step_rc"; }
}

# signs_cmd <artifact>: the signs entry — cmd, args and the signature template, with goreleaser's
# ${artifact} / ${signature} filled in — as $cmd (the command line) and $sig (the bundle it writes).
# `--yes` is kept; the caller appends `--key`, which turns the keyless flow into a local one.
signs_cmd() {
  cmd=()
  local f
  f=$(mktemp "${TMPDIR:-/tmp}/signs.XXXXXX") || { echo "cosign-smoke: cannot create a temp file" >&2; exit 1; }
  python3 - "$1" > "$f" <<'PY' || { echo "cosign-smoke: reading the signs entry of .goreleaser.yaml failed" >&2; rm -f "$f"; exit 1; }
import sys, yaml
art = sys.argv[1]
s = yaml.safe_load(open(".goreleaser.yaml"))["signs"][0]
sig = s.get("signature", "${artifact}.sig").replace("${artifact}", art)
sub = lambda a: a.replace("${artifact}", art).replace("${signature}", sig)
print(s.get("cmd", "cosign")); print(*map(sub, s["args"]), sep="\n"); print(sig)
PY
  while IFS= read -r line; do cmd+=("$line"); done < "$f"
  rm -f "$f"
  sig=${cmd[${#cmd[@]}-1]}; unset "cmd[${#cmd[@]}-1]"
}

echo smoke > "$work/checksums.txt"
signs_cmd "$work/checksums.txt"
key_step "cosign generate-key-pair" env COSIGN_PASSWORD= cosign generate-key-pair
echo "+ ${cmd[*]} --key $work/cosign.key"
COSIGN_PASSWORD= "${cmd[@]}" --key "$work/cosign.key"
[ -s "$sig" ] || { echo "signature file $sig was not written"; exit 1; }
# Verify the way the release notes tell users to (minus identity flags, plus the key).
if [[ $sig == *.sigstore.json ]]; then
  cosign verify-blob --key "$work/cosign.pub" --bundle "$sig" "$work/checksums.txt"
else
  cosign verify-blob --key "$work/cosign.pub" --signature "$sig" "$work/checksums.txt"
fi
cosign_version=$(cosign version 2>&1 | sed -n 's/^GitVersion: *//p') || exit 1
echo "cosign $cosign_version signs and verifies with .goreleaser.yaml's flags"

# Same artifact, same deterministic key, signed twice (#195). The content is unique per run, so
# the first POST is always a new entry and the second one the equivalent entry.
key_step "openssl genrsa" openssl genrsa -out rsa.pem 2048
key_step "cosign import-key-pair" env COSIGN_PASSWORD= cosign import-key-pair --key rsa.pem
entry_id=$(openssl rand -hex 16) || exit 1
echo "equivalent-entry $entry_id" > "$work/equiv.txt"
signs_cmd "$work/equiv.txt"
COSIGN_PASSWORD= "${cmd[@]}" --key "$work/import-cosign.key" >/dev/null \
  || { echo "FAIL: first signature of the artifact failed, so the 409 case was not reached; see cosign's output above"; exit 1; }
# Both signs write the same $sig: drop the first bundle so the checks below see the second one only.
rm -f "$sig"
capture -2 out out_rc env COSIGN_PASSWORD= "${cmd[@]}" --key "$work/import-cosign.key" || exit 1
if [ "$out_rc" != 0 ]; then
  echo "FAIL: signing the same artifact a second time failed (#195 is the equivalent-entry case). cosign's last two lines:"
  printf '%s\n' "$out" | sed -E 's/[0-9a-f]{40,}/<id>/g' | tail -n 2
  exit 1
fi
[ -s "$sig" ] || { echo "FAIL: the second signature wrote no bundle ($sig missing or empty)"; exit 1; }
cosign verify-blob --key "$work/import-cosign.pub" --bundle "$sig" "$work/equiv.txt" \
  || { echo "FAIL: cosign verify-blob failed on the second signature's bundle; see its output above"; exit 1; }
echo "signing the same artifact twice reuses the existing Rekor entry and the bundle verifies"
