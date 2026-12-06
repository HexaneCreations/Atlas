#!/usr/bin/env bash
# Removes old Atlas images from the Docker host after a deploy.
#
# Touches only the Atlas repositories (PRUNE_REPOS). Per repository it keeps
# the newest PRUNE_KEEP images by creation time, which are the release just
# deployed and the one before it, so a rollback needs no pull, and every
# image any container (running or stopped) was created from. Other tags of
# those repositories are removed with a plain `docker image rm`, which Docker
# refuses for an image still in use. Then dangling layers are pruned.
#
# Never prunes all unused images, never touches volumes, networks or build
# cache. Safe to run again at any time.
#
# Usage: prune-images.sh [--dry-run]
#   PRUNE_REPOS  space-separated repositories
#                (ghcr.io/hexanecreations/atlas-server ghcr.io/hexanecreations/atlas-ui)
#   PRUNE_KEEP   newest images to keep per repository (2)
set -euo pipefail

PRUNE_REPOS=${PRUNE_REPOS:-ghcr.io/hexanecreations/atlas-server ghcr.io/hexanecreations/atlas-ui}
PRUNE_KEEP=${PRUNE_KEEP:-2}
dry_run=false
case "${1:-}" in
  --dry-run) dry_run=true ;;
  "") ;;
  *) echo "usage: $0 [--dry-run]" >&2; exit 2 ;;
esac

log() { printf '%s prune-images: %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*"; }

# Image IDs that any container was created from.
in_use=$(docker ps -aq | xargs -r docker inspect --format '{{.Image}}' 2>/dev/null | sort -u || true)

images_line() { docker system df --format '{{.Type}} {{.Size}} {{.Reclaimable}}' | grep '^Images' || true; }
log "before: $(images_line)"

failed=0
for repo in $PRUNE_REPOS; do
  # Distinct image IDs of this repository, newest build first. One ID may
  # carry several tags (vX.Y.Z and stable). Build time is the release order
  # as long as images are not built with fixed (reproducible) timestamps.
  ids=$(docker image ls --no-trunc --format '{{.ID}}' "$repo" | sort -u)
  [ -n "$ids" ] || { log "$repo: no images"; continue; }
  ordered=$(for id in $ids; do docker image inspect --format '{{.Created}} {{.Id}}' "$id"; done | sort -r | awk '{print $2}')

  n=0
  for id in $ordered; do
    n=$((n + 1))
    tags=$(docker image ls --no-trunc --format '{{.ID}} {{.Repository}}:{{.Tag}}' "$repo" \
      | awk -v id="$id" '$1 == id && $2 !~ /:<none>$/ {print $2}' | tr '\n' ' ' | sed 's/ $//')
    if [ "$n" -le "$PRUNE_KEEP" ]; then
      log "$repo: keep ${tags:-$id} (newest $n of $PRUNE_KEEP)"
      continue
    fi
    if grep -qx "$id" <<<"$in_use"; then
      log "$repo: keep ${tags:-$id} (used by a container)"
      continue
    fi
    # Remove by reference, so tags of other repositories on the same image
    # stay; an image with no tag left here is dangling and pruned below.
    for ref in ${tags:-$id}; do
      if $dry_run; then
        log "$repo: would remove $ref"
      elif docker image rm "$ref" >/dev/null; then
        log "$repo: removed $ref"
      else
        log "$repo: could not remove $ref (left in place)"
        failed=$((failed + 1))
      fi
    done
  done
done

if $dry_run; then
  log "dry run: dangling images not pruned"
else
  docker image prune -f >/dev/null
  log "after: $(images_line)"
fi
[ "$failed" -eq 0 ] || { log "$failed image(s) could not be removed"; exit 1; }
