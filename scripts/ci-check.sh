#!/usr/bin/env bash
# Proportional repository verification gate for notify-hub:
#   ./scripts/ci-check.sh --docs                 # <0.5s: docs hygiene, shell syntax, secret scan, verify-notes
#   ./scripts/ci-check.sh --pkg ./internal/foo   # 1-2s : zero-else scan + targeted go vet & go test -race
#   ./scripts/ci-check.sh --quick                # full package go vet & go test -race + docs/notes gates
#   ./scripts/ci-check.sh                        # release gate: --quick + multi-arch CGO_ENABLED=0 static builds
set -euo pipefail

ROOT_DIR=$(cd "$(dirname "$0")/.." && pwd)
MODE="full"
PKGS=()
TEMP_BUILD_DIR=""

cleanup() {
  if [ -n "$TEMP_BUILD_DIR" ]; then
    rm -rf -- "$TEMP_BUILD_DIR"
  fi
}
trap cleanup EXIT

case "${1:-}" in
  "")
    MODE="full"
    ;;
  --docs)
    MODE="docs"
    ;;
  --quick)
    MODE="quick"
    ;;
  --pkg)
    shift
    if [ "$#" -eq 0 ]; then
      echo "Usage: $0 [--docs | --quick | --pkg <pkg...>]" >&2
      exit 2
    fi
    MODE="pkg"
    PKGS=("$@")
    ;;
  *)
    echo "Usage: $0 [--docs | --quick | --pkg <pkg...>]" >&2
    exit 2
    ;;
esac

export GOPATH="${GOPATH:-$HOME/.cache/gopath}"
export GOFLAGS="${GOFLAGS:--mod=readonly}"

check_shell_syntax() {
  cd "$ROOT_DIR"
  for s in scripts/*.sh deploy/*.sh; do
    [ -f "$s" ] || continue
    case "$(head -n 1 "$s")" in
      *bash*) bash -n "$s" ;;
      *sh*)   sh -n "$s" ;;
    esac
  done
}

check_docs_hygiene() {
  cd "$ROOT_DIR"
  local subdirs count
  subdirs=$(find docs -mindepth 1 -type d)
  if [ -n "$subdirs" ]; then
    echo "docs hygiene failed: subdirectories forbidden in docs/: $subdirs" >&2
    exit 1
  fi
  count=$(find docs -maxdepth 1 -name '*.md' | wc -l | tr -d ' ')
  if [ "$count" -gt 4 ]; then
    echo "docs hygiene failed: expected <= 4 markdown files in docs/, got $count" >&2
    exit 1
  fi
  if grep -En '^202[0-9]-[0-9]{2}-[0-9]{2}\b' docs/*.md >/dev/null 2>&1; then
    echo "docs hygiene failed: date diary lines are forbidden in evergreen docs" >&2
    exit 1
  fi
}

check_secret_hygiene() {
  cd "$ROOT_DIR"
  local status=0
  git grep -En -e '-----BEGIN [A-Z ]*PRIVATE KEY-----|ou_[0-9a-f]{20,}|[0-9]{8,10}:AA[A-Za-z0-9_-]{33}' -- . ':(exclude)scripts/ci-check.sh' ':(exclude)*_test.go' >/dev/null || status=$?
  if [ "$status" -eq 0 ]; then
    echo "secret hygiene failed: live credential or private key pattern detected in tracked files" >&2
    exit 1
  fi
  if [ "$status" -ne 1 ]; then
    echo "secret hygiene failed: git grep exited with status $status" >&2
    exit "$status"
  fi
}

check_zero_else() {
  cd "$ROOT_DIR"
  python3 -c '
import pathlib, re, sys
bad = []
for p in sorted(pathlib.Path(".").rglob("*.go")):
    text = re.sub(r"//.*|/\*[\s\S]*?\*/|\"(?:\\.|[^\"\\])*\"|`[^`]*`", "", p.read_text())
    if re.search(r"\belse\b", text):
        bad.append(str(p))
if bad:
    print("zero-else gate failed in:", ", ".join(bad), file=sys.stderr)
    sys.exit(1)
'
}

if [ "$MODE" = "docs" ]; then
  check_shell_syntax
  check_docs_hygiene
  check_secret_hygiene
  (cd "$ROOT_DIR" && npm run --silent verify-notes)
  echo "CI_CHECK_DOCS_PASS"
  exit 0
fi

if [ "$MODE" = "pkg" ]; then
  check_zero_else
  cd "$ROOT_DIR"
  go vet "${PKGS[@]}"
  go test -race -count=1 "${PKGS[@]}"
  echo "CI_CHECK_PKG_PASS"
  exit 0
fi

cd "$ROOT_DIR"
if [ "$MODE" = "full" ]; then
  git diff --check
fi
check_shell_syntax
check_docs_hygiene
check_secret_hygiene
npm run --silent verify-notes
check_zero_else
go vet ./...
go test -race -count=1 ./...

if [ "$MODE" = "full" ]; then
  TEMP_BUILD_DIR=$(mktemp -d /tmp/nh-ci-bins.XXXXXX)
  for arch in amd64 arm64; do
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags="-s -w" -o "${TEMP_BUILD_DIR}/notify-hub-linux-${arch}" ./cmd/notify-hub
  done
  echo "CI_CHECK_PASS"
  exit 0
fi

echo "CI_CHECK_QUICK_PASS"
