#!/usr/bin/env bash
set -euo pipefail

# Regression cases for scripts/verify-go-version.sh. Each case writes a
# Dockerfile, and optionally its own go.mod, and asserts pass or fail. The
# cases are self-contained fixtures: the repository's real Dockerfile and
# go.mod are checked by running verify-go-version.sh itself, so a Go bump never
# requires editing this file.

# CI runs this in the step whose output names the real release. Keep the
# fixtures' versions out of it.
unset GITHUB_OUTPUT

script="$(cd "$(dirname "$0")" && pwd)/verify-go-version.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
printf 'module example.invalid/test\n\ngo 1.27.0\n\ntoolchain go1.27.2\n' > "$work/go.mod"

failures=0
check() {
  local expected=$1 name=$2 dockerfile=$3 gomod=${4:-$work/go.mod} actual=pass
  printf '%s\n' "$dockerfile" > "$work/Dockerfile"
  if ! "$script" "$work/Dockerfile" "$gomod" >/dev/null 2>&1; then
    actual=fail
  fi
  if [[ "$actual" != "$expected" ]]; then
    echo "FAIL $name: expected $expected, got $actual" >&2
    failures=$((failures + 1))
  fi
}

# go.mod variants: the higher of the go directive and the toolchain line counts,
# and it must name an exact release.
gomod_case() { printf 'module example.invalid/test\n\n%s\n' "$2" > "$work/$1.mod"; echo "$work/$1.mod"; }
check pass go-directive-only 'FROM golang:1.27.3-alpine AS build' "$(gomod_case go-only 'go 1.27.3')"
check fail go-directive-only-mismatch 'FROM golang:1.27.2-alpine AS build' "$(gomod_case go-only-mismatch 'go 1.27.3')"
check fail go-directive-minor-only 'FROM golang:1.27.3-alpine AS build' "$(gomod_case go-minor 'go 1.27')"
check pass toolchain-wins-over-go $'FROM golang:1.27.3-alpine AS build' "$(gomod_case toolchain-wins $'go 1.27.0\n\ntoolchain go1.27.3')"
check fail toolchain-wins-mismatch 'FROM golang:1.27.0-alpine AS build' "$(gomod_case toolchain-wins-mismatch $'go 1.27.0\n\ntoolchain go1.27.3')"
check fail go-above-toolchain 'FROM golang:1.27.5-alpine AS build' "$(gomod_case go-above $'go 1.27.6\n\ntoolchain go1.27.4')"
check pass go-above-toolchain-matching 'FROM golang:1.27.6-alpine AS build' "$(gomod_case go-above-matching $'go 1.27.6\n\ntoolchain go1.27.4')"
check fail go-above-toolchain-two-digits 'FROM golang:1.27.9-alpine AS build' "$(gomod_case go-above-two-digits $'go 1.27.10\n\ntoolchain go1.27.9')"
check pass go-minor-below-toolchain 'FROM golang:1.27.4-alpine AS build' "$(gomod_case go-minor-below $'go 1.27\n\ntoolchain go1.27.4')"
check fail go-minor-above-toolchain 'FROM golang:1.28.0-alpine AS build' "$(gomod_case go-minor-above $'go 1.28\n\ntoolchain go1.27.4')"
check fail toolchain-default 'FROM golang:1.27.3-alpine AS build' "$(gomod_case toolchain-default $'go 1.27.3\n\ntoolchain default')"
check fail no-go-version 'FROM golang:1.27.3-alpine AS build' "$(gomod_case none '')"
check pass platform-flag-and-stage 'FROM --platform=$BUILDPLATFORM golang:1.27.2-alpine AS build'
check fail digest-pinned-rejected 'FROM golang:1.27.2-alpine@sha256:f92b6ef800e499660581efdabdf25d9d817a9d124eaf900924f0504e7e27e12d AS build'
check pass lowercase 'from golang:1.27.2-alpine as build'
check pass fully-qualified 'FROM docker.io/library/golang:1.27.2 AS build'
check pass two-matching-stages $'FROM golang:1.27.2-alpine AS tools\nFROM golang:1.27.2-alpine AS build'
check pass newer-builder 'FROM golang:1.27.3-alpine AS build'
check pass newer-builder-two-digits 'FROM golang:1.27.10-alpine AS build'
check pass newer-minor-builder 'FROM golang:1.28.0-alpine AS build'
check fail older-builder 'FROM golang:1.27.1-alpine AS build'
check fail newer-builders-disagree $'FROM golang:1.27.4-alpine AS tools\nFROM golang:1.27.3-alpine AS build'
check fail arg-interpolated $'ARG GO_VERSION=1.27.2\nFROM golang:${GO_VERSION}-alpine AS build'
check fail floating-minor 'FROM golang:1.27-alpine AS build'
check fail untagged 'FROM golang AS build'
check fail second-stage-mismatch $'FROM golang:1.27.2-alpine AS tools\nFROM golang:1.27.1-alpine AS build'
check fail no-golang-stage 'FROM alpine:3.22'
check fail golang-only-in-flag-value 'FROM --platform=golang:1.27.2 alpine:3.22 AS build'
check pass continued-from $'FROM --platform=$BUILDPLATFORM \\\n  golang:1.27.2-alpine AS build'
check fail continued-second-stage-mismatch $'FROM golang:1.27.2-alpine AS tools\nFROM --platform=$BUILDPLATFORM \\\n  golang:1.27.1-alpine AS build'
check fail continued-with-comment-line $'FROM golang:1.27.2-alpine AS tools\nFROM \\\n# note\n  golang:1.27.1-alpine AS build'
check pass copy-from-stage $'FROM golang:1.27.2-alpine AS build\nFROM alpine:3.22\nCOPY --from=build /out /out'
check fail copy-from-external-golang $'FROM golang:1.27.2-alpine AS decoy\nFROM alpine:3.22 AS build\nCOPY --from=golang:1.27.1-alpine /usr/local/go /usr/local/go'
check fail mount-from-external-golang $'FROM golang:1.27.2-alpine AS decoy\nFROM alpine:3.22 AS build\nRUN --mount=type=bind,from=golang:1.27.1-alpine,source=/usr/local/go,target=/go true'
check pass copy-from-matching-golang $'FROM golang:1.27.2-alpine AS build\nFROM alpine:3.22\nCOPY --from=golang:1.27.2-alpine /usr/local/go /usr/local/go'
check fail flags-only-after-golang-stage $'FROM golang:1.27.1-alpine AS old\nFROM golang:1.27.2-alpine AS build\nFROM --platform=linux/amd64'
check fail escape-directive $'# escape=`\nFROM golang:1.27.2-alpine AS build'
check fail escape-directive-mixed-case $'# EsCaPe=`\nFROM golang:1.27.2-alpine AS build'
check fail escape-directive-indented $' # escape=`\nFROM golang:1.27.2-alpine AS build'
check fail syntax-directive $'# syntax=example.invalid/frontend:1\nFROM golang:1.27.2-alpine AS build'
check pass ordinary-leading-comments $'# Multi-stage build.\n# Builder: see go.mod.\nFROM golang:1.27.2-alpine AS build'
check fail quoted-from-mismatch $'FROM golang:1.27.2-alpine AS decoy\nFROM "golang:1.27.1-alpine" AS build'
check fail quoted-copy-from-mismatch $'FROM golang:1.27.2-alpine AS decoy\nFROM alpine:3.22\nCOPY --from="golang:1.27.1-alpine" /usr/local/go /usr/local/go'
check fail quoted-mount-from-mismatch $'FROM golang:1.27.2-alpine AS decoy\nFROM alpine:3.22\nRUN --mount=type=bind,"from=golang:1.27.1-alpine",target=/go true'
check fail empty-continuation-line $'FROM golang:1.27.2-alpine AS decoy\nFROM \\\n\n  golang:1.27.1-alpine AS build'
check fail split-token-continuation $'FROM golang:1.27.2-alpine AS decoy\nFROM gol\\\nang:1.27.1-alpine AS build'
check pass split-token-continuation-matching $'FROM gol\\\nang:1.27.2-alpine AS build'
check fail arg-variable-image $'ARG GO_IMAGE=golang:1.27.1-alpine\nFROM golang:1.27.2-alpine AS decoy\nFROM ${GO_IMAGE} AS build'
check fail inner-quotes-from $'FROM golang:1.27.2-alpine AS decoy\nFROM gol"ang":1.27.1-alpine AS build'
check fail inner-single-quotes-from $'FROM golang:1.27.2-alpine AS decoy\nFROM gol\'ang\':1.27.1-alpine AS build'
check fail inner-escape-from $'FROM golang:1.27.2-alpine AS decoy\nFROM gol\\ang:1.27.1-alpine AS build'
check fail empty-variable-from $'FROM golang:1.27.2-alpine AS decoy\nFROM gol${EMPTY}ang:1.27.1-alpine AS build'
check fail inner-quotes-copy-from $'FROM golang:1.27.2-alpine AS decoy\nFROM alpine:3.22\nCOPY --from=gol"ang":1.27.1-alpine /usr/local/go /usr/local/go'
check fail inner-escape-mount-from $'FROM golang:1.27.2-alpine AS decoy\nFROM alpine:3.22\nRUN --mount=type=bind,from=gol\\ang:1.27.1-alpine,target=/go true'
check pass outer-quotes-only $'FROM "golang:1.27.2-alpine" AS build'
check fail registry-prefixed-mismatch $'FROM golang:1.27.2-alpine AS decoy\nFROM registry-1.docker.io/library/golang:1.27.1-alpine AS build'
check fail registry-port-untagged $'FROM golang:1.27.2-alpine AS decoy\nFROM registry.example:5000/golang AS build'
check pass registry-port-matching $'FROM registry.example:5000/library/golang:1.27.2-alpine AS build'
check fail onbuild-copy-from-mismatch $'FROM golang:1.27.2-alpine AS build\nONBUILD COPY --from=golang:1.27.1 /usr/local/go /usr/local/go'
check pass stage-named-like-image $'FROM golang:1.27.2-alpine AS build\nFROM build AS test'
check fail tag-digest-mismatch 'FROM golang:1.27.2-alpine@sha256:8a5910f31396cd4d89662f56c68b3ae31d374308270a1c3bd96672ee5ed43414 AS build'
check fail bom-hides-first-stage $'\xEF\xBB\xBFFROM golang:1.27.1-alpine AS actual\nFROM golang:1.27.2-alpine AS decoy'
check pass bom-matching $'\xEF\xBB\xBFFROM golang:1.27.2-alpine AS build'
check pass hadolint-comment $'# hadolint ignore=DL3006\nFROM golang:1.27.2-alpine AS build'
check pass syntax-official-frontend $'# syntax=docker/dockerfile:1\nFROM golang:1.27.2-alpine AS build'
check pass syntax-official-spaced $'# syntax = docker/dockerfile:1.7\nFROM golang:1.27.2-alpine AS build'
check pass check-directive $'# check=skip=JSONArgsRecommended\nFROM golang:1.27.2-alpine AS build'
check pass escape-default-backslash $'# escape=\\\nFROM golang:1.27.2-alpine AS build'
check pass stage-named-golang $'FROM golang:1.27.2-alpine AS golang\nFROM alpine:3.22\nCOPY --from=golang /usr/local/go /usr/local/go'
# Deliberate fail-closed limitations: a golang mention the check cannot place.
check fail heredoc-mention $'FROM golang:1.27.2-alpine AS build\nCOPY <<EOF /notes\nFROM golang:1.27.1-alpine\nEOF'
check fail shell-argument-from-flag $'FROM golang:1.27.2-alpine AS build\nRUN echo --from=golang:1.27.1-alpine'
check fail shell-argument-mention $'FROM golang:1.27.2-alpine AS build\nRUN apk add --no-cache golang'

# In GitHub Actions the check hands the builder's release to setup-go.
printf '%s\n' 'FROM golang:1.27.3-alpine AS build' > "$work/Dockerfile"
: > "$work/output"
GITHUB_OUTPUT="$work/output" "$script" "$work/Dockerfile" "$work/go.mod" >/dev/null
if [[ "$(cat "$work/output")" != 'version=1.27.3' ]]; then
  echo "FAIL step output: got $(cat "$work/output")" >&2
  failures=$((failures + 1))
fi

if (( failures != 0 )); then
  echo "$failures verify-go-version case(s) failed" >&2
  exit 1
fi
echo "verify-go-version: all cases passed"
