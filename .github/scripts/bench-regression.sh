#!/bin/bash
# Compare the benchmarks of HEAD against a base ref and fail on a regression.
#
# Usage: bench-regression.sh BASE_REF
#
# The base is checked out into a temporary worktree. Both trees run every
# benchmark BENCH_COUNT times in interleaved rounds, and benchstat compares
# the pooled samples. A benchmark fails the run when
# benchstat reports a statistically significant increase in sec/op or
# allocs/op larger than the corresponding threshold. Timing increases must
# also reproduce in a fresh run of the flagged benchmarks. A flagged
# benchmark must be re-measured on both sides. Benchmarks measured on only
# one side in the initial pass never fail the run.
#
# Environment:
#   BENCH_THRESHOLD  allowed significant increase in allocs/op, percent (default 20).
#                    If set, also overrides the default time threshold.
#   BENCH_TIME_THRESHOLD  allowed significant increase in sec/op, percent
#                         (default 20, or BENCH_THRESHOLD if set)
#   BENCH_COUNT      runs per benchmark (minimum 6, default 8)
#   BENCH_TIME       -benchtime per run (default 300ms)
#   BENCH_REPORT     also write the benchstat report to this file
set -euo pipefail

base_ref=${1:?usage: bench-regression.sh BASE_REF}
threshold=${BENCH_THRESHOLD:-20}
time_threshold=${BENCH_TIME_THRESHOLD:-$threshold}
count=${BENCH_COUNT:-8}
benchtime=${BENCH_TIME:-300ms}

if [[ ! $count =~ ^([6-9]|[1-9][0-9]+)$ ]] || [[ $(( count )) != "$count" ]]; then
    echo "BENCH_COUNT must be an integer of at least 6 (got $count)." >&2
    exit 1
fi

repo_dir=$(git rev-parse --show-toplevel)
csv_check="$repo_dir/.github/scripts/bench-regression.py"
work=$(mktemp -d)
cleanup() {
    git -C "$repo_dir" worktree remove --force "$work/base" >/dev/null 2>&1 || true
    rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Run go test and append the lines benchstat consumes to the pooled sample file.
sample() {
    local dir=$1 out=$2 samples=$3 pattern=$4
    shift 4
    if ! go -C "$dir" test -json -run='^$' -bench="$pattern" -benchmem -count="$samples" -benchtime="$benchtime" "$@" >"$out.raw" 2>"$out.stderr"; then
        cat "$out.raw" "$out.stderr" >&2
        return 1
    fi
    cat "$out.stderr" >&2
    python3 "$csv_check" samples "$out.names" <"$out.raw" >"$out.filtered"
    cat "$out.filtered" >>"$out"
}

# Enumerate tracked modules per tree. Testdata modules are generator fixtures.
list_modules() {
    local tree=$1 side=$2
    local m
    git -C "$tree" ls-files -z -- go.mod '*/go.mod' |
        while IFS= read -r -d '' m; do
            case $m in
                devtools/*|testdata/*|*/testdata/*) continue ;;
            esac
            printf '%s\n' "$m" >&2
            printf '%s\0' "$m"
        done >"$work/$side-modules.list"
}

# For confirmation, run each group of siblings in the module where its
# package was measured on this side.
run_benchmarks() {
    local tree=$1 side=$2 out=$3 samples=$4 phase=$5
    local m module packages package pattern
    while IFS= read -r -d '' m; do
        module=${m%go.mod}
        packages="$work/$side-modules/$m/packages"
        if [[ $phase == initial ]]; then
            sample "$tree/$module" "$out" "$samples" . ./...
            mkdir -p "${packages%/*}"
            sed -n 's/^pkg: //p' "$out.filtered" >>"$packages"
            LC_ALL=C sort -u -o "$packages" "$packages"
        else
            while IFS=$'\t' read -r package pattern; do
                if grep -Fxq -- "$package" "$packages"; then
                    # Skip descendants of every sibling matched by the pattern.
                    sample "$tree/$module" "$out" "$samples" "$pattern" -skip="$pattern/.*" "$package"
                fi
            done <"$work/confirmation-plan"
        fi
    done <"$work/$side-modules.list"
}

collect_side() {
    local output=$1 phase=$2 side=$3 samples=$4 tree=$repo_dir
    if [[ $side == base ]]; then
        tree=$work/base
    fi
    echo "Running $samples benchmark samples ($side) ..."
    run_benchmarks "$tree" "$side" "$output/$side.txt" "$samples" "$phase"
}

collect_samples() {
    local output=$1 phase=$2
    local half=$(( count / 2 )) edge=$(( count / 4 ))
    mkdir -p "$output"
    : >"$output/base.txt"
    : >"$output/head.txt"
    : >"$output/base.txt.names"
    : >"$output/head.txt.names"
    # At the default count, two ABBA rounds give base(2), head(4),
    # base(4), head(4), base(2). Group adjacent samples on the same side
    # into one go test invocation to avoid repeating build and test setup.
    collect_side "$output" "$phase" base "$edge"
    collect_side "$output" "$phase" head "$(( count - half ))"
    collect_side "$output" "$phase" base "$(( count - 2 * edge ))"
    collect_side "$output" "$phase" head "$half"
    collect_side "$output" "$phase" base "$edge"
}

report_samples() {
    local output=$1
    local status=0
    "$work/benchstat" -alpha 0.01 "base=$output/base.txt" "head=$output/head.txt" 2>"$output/benchstat.stderr" |
        tee -a "$work/report.txt" || status=$?
    # Text mode writes input syntax errors to stderr but can still exit zero.
    if [[ -s "$output/benchstat.stderr" ]]; then
        { echo "ERROR benchstat could not read the benchmark samples cleanly"; cat "$output/benchstat.stderr"; } |
            tee -a "$work/report.txt" >&2
        status=1
    fi
    if [[ -n "${BENCH_REPORT:-}" ]]; then
        cp "$work/report.txt" "$BENCH_REPORT"
    fi
    if (( status != 0 )); then
        return "$status"
    fi
    "$work/benchstat" -alpha 0.01 -format csv "base=$output/base.txt" "head=$output/head.txt" >"$output/report.csv"
}

git -C "$repo_dir" worktree add --detach "$work/base" "$base_ref" >/dev/null
echo "Benchmark modules on base:" >&2
list_modules "$work/base" base
echo "Benchmark modules on head:" >&2
list_modules "$repo_dir" head
go -C "$repo_dir/devtools" build -o "$work/benchstat" golang.org/x/perf/cmd/benchstat
collect_samples "$work" initial
report_samples "$work"

python3 "$csv_check" "$threshold" "$time_threshold" "$work/report.csv" plan \
    "$work/base.txt.names" "$work/head.txt.names" >"$work/confirmation-plan"
confirmation=
if [[ -s "$work/confirmation-plan" ]]; then
    printf '\nConfirming timing regressions for the following packages and patterns\n' | tee -a "$work/report.txt"
    tee -a "$work/report.txt" <"$work/confirmation-plan"
    collect_samples "$work/confirmation" confirmation
    report_samples "$work/confirmation"
    confirmation="$work/confirmation/report.csv"
fi

python3 "$csv_check" "$threshold" "$time_threshold" "$work/report.csv" check "$confirmation"
echo "No benchmark regressed by more than ${time_threshold}% in sec/op or ${threshold}% in allocs/op."
