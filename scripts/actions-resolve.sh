#!/usr/bin/env bash
# Every `uses: owner/repo[/path]@ref` in .github must resolve on GitHub — a tag, a branch or a
# commit. actionlint checks the YAML, not the remote: `sigstore/cosign-installer@v4` passed every
# PR check and broke the first release on main (#115): a PR's CI does not run the PR's changes to
# release.yml before they are merged (release.yml's header).
# ci.yml's actions-resolve job runs this when scripts/ci-changes.sh sets run_actions_resolve (.github/,
# Taskfile.yml or scripts/ changed, or CI_ALL); locally: scripts/actions-resolve.sh (needs gh).
set -euo pipefail
_lib=${BASH_SOURCE[0]%/*}; [ "$_lib" != "${BASH_SOURCE[0]}" ] || _lib=.   # this script's own directory, whatever the cwd (parameter expansion only)
. "$_lib/best-effort.sh" || { echo "actions-resolve: cannot load $_lib/best-effort.sh (capture)" >&2; exit 2; }   # capture: the status of a command next to what it printed
self_dir=${0%/*}; [ "$self_dir" != "$0" ] || self_dir=.   # dirname without a $(…)
cd "$self_dir/.." || exit 1
fail=0
# the list first, then the loop: `done < <(…)` would not see grep / sed / sort dying (#465); no `uses:` at all is not a pass
list_uses() {   # the YAML key only, not prose mentioning `uses:`
  grep -rhE '^[[:space:]]*-?[[:space:]]*uses:[[:space:]]*[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+@' .github \
    | sed -E 's/^[[:space:]]*-?[[:space:]]*uses:[[:space:]]*//; s/[[:space:]#].*$//' | sort -u
}
capture uses rc list_uses || exit 1
[ "$rc" = 0 ] || { echo "actions-resolve: listing the uses: lines exited $rc" >&2; exit 2; }
[ -n "$uses" ] || { echo "actions-resolve: no uses: line found under .github" >&2; exit 2; }
# resolves <api path>: true when gh api reads it; otherwise gh's own message is kept in $errs, shown only if no lookup succeeds
resolves() {
  local out out_rc
  capture -2 out out_rc gh api "$1" --silent || exit 1
  [ "$out_rc" = 0 ] || { errs+="      gh api $1 (exit $out_rc): $out"$'\n'; return 1; }
}
while IFS= read -r use; do
  repo=${use%%@*}; ref=${use##*@}
  repo=$(printf '%s' "$repo" | cut -d/ -f1,2) || exit $?   # owner/repo/sub/path → owner/repo
  errs=""
  if resolves "repos/$repo/git/ref/tags/$ref" \
    || resolves "repos/$repo/git/ref/heads/$ref" \
    || { [[ $ref =~ ^[0-9a-f]{40}$ ]] && resolves "repos/$repo/git/commits/$ref"; }; then
    echo "ok    $use"
  else
    echo "UNRESOLVED $use (every lookup of $ref in $repo failed)"; fail=1
    printf '%s' "$errs"
  fi
done <<<"$uses"
exit $fail
