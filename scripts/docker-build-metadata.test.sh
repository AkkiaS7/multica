#!/usr/bin/env bash
set -euo pipefail

# Keep the full revision reported as the daemon cli_commit aligned across
# Docker, Compose and release inputs. The source checks need no Docker; the
# optional Compose cases exercise real interpolation when the CLI is available.

ROOT_DIR="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

require_fragment() {
  local file=$1 fragment=$2
  grep -Fq -- "$fragment" "$ROOT_DIR/$file" ||
    fail "$file is missing required build metadata: $fragment"
}

require_if_present() {
  local file=$1
  if [[ -f "$ROOT_DIR/$file" ]]; then
    require_fragment "$@"
  fi
}

require_before() {
  local file=$1 first=$2 second=$3 first_line second_line
  first_line=$(grep -nF -m1 -- "$first" "$ROOT_DIR/$file" | cut -d: -f1)
  second_line=$(grep -nF -m1 -- "$second" "$ROOT_DIR/$file" | cut -d: -f1)
  if ((first_line >= second_line)); then
    fail "$file must declare '$first' before using '$second'"
  fi
}

check_compose_build_commit() {
  local label=$1 commit=$2 build_commit=$3 expected=$4
  local config actual

  if ! config=$(
    unset BUILD_COMMIT
    export COMMIT="$commit"
    export JWT_SECRET='test-jwt-secret'
    export MULTICA_VCS_SECRET_KEY='test-vcs-key'
    export MULTICA_PUBLIC_URL='http://localhost:8080'
    if [[ -n "$build_commit" ]]; then
      export BUILD_COMMIT="$build_commit"
    fi
    docker compose \
      --project-directory "$ROOT_DIR" \
      --env-file "$ROOT_DIR/.env.example" \
      -f "$ROOT_DIR/docker-compose.selfhost.yml" \
      -f "$ROOT_DIR/docker-compose.selfhost.build.yml" \
      config
  ); then
    fail "docker compose config failed for $label"
  fi

  actual=$(awk '
    /^[[:space:]]+BUILD_COMMIT:/ {
      value=$2
      gsub(/"/, "", value)
      print value
      exit
    }
  ' <<<"$config")
  [[ "$actual" == "$expected" ]] ||
    fail "Compose $label resolved BUILD_COMMIT='$actual', want '$expected'"
  printf '✓ Compose %s -> %s\n' "$label" "$actual"
}

require_fragment Dockerfile 'ARG VERSION=dev'
require_fragment Dockerfile 'ARG COMMIT=unknown'
require_fragment Dockerfile 'ARG BUILD_COMMIT=$COMMIT'
require_fragment Dockerfile 'ARG DATE=unknown'
require_before Dockerfile 'ARG BUILD_COMMIT=$COMMIT' '-X main.buildCommit=${BUILD_COMMIT}'
require_fragment Dockerfile '-X main.version=${VERSION}'
require_fragment Dockerfile '-X main.commit=${COMMIT}'
require_fragment Dockerfile '-X main.buildCommit=${BUILD_COMMIT}'
require_fragment Dockerfile '-X main.date=${DATE}'

require_if_present docker-compose.selfhost.build.yml 'BUILD_COMMIT: ${BUILD_COMMIT:-${COMMIT:-unknown}}'
require_if_present .github/workflows/release.yml 'BUILD_COMMIT=${{ github.sha }}'

# Reference path that already embeds the full revision.
require_fragment Makefile '-X main.buildCommit=$(BUILD_COMMIT)'

if [[ -f "$ROOT_DIR/.env.example" &&
      -f "$ROOT_DIR/docker-compose.selfhost.yml" &&
      -f "$ROOT_DIR/docker-compose.selfhost.build.yml" ]] &&
   command -v docker >/dev/null 2>&1 &&
   docker compose version >/dev/null 2>&1; then
  check_compose_build_commit \
    'COMMIT-only fallback' \
    'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' \
    '' \
    'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
  check_compose_build_commit \
    'explicit BUILD_COMMIT precedence' \
    'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' \
    'cccccccccccccccccccccccccccccccccccccccc' \
    'cccccccccccccccccccccccccccccccccccccccc'
elif [[ "${REQUIRE_DOCKER_COMPOSE:-0}" == "1" ]]; then
  fail 'docker compose is required for build-commit interpolation checks'
else
  printf '%s\n' '- skipping Compose interpolation cases: docker compose unavailable'
fi

printf '%s\n' '✓ Docker build metadata includes main.buildCommit and full-SHA release inputs'
