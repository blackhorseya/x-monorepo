#!/usr/bin/env bash
# Which config file does each real `task` entry hand its binary? (#414, #358, #412)
#
#   scripts/task-config-test.sh     # needs go + task; CI's build job runs it after `task build`
#
# Every task that reads a config file chooses it from its own variables: CONFIG (the base, APP_CONFIG) and CONFIG_OVERLAY (the secret keys,
# APP_CONFIG_OVERLAY). A parent APP_CONFIG / APP_CONFIG_OVERLAY already in the environment must not win over them: a Task `env:`
# entry does not beat the OS environment, so the choice has to be made in the command itself. The probe
# is the real entry: a config file that cannot be parsed, at a path with a space, chosen through the
# task's variable, while the parent environment names a different unparsable file. config.Load fails
# with `read APP_CONFIG=<the file it read>`, so the error says which file reached the binary. Nothing
# starts, nothing connects. Each entry is also run without a parent APP_CONFIG (positive control: the
# probe does see the chosen file when nothing competes). The overlay is probed the same way: a valid base, and an overlay that exists
# but holds a key no overlay may hold, so the error names the overlay file that reached the binary (`APP_CONFIG_OVERLAY=<file>: only secret keys …`).
#
# Two behaviours, two kinds of cell, so that a failure names the one that broke:
#   priority  the chosen path has NO space, so the `config` seeding task passes and the binary reaches
#             config.Load: the only thing judged is which file it read.
#   overlay   the same, for CONFIG_OVERLAY / APP_CONFIG_OVERLAY.
#   quoting   `task config CONFIG=<path with a space>` and `CONFIG_OVERLAY=<path with a space>`, from the real entry: an existing
#             file is left as it is (exit 0, content unchanged), a missing one is seeded from configs/config.example.yaml
#             (base) or configs/secrets.example.yaml (overlay).
#
# TASKFILE=<file in the repo root> runs the same cells against another Taskfile (default Taskfile.yml), to
# show them red on an older one: git show <old sha>:Taskfile.yml > Taskfile.old.yml (delete it afterwards).
set -uo pipefail
self_dir=${0%/*}; [ "$self_dir" != "$0" ] || self_dir=.   # dirname without a $(…)
cd "$self_dir/.." || exit 1
. "$self_dir/best-effort.sh" || exit 1   # capture: the output of a task run is judged, its status is read on purpose

TASKFILE=${TASKFILE:-Taskfile.yml}
strip() { sed 's/\x1b\[[0-9;]*m//g'; }

tmp=$(mktemp -d) || exit 1
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/dir with space"
chosen="$tmp/chosen.yaml"   # no space: priority cells
parent="$tmp/parent.yaml"
printf 'http: [unterminated\n' >"$chosen"
printf 'http: [unterminated\n' >"$parent"
# The overlay a base cell hands over (valid, so only the base is on trial), and the files an overlay cell uses: a valid base, and two
# overlays that exist (so `task config` seeds nothing into the checkout) and that Load refuses by naming them.
ovl_ok="$tmp/overlay-ok.yaml"; base_ok="$tmp/base-ok.yaml"
ovl_chosen="$tmp/overlay-chosen.yaml"; ovl_parent="$tmp/overlay-parent.yaml"
printf 'postgres:\n  url: postgres://unused\n' >"$ovl_ok"
printf 'log:\n  level: info\n' >"$base_ok"
printf 'not_a_secret_key: 1\n' >"$ovl_chosen"
printf 'not_a_secret_key: 2\n' >"$ovl_parent"

fail=0 pass=0
# priority entries: "<task> <VAR> [-- args...]"
entries=(
  "run CONFIG"
  "worker CONFIG"
  "poison CONFIG -- list"
  "prune CONFIG -- --older-than 1h --dry-run"
  "migrate CONFIG -- version"
)
for e in "${entries[@]}"; do
  # shellcheck disable=SC2206
  parts=($e)
  name=${parts[0]} var=${parts[1]} rest=("${parts[@]:2}")
  for mode in competing alone; do
    if [ "$mode" = competing ]; then
      capture -2 out task_rc env APP_CONFIG="$parent" task -t "$TASKFILE" "$name" "$var=$chosen" CONFIG_OVERLAY="$ovl_ok" ${rest[@]+"${rest[@]}"} || exit 1   # a task that cannot use the config exits non-zero AFTER saying which file it read: the output is the verdict
    else
      capture -2 out task_rc env -u APP_CONFIG task -t "$TASKFILE" "$name" "$var=$chosen" CONFIG_OVERLAY="$ovl_ok" ${rest[@]+"${rest[@]}"} || exit 1
    fi
    out=$(printf '%s' "$out" | strip) || exit 1
    if ! printf '%s' "$out" | grep -qF "read APP_CONFIG=$chosen"; then
      fail=$((fail + 1)); echo "FAIL: priority: task $name ($mode): did not read $var=$chosen; output:" >&2; printf '%s\n' "$out" | tail -4 >&2
    elif [ "$mode" = competing ] && printf '%s' "$out" | grep -qF "$parent"; then
      fail=$((fail + 1)); echo "FAIL: priority: task $name ($mode): the parent APP_CONFIG reached the binary" >&2
    else
      pass=$((pass + 1))
    fi
  done
done

# overlay: the same entries, the overlay chosen through CONFIG_OVERLAY while the parent environment names another one
for e in "${entries[@]}"; do
  # shellcheck disable=SC2206
  parts=($e)
  name=${parts[0]} rest=("${parts[@]:2}")
  for mode in competing alone; do
    if [ "$mode" = competing ]; then
      capture -2 out task_rc env APP_CONFIG_OVERLAY="$ovl_parent" task -t "$TASKFILE" "$name" CONFIG="$base_ok" CONFIG_OVERLAY="$ovl_chosen" ${rest[@]+"${rest[@]}"} || exit 1
    else
      capture -2 out task_rc env -u APP_CONFIG_OVERLAY task -t "$TASKFILE" "$name" CONFIG="$base_ok" CONFIG_OVERLAY="$ovl_chosen" ${rest[@]+"${rest[@]}"} || exit 1
    fi
    out=$(printf '%s' "$out" | strip) || exit 1
    if ! printf '%s' "$out" | grep -qF "APP_CONFIG_OVERLAY=$ovl_chosen:"; then
      fail=$((fail + 1)); echo "FAIL: overlay: task $name ($mode): did not read CONFIG_OVERLAY=$ovl_chosen; output:" >&2; printf '%s\n' "$out" | tail -4 >&2
    elif [ "$mode" = competing ] && printf '%s' "$out" | grep -qF "$ovl_parent"; then
      fail=$((fail + 1)); echo "FAIL: overlay: task $name ($mode): the parent APP_CONFIG_OVERLAY reached the binary" >&2
    else
      pass=$((pass + 1))
    fi
  done
done

# quoting: the real `task config` entry with a path that has a space
spaced="$tmp/dir with space/local.yaml"
printf 'existing: content\n' >"$spaced"
capture -2 out rc task -t "$TASKFILE" config CONFIG="$spaced" CONFIG_OVERLAY="$ovl_ok" || exit 1
spaced_content=$(cat "$spaced" 2>&1) || { echo "FAIL: quoting: cannot read $spaced after task config: $spaced_content" >&2; exit 1; }
if [ "$rc" = 0 ] && [ "$spaced_content" = 'existing: content' ]; then pass=$((pass + 1)); else
  fail=$((fail + 1)); echo "FAIL: quoting: task config on an existing file with a space: exit $rc, content [$spaced_content]" >&2; printf '%s\n' "$out" | strip | tail -3 >&2
fi
rm -f "$spaced"
capture -2 out rc task -t "$TASKFILE" config CONFIG="$spaced" CONFIG_OVERLAY="$ovl_ok" || exit 1
if [ "$rc" = 0 ] && cmp -s "$spaced" configs/config.example.yaml; then pass=$((pass + 1)); else
  fail=$((fail + 1)); echo "FAIL: quoting: task config on a missing file with a space: exit $rc, seeded=$([ -f "$spaced" ] && echo yes || echo no)" >&2; printf '%s\n' "$out" | strip | tail -3 >&2
fi

# quoting, overlay: the same two cells for CONFIG_OVERLAY (the base is an existing file, so only the overlay is on trial)
spaced_ovl="$tmp/dir with space/local.secrets.yaml"
printf 'existing: content\n' >"$spaced_ovl"
capture -2 out rc task -t "$TASKFILE" config CONFIG="$base_ok" CONFIG_OVERLAY="$spaced_ovl" || exit 1
spaced_content=$(cat "$spaced_ovl" 2>&1) || { echo "FAIL: quoting: cannot read $spaced_ovl after task config: $spaced_content" >&2; exit 1; }
if [ "$rc" = 0 ] && [ "$spaced_content" = 'existing: content' ]; then pass=$((pass + 1)); else
  fail=$((fail + 1)); echo "FAIL: quoting: task config on an existing overlay with a space: exit $rc, content [$spaced_content]" >&2; printf '%s\n' "$out" | strip | tail -3 >&2
fi
rm -f "$spaced_ovl"
capture -2 out rc task -t "$TASKFILE" config CONFIG="$base_ok" CONFIG_OVERLAY="$spaced_ovl" || exit 1
if [ "$rc" = 0 ] && cmp -s "$spaced_ovl" configs/secrets.example.yaml; then pass=$((pass + 1)); else
  fail=$((fail + 1)); echo "FAIL: quoting: task config on a missing overlay with a space: exit $rc, seeded=$([ -f "$spaced_ovl" ] && echo yes || echo no)" >&2; printf '%s\n' "$out" | strip | tail -3 >&2
fi

echo "scripts/task-config-test.sh ($TASKFILE): $pass passed, $fail failed"
[ "$fail" = 0 ]
