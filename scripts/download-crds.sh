#!/usr/bin/env bash
# Downloads the ALB Controller CRDs (alb.networking.azure.io) from the
# alb-controller-crds container image on MCR and stores them in a folder
# per version at the root of this repository.
#
# Usage:
#   scripts/download-crds.sh [--force] [VERSION...]
#
#   VERSION   One or more image tags (e.g. 1.11.7). Default: every tag on MCR.
#   --force   Re-download versions whose folder already exists.
#
# Requires: bash, curl, jq, tar, gzip.

set -euo pipefail

REGISTRY="https://mcr.microsoft.com"
REPOSITORY="application-lb/images/alb-controller-crds"
CRD_PATTERN='alb.networking.azure.io_*.yaml'
PLATFORM_OS="linux"
PLATFORM_ARCH="amd64"

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

INDEX_ACCEPT='application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json'
MANIFEST_ACCEPT='application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json'

force=false
versions=()
for arg in "$@"; do
  case "$arg" in
    --force) force=true ;;
    -h|--help) sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    -*) echo "Unknown option: $arg" >&2; exit 2 ;;
    *) versions+=("$arg") ;;
  esac
done

for tool in curl jq tar gzip; do
  command -v "$tool" >/dev/null || { echo "Missing required tool: $tool" >&2; exit 1; }
done

api() {
  curl -fsSL --retry 4 --retry-delay 2 "$@"
}

if [[ ${#versions[@]} -eq 0 ]]; then
  mapfile -t versions < <(api "$REGISTRY/v2/$REPOSITORY/tags/list" | jq -r '.tags[]' | sort -V)
fi

work_dir="$(mktemp -d)"
trap 'rm -rf "$work_dir"' EXIT

# Resolves a tag to the digest of the image manifest for the wanted platform.
resolve_manifest() {
  local tag="$1" index media
  index="$(api -H "Accept: $INDEX_ACCEPT" "$REGISTRY/v2/$REPOSITORY/manifests/$tag")"
  media="$(jq -r '.mediaType // empty' <<<"$index")"
  if [[ "$media" == *index* || "$media" == *manifest.list* ]] || jq -e '.manifests' >/dev/null <<<"$index"; then
    jq -r --arg os "$PLATFORM_OS" --arg arch "$PLATFORM_ARCH" \
      '[.manifests[] | select(.platform.os == $os and .platform.architecture == $arch)][0].digest // empty' <<<"$index"
  else
    echo "$tag"
  fi
}

download_version() {
  local version="$1" target="$ROOT_DIR/$1" ref layers layer extract staging count
  [[ "$version" =~ ^[0-9A-Za-z._-]+$ ]] || { echo "Skipping invalid tag: $version" >&2; return 1; }

  if [[ -d "$target" && "$force" != true ]]; then
    echo "$version: folder exists, skipping (use --force to re-download)"
    return 0
  fi

  ref="$(resolve_manifest "$version")"
  [[ -n "$ref" ]] || { echo "$version: no $PLATFORM_OS/$PLATFORM_ARCH image found" >&2; return 1; }

  layers="$(api -H "Accept: $MANIFEST_ACCEPT" "$REGISTRY/v2/$REPOSITORY/manifests/$ref" \
    | jq -r '.layers[] | "\(.digest) \(.mediaType)"')"

  extract="$work_dir/$version/fs"
  staging="$work_dir/$version/crds"
  mkdir -p "$extract" "$staging"

  # Layers are applied in order, so later layers overwrite earlier ones.
  while read -r layer media; do
    [[ -n "$layer" ]] || continue
    case "$media" in
      *gzip*|*diff.tar*|'') ;;
      *) echo "$version: unsupported layer type $media" >&2; return 1 ;;
    esac
    api "$REGISTRY/v2/$REPOSITORY/blobs/$layer" \
      | tar -xz -C "$extract" --no-same-owner --no-same-permissions \
          --wildcards --no-anchored "$CRD_PATTERN" 2>/dev/null || true
  done <<<"$layers"

  # Only regular files are taken over; the folder layout inside the image is flattened.
  while IFS= read -r -d '' file; do
    name="$(basename "$file")"
    [[ "$name" == .wh.* ]] && continue
    if [[ -e "$staging/$name" ]] && ! cmp -s "$file" "$staging/$name"; then
      echo "$version: conflicting copies of $name in image" >&2
      return 1
    fi
    cp "$file" "$staging/$name"
  done < <(find "$extract" -type f -name "$CRD_PATTERN" -print0)

  count="$(find "$staging" -type f | wc -l)"
  if [[ "$count" -eq 0 ]]; then
    echo "$version: no CRDs found in image" >&2
    return 1
  fi

  rm -rf "$target"
  mkdir -p "$target"
  cp "$staging"/* "$target/"
  echo "$version: $count CRDs written to $version/"
}

failed=()
for version in "${versions[@]}"; do
  download_version "$version" || failed+=("$version")
done

if [[ ${#failed[@]} -gt 0 ]]; then
  echo "Failed versions: ${failed[*]}" >&2
  exit 1
fi
