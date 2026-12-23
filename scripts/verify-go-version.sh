#!/usr/bin/env bash
set -euo pipefail

# The published image is built by the Dockerfile's golang stage, so CI has to
# test with that same Go release. This check finds it and, in GitHub Actions,
# passes it to setup-go as the step output "version". Every golang image the
# Dockerfile uses must name one release, and it must not be older than the one
# go.mod asks for (the higher of its go directive and toolchain line).
# It may be newer: Dependabot moves the Dockerfile on its own, and a Go security
# release has to be able to pass CI without a second, manual change to go.mod.
#
# This is not a Dockerfile parser, so it fails closed: anything it cannot
# classify with certainty is rejected rather than skipped.
#   - Parser directives other than the official frontend, check, and the
#     default escape character can change how the file parses.
#   - An image operand containing $, a quote or a backslash is rewritten by
#     BuildKit's shell lexer (variables, quoting, escapes) before it is used.
#   - Any reference whose repository's last path component is golang is a Go
#     image, whatever its registry, and needs a literal MAJOR.MINOR.PATCH tag
#     and no digest: BuildKit resolves a digest even when it names a different
#     release than the tag beside it.
#   - Any other mention of golang in an instruction (a heredoc body, a quoted
#     or unusual flag, a shell argument) is rejected, because it may be an
#     image reference this check does not recognise.
# Image operands are the FROM operand after its --flags, and every --from= or
# --mount from= value. Earlier stage names are not images. Backslash
# continuations are joined exactly as Docker joins them, dropping the blank and
# comment lines it ignores inside them. Quotes around tokens are removed, and a
# leading BOM is stripped.

dockerfile=${1:-Dockerfile}
gomod=${2:-go.mod}

# One line per golang image: its version, or "!<reason> <detail>".
builder_versions="$(
  LC_ALL=C awk '
    function unquote(s) {
      gsub(/^["\047]+|["\047]+$/, "", s)
      return s
    }
    # Prints the version of a golang image reference, a rejection, or nothing
    # when the reference is a stage name or some other image. Returns 1 when
    # the reference was accounted for as a stage or golang image.
    function classify(ref,    name, tag, repo) {
      ref = unquote(ref)
      if (ref == "") return 0
      if (tolower(ref) in stage) return 1
      # BuildKit runs image operands through its shell lexer, which expands
      # variables and removes quotes and escapes, so any of these characters
      # can turn a harmless-looking token into a golang reference.
      if (ref ~ /[$"\047\\]/) { print "!variable " ref; return 1 }
      name = ref
      if (index(name, "@") > 0) { digest = 1; sub(/@.*/, "", name) } else digest = 0
      tag = ""
      if (match(name, /:[^:\/]*$/)) {
        tag = substr(name, RSTART + 1)
        name = substr(name, 1, RSTART - 1)
      }
      repo = name
      sub(/^.*\//, "", repo)
      if (tolower(repo) != "golang") return 0
      if (digest) { print "!digest " ref; return 1 }
      sub(/-.*/, "", tag)
      if (tag ~ /^[0-9]+\.[0-9]+\.[0-9]+$/) print tag
      else print "!unversioned " ref
      return 1
    }
    NR == 1 { sub(/^\357\273\277/, "") }
    !instructions && /^[[:space:]]*#/ {
      if (match(tolower($0), /^[[:space:]]*#[[:space:]]*[a-z]+[[:space:]]*=/)) {
        key = tolower(substr($0, RSTART, RLENGTH))
        gsub(/[#=[:space:]]/, "", key)
        value = substr($0, RSTART + RLENGTH)
        gsub(/^[[:space:]]+|[[:space:]]+$/, "", value)
        if (key == "check") next
        if (key == "escape" && value == "\\") next
        if (key == "syntax" && value ~ /^(docker\.io\/)?docker\/dockerfile(:[0-9][0-9.]*)?(@sha256:[0-9a-f]+)?$/) next
        print "!directive " $0
        exit
      }
      next
    }
    /^[[:space:]]*(#|$)/ { next }
    {
      instructions = 1
      line = $0
      while (line ~ /\\[[:space:]]*$/) {
        sub(/\\[[:space:]]*$/, "", line)
        while ((more = getline continuation) > 0 && continuation ~ /^[[:space:]]*(#|$)/) {}
        if (more <= 0) break
        # Docker joins continued lines directly, without adding whitespace,
        # so a backslash can split a single token across lines.
        line = line continuation
      }
      n = split(line, raw, /[[:space:]]+/)
      split("", token)
      split("", accounted)
      count = 0
      for (i = 1; i <= n; i++) if (raw[i] != "") token[++count] = raw[i]
      keyword = 1
      if (toupper(token[1]) == "ONBUILD") keyword = 2
      if (toupper(token[keyword]) == "FROM") {
        for (i = keyword + 1; i <= count && unquote(token[i]) ~ /^--/; i++) {}
        if (i > count) {
          print "!missing-image " line
        } else {
          accounted[i] = classify(token[i])
          if (i + 2 <= count && toupper(unquote(token[i + 1])) == "AS") {
            stage[tolower(unquote(token[i + 2]))] = 1
            accounted[i + 2] = 1
          }
        }
      }
      for (i = keyword + 1; i <= count; i++) {
        t = unquote(token[i])
        if (t !~ /^--/) break
        if (t ~ /^--from=/) {
          accounted[i] = classify(substr(t, 8))
        } else if (t ~ /^--mount=/) {
          m = split(substr(t, 9), option, ",")
          for (j = 1; j <= m; j++) {
            o = unquote(option[j])
            if (o ~ /^from=/) accounted[i] = classify(substr(o, 6))
          }
        }
      }
      for (i = 1; i <= count; i++) {
        if (!accounted[i] && tolower(token[i]) ~ /golang/) print "!unrecognised " line
      }
    }
  ' "$dockerfile"
)"
# Go refuses to build when it is older than the go directive, even if the
# toolchain line names a lower release, so the higher of the two counts. It must
# be an exact MAJOR.MINOR.PATCH, because a bare MAJOR.MINOR lets setup-go pick
# whichever patch release is newest.
go_version="$(awk '$1 == "go" { print $2; exit }' "$gomod")"
toolchain_version="$(awk '$1 == "toolchain" { sub(/^go/, "", $2); print $2; exit }' "$gomod")"
toolchain_source="toolchain line"
newest="$(printf '%s\n%s\n' "$go_version" "$toolchain_version" | sort -V | tail -n1)"
if [[ "$newest" == "$go_version" ]]; then
  toolchain_version=$go_version
  toolchain_source="go directive"
fi

if [[ ! "$toolchain_version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "$gomod must select an exact Go release (MAJOR.MINOR.PATCH in the higher of its go directive and toolchain line), found $toolchain_source: ${toolchain_version:-<none>}" >&2
  exit 1
fi
if [[ -z "$builder_versions" ]]; then
  echo "$dockerfile has no golang build stage" >&2
  exit 1
fi

status=0
builder=''
while IFS= read -r builder_version; do
  case "$builder_version" in
    '!directive '*)
      echo "$dockerfile uses a parser directive this check cannot follow: ${builder_version#!directive }" >&2
      status=1
      ;;
    '!variable '*)
      echo "$dockerfile must name images literally, without variables, inner quotes or escapes: ${builder_version#!variable }" >&2
      status=1
      ;;
    '!unversioned '*)
      echo "$dockerfile must build from a literal golang:MAJOR.MINOR.PATCH image, found: ${builder_version#!unversioned }" >&2
      status=1
      ;;
    '!digest '*)
      echo "$dockerfile must pin golang images by tag only; a digest can name a different Go release than its tag: ${builder_version#!digest }" >&2
      status=1
      ;;
    '!unrecognised '*)
      echo "$dockerfile mentions golang in an instruction this check cannot verify: ${builder_version#!unrecognised }" >&2
      status=1
      ;;
    '!missing-image '*)
      echo "$dockerfile has a FROM instruction without an image: ${builder_version#!missing-image }" >&2
      status=1
      ;;
    *)
      if [[ -n "$builder" && "$builder_version" != "$builder" ]]; then
        echo "$dockerfile builds with both Go $builder and Go $builder_version; use one release" >&2
        status=1
      fi
      builder=$builder_version
      # Compare in a plain assignment: inside a condition a failing sort would
      # be ignored.
      newest="$(printf '%s\n%s\n' "$builder_version" "$toolchain_version" | sort -V | tail -n1)"
      if [[ "$newest" != "$builder_version" ]]; then
        echo "$dockerfile builds with Go $builder_version, but $gomod needs at least $toolchain_version ($toolchain_source)." >&2
        echo "Move the golang image in $dockerfile to $toolchain_version or newer." >&2
        status=1
      fi
      ;;
  esac
done <<< "$builder_versions"
if (( status != 0 )); then
  exit "$status"
fi

if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
  echo "version=$builder" >> "$GITHUB_OUTPUT"
fi
echo "$dockerfile builds with Go $builder; $gomod needs at least $toolchain_version"
