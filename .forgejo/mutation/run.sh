#!/usr/bin/env bash
# One-off measurement (SES-382), never merged: mutation-tests one repo's Go packages with
# gremlins. Each mutant is a small break in the code (a flipped condition, a changed
# operator, an inverted loop control); gremlins runs the mutated package's own tests and
# records whether they fail (killed) or still pass (lived). Pinned to two CPUs so the
# cluster runner's other jobs keep their room.
set -uo pipefail
repo=$1
cd "$GITHUB_WORKSPACE/$repo"
out="$GITHUB_WORKSPACE/results"; mkdir -p "$out"
pin() { taskset -c 0,1 "$@"; }

echo "::group::Baseline: go test ./... on Linux"
pin go test -count=1 ./... 2>&1 | tee "$out/$repo-baseline.txt"
base=${PIPESTATUS[0]}
echo "::endgroup::"
if [ "$base" != 0 ]; then
  echo "BASELINE FAILED for $repo: these packages fail on Linux before any mutation:"
  grep -E '^(FAIL|---)' "$out/$repo-baseline.txt" || true
  exit 1
fi

# Every mutator gremlins has, not just its default five.
all="--arithmetic-base --conditionals-boundary --conditionals-negation --increment-decrement \
--invert-assignments --invert-bitwise --invert-bitwise-assignments --invert-logical \
--invert-loop-ctrl --invert-negatives --remove-self-assignments"
start=$(date +%s)
pin gremlins unleash --workers 2 --timeout-coefficient 5 $all --output "$out/$repo.json" . 2>&1 \
  | grep -vE '^\s*$'
echo "gremlins finished for $repo in $(( $(date +%s) - start ))s"

echo "===== $repo: per package (killed = a test noticed the break) ====="
jq -r '
  [.files[] as $f | $f.mutations[] | {pkg: ($f.file_name | split("/") | .[:-1] | join("/") | if . == "" then "." else . end), status}]
  | group_by(.pkg)[]
  | {pkg: .[0].pkg,
     k: (map(select(.status=="KILLED")) | length),
     l: (map(select(.status=="LIVED")) | length),
     n: (map(select(.status=="NOT COVERED")) | length),
     t: (map(select(.status=="TIMED OUT")) | length),
     v: (map(select(.status=="NOT VIABLE")) | length)}
  | "\(.pkg)\tkilled=\(.k)\tlived=\(.l)\tnot_covered=\(.n)\ttimed_out=\(.t)\tnot_viable=\(.v)\tcaught=\(if (.k+.l+.t)>0 then ((.k+.t)*100/(.k+.l+.t)|floor) else "n/a" end)%\tof_all=\(if (.k+.l+.n+.t)>0 then ((.k+.t)*100/(.k+.l+.n+.t)|floor) else "n/a" end)%"
' "$out/$repo.json" | column -t -s $'\t'
echo "===== $repo: totals ====="
jq -r '"mutants=\(.mutants_total) killed=\(.mutants_killed) lived=\(.mutants_lived) not_covered=\(.mutants_not_covered) not_viable=\(.mutants_not_viable) efficacy=\(.test_efficacy) mutant_coverage=\(.mutations_coverage) elapsed=\(.elapsed_time)"' "$out/$repo.json"
echo "===== $repo: every mutant that lived (file:line type) ====="
jq -r '.files[] as $f | $f.mutations[] | select(.status=="LIVED") | "\($f.file_name):\(.line):\(.column) \(.type)"' "$out/$repo.json"
echo "===== $repo: raw JSON ====="
jq -c . "$out/$repo.json"
