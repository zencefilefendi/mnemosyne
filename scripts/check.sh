#!/usr/bin/env bash
# Local quality gate, identical to .github/workflows/ci.yml (the repo is
# private on a Free plan, so Actions may not run). Run before every push.
#   scripts/check.sh          full gate
#   FUZZTIME=60s scripts/check.sh   longer fuzzing (default 10s per target)
set -euo pipefail
cd "$(dirname "$0")/.."
step() { printf '\n\033[1m== %s\033[0m\n' "$*"; }

step gofmt
unformatted=$(gofmt -l .)
[ -z "$unformatted" ] || { echo "$unformatted"; exit 1; }

step "go vet";       go vet ./...
step "go test -race"; go test -race -count=1 ./...

step "adapter runtime (node >= 22.18)"
node_bin=node
major=$(node -p 'process.versions.node.split(".")[0]' 2>/dev/null || echo 0)
if [ "$major" -lt 22 ] && command -v fnm >/dev/null; then node_bin="fnm exec --using=$(cat .nvmrc) node"; fi
$node_bin --test internal/adapters/runtime.test.mjs

step "coverage (combined, floor ${COVERAGE_FLOOR:=85.0}%)"
profile=$(mktemp)
go test -count=1 -coverpkg=./internal/... -coverprofile="$profile" ./... >/dev/null
total=$(go tool cover -func="$profile" | awk '/^total:/ {sub(/%/, "", $NF); print $NF}')
rm -f "$profile"
echo "total statement coverage: ${total}%"
awk -v t="$total" -v f="$COVERAGE_FLOOR" 'BEGIN { exit !(t + 0 >= f + 0) }' || { echo "coverage ${total}% is below the ${COVERAGE_FLOOR}% floor"; exit 1; }

step staticcheck;  go run honnef.co/go/tools/cmd/staticcheck@latest ./...
step govulncheck;  go run golang.org/x/vuln/cmd/govulncheck@latest ./...

fuzztime=${FUZZTIME:-10s}
for target in adapters:FuzzNormalize adapters:FuzzCleanGroups cost:FuzzParseCatalog cost:FuzzDecimal store:FuzzEvidenceProjections redact:FuzzJSON redact:FuzzAhoCorasick merkle:FuzzProofs store:FuzzParseFlat store:FuzzDuplicateKeys analysis:FuzzDescribeAndTargets adapters:FuzzGeminiRecording cli:FuzzMCPArgs; do
  step "fuzz ${target#*:} ($fuzztime)"
  go test -run '^$' -fuzz "^${target#*:}\$" -fuzztime "$fuzztime" "./internal/${target%%:*}" | tail -1
done
printf '\n\033[32mall checks passed\033[0m\n'
