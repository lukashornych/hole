#!/usr/bin/env bash
# Points apt at the mirrors from container.aptMirrors through the `mirror+file:` method, so apt
# uses the first mirror and falls over to the next one on its own when a mirror fails.
#
# The list is picked here, not in Hole, because only the build knows the architecture the image
# is really built for. Without `priority:N` apt would shuffle the mirrors, so every line gets one.
# APT_ROOT only exists for the unit test.
set -euo pipefail

root="${APT_ROOT:-}"
arch=$(dpkg --print-architecture)
case "$arch" in
  amd64) list="${APT_MIRRORS_AMD64:-}" ;;
  arm64) list="${APT_MIRRORS_ARM64:-}" ;;
  *) exit 0 ;;
esac

# The URLs are space separated; set -f keeps a `?` or `*` in one from expanding as a glob.
set -f
# shellcheck disable=SC2086
set -- $list
set +f
if [ "$#" -eq 0 ]; then
  exit 0
fi

sources="$root/etc/apt/sources.list.d/ubuntu.sources"
mirror_file=/etc/apt/hole-mirrors.txt
if [ ! -f "$sources" ]; then
  echo "container.aptMirrors is set, but the base image has no /etc/apt/sources.list.d/ubuntu.sources (deb822); a base image older than Ubuntu 24.04 is not supported" >&2
  exit 1
fi

# Every stanza, noble-security included, goes through the mirror list. deb822 field names are
# case-insensitive, and a value may continue on following lines that start with whitespace,
# which belong to the replaced URIs field and are dropped with it.
#
# By-Hash is switched off for these stanzas: apt 2.8 hangs indefinitely when it fetches an index
# by hash through mirror+file and the first mirror cannot be reached (DNS failure, refused
# connection). Without by-hash a mirror caught mid-sync gives a hash mismatch, on which apt moves
# to the next mirror as well. An existing By-Hash field is dropped so the stanza has only ours.
replaced=0
in_uris=0
tmp="$sources.hole-tmp"
while IFS= read -r line || [ -n "$line" ]; do
  if [ "$in_uris" -eq 1 ]; then
    case "$line" in
      [[:space:]]*[![:space:]]*) continue ;;
      # A comment does not end the field, so the continuation after it still belongs to URIs.
      '#'*) printf '%s\n' "$line"; continue ;;
    esac
    in_uris=0
  fi
  case "$line" in
    [Uu][Rr][Ii][Ss]:*)
      printf 'URIs: mirror+file:%s\nBy-Hash: no\n' "$mirror_file"
      replaced=$((replaced + 1))
      in_uris=1
      ;;
    [Bb][Yy]-[Hh][Aa][Ss][Hh]:*) ;;
    *) printf '%s\n' "$line" ;;
  esac
done < "$sources" > "$tmp"

if [ "$replaced" -eq 0 ]; then
  rm -f "$tmp"
  echo "container.aptMirrors is set, but $sources has no URIs field to replace" >&2
  exit 1
fi

priority=1
: > "$root$mirror_file"
for url in "$@"; do
  printf '%s\tpriority:%d\n' "$url" "$priority" >> "$root$mirror_file"
  priority=$((priority + 1))
done
# apt downloads as the unprivileged _apt user, and the rewrite above left the sources file with
# the umask's mode.
chmod 0644 "$root$mirror_file"
mv "$tmp" "$sources"
chmod 0644 "$sources"

echo "apt mirrors ($arch, highest priority first): $*"
