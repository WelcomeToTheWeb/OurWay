#!/usr/bin/env bash
#
# 2.2-0 — coverage ratchet.
#
# Measures total statement coverage for the two Go modules and refuses a
# decrease below the recorded baseline (coverage.baseline.json). The number is
# committed on purpose: coverage is only useful as a trend you cannot silently
# undo, and the release gate (docs/roadmap-2.x.md) says the harness must be able
# to fail a change.
#
#   scripts/coverage.sh              check against the baseline (gate)
#   scripts/coverage.sh --record    write the current numbers into the baseline
#
# Raising the baseline is the expected direction: when you add tests, run
# --record and commit the new file with the change that earned it.
#
# COVERAGE_GO_TEST_ARGS is appended to `go test` (e.g. -skip TestCollectorManager|TestDiskCollector
# in a container with no real disk partitions, where that test cannot pass). The
# gate runs without it — and skipping a package that way lowers the measured
# number, so an agent figure below baseline in a container is expected, not a
# finding.
#
# Record on the machine the gate runs on, or record CI's number: a dev box can
# read higher than the runner for reasons that are not the change under test. Two
# measured cases, both worth 0.1 point. `--record` here said agent 39.00 while CI
# read 38.90, because TestInputCapabilityReportsMissingTooling skips where xdotool
# is absent, and ubuntu-latest has no xdotool; skipping just that test here
# reproduces 38.90 exactly. And a server figure can be a memory of a different
# machine — see `-count=1` below. A floor above what the gate measures is not a
# floor, it is a red check on someone else's pull request.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

MODE="${1:---check}"
BASELINE="coverage.baseline.json"
TMP=$(mktemp -d)
trap "rm -rf \"$TMP\"" EXIT

if [ ! -f "$BASELINE" ]; then
  echo "coverage: missing $BASELINE — run scripts/coverage.sh --record once, then commit it" >&2
  exit 1
fi

measure() { # $1 = module directory
  local dir="$1" profile log
  local -a extra=()
  if [ -n "${COVERAGE_GO_TEST_ARGS:-}" ]; then
    # Word-split, quoted on use: a -skip regex containing "|" must survive as
    # one argument, which an unquoted expansion does not guarantee.
    read -r -a extra <<<"$COVERAGE_GO_TEST_ARGS"
  fi
  profile="$(pwd)/.coverage-$(basename "$dir").out"
  # Inside the Go container the repo is mounted at /work, so that is the path
  # the container's `go test` must be given. Touching it here keeps the path
  # owned by this user, which is what the host-side run writes to.
  : > "$profile"
  container_profile="/work/.coverage-$(basename "$dir").out"
  # No Go toolchain in this container: run the same command inside a Go
  # container. `go tool cover` runs there too, because the profile's package
  # paths resolve against the module.
  run_go() { # $@ = go subcommand and args, run from the module directory
    if command -v go >/dev/null 2>&1; then
      ( cd "$dir" && go "$@" )
    else
      # The host path means nothing inside the container: translate it, bare or
      # behind a `-coverprofile=` / `-func=` flag.
      local cargs=() a value flag
      for a in "$@"; do
        value="${a#*=}"
        flag="${a%=*}"
        if [ "$a" = "$profile" ]; then
          a="$container_profile"
        elif [ "$value" != "$a" ] && [ "$value" = "$profile" ]; then
          a="$flag=$container_profile"
        fi
        cargs+=("$a")
      done
      docker run --rm -v "$(git rev-parse --show-toplevel)":/work -v go-mod:/go/pkg/mod \
        -w "/work/$dir" -e GOFLAGS=-buildvcs=false -e HOME=/tmp \
        "${GO_IMAGE:-golang:1.26}" go "${cargs[@]}"
    fi
  }
  log="$TMP/$(basename "$dir").log"
  # `-count=1` is load-bearing, not hygiene. Without it `go test` replays cached
  # results, and a replayed result carries the coverage profile of the run that
  # was cached — including external services that test probed at the time. It
  # cost a release to learn this: a `--record` on this branch read server 56.5 %,
  # CI read 56.40 %, and the 0.1 point was `server/cache/redis.go` alone —
  # `redis_test.go` skips when nothing answers on :6379, and the profile in the
  # cache had been measured while a local Redis was still up. Neither the sources
  # nor the flags had changed since, so the cache looked valid and reported a
  # machine that no longer exists. The number a ratchet compares against has to
  # come from a run, not from a memory. `CONTRIBUTING.md` asks for `--record` in
  # the commit that earns it, i.e. on a dev box, which is exactly where a stale
  # profile survives. CI already measures fresh — its coverage step follows a
  # `-race` run, a different cache key — so this costs the gate nothing and costs
  # a dev box one cold run.
  if ! run_go test -count=1 -coverprofile="$profile" ${extra[@]+"${extra[@]}"} ./... >"$log" 2>&1; then
    echo "coverage: tests failed in $dir — fix the tests before measuring coverage" >&2
    # `go test` writes a failing package's summary at the end of that package's
    # own output, and a chatty package writes hundreds of lines of its own log
    # after the failure. A tail of the server run therefore said
    #
    #	FAIL	ourway/server/ws	0.609s
    #
    # and nothing else useful — twice — because a `--- FAIL: <name>` printed
    # 290 lines earlier was never in the last 30 lines. Name the failures where
    # ever they are, then show the first one with the context around it.
    echo "coverage: what failed in $dir:" >&2
    grep -E '^(--- )?FAIL|panic: |DATA RACE|test timed out|^# ' "$log" >&2 || true
    first=$(grep -m1 -n '^--- FAIL' "$log" | cut -d: -f1 || true)
    if [ -n "${first:-}" ]; then
      echo "coverage: the first failure, with its context:" >&2
      sed -n "${first},$((first + 40))p" "$log" >&2
    else
      echo "coverage: no test failure line — the last 30 lines instead:" >&2
      tail -30 "$log" >&2
    fi
    exit 1
  fi
  # go tool cover resolves package paths against the module, so it must run there.
  run_go tool cover -func="$profile" | awk '/^total:/ { print $3 }' | tr -d '%'
}

SERVER=$(measure server)
AGENT=$(measure agent)

python3 - "$BASELINE" "$SERVER" "$AGENT" "$MODE" <<'PY'
import json, sys, os

baseline_path, server, agent, mode = sys.argv[1], float(sys.argv[2]), float(sys.argv[3]), sys.argv[4]
measured = {"server": server, "agent": agent}

if mode == "--record":
    with open(baseline_path, "w") as fh:
        json.dump({k: round(v, 2) for k, v in sorted(measured.items())}, fh, indent=2, sort_keys=True)
        fh.write("\n")
    print(f"coverage: baseline recorded — server {server:.2f}%, agent {agent:.2f}%")
    print("coverage: commit coverage.baseline.json with the change that earned it")
    sys.exit(0)

baseline = json.load(open(baseline_path))
failed = False
for module, value in sorted(measured.items()):
    floor = baseline.get(module)
    if floor is None:
        print(f"coverage: {module} has no baseline entry — run --record")
        failed = True
        continue
    status = "ok" if value >= floor else "BELOW BASELINE"
    print(f"coverage: {module:6} {value:5.2f}%  (baseline {floor:.2f}%)  {status}")
    if value < floor:
        failed = True

if failed:
    print()
    print("Coverage dropped below the recorded baseline. Coverage is a floor, not a")
    print("suggestion: add the test that covers the code you changed. If a package")
    print("genuinely moved out of the tested set (code deleted, moved behind a build")
    print("tag), say so in the commit message and adjust coverage.baseline.json there.")
    sys.exit(1)
PY
