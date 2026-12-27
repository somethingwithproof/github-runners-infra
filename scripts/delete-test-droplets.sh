#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
# SPDX-License-Identifier: MIT
#
# Delete DigitalOcean test droplets that were left running.
#
# A droplet is deleted only if it has the tag TEST_DROPLET_TAG, is older than
# TEST_DROPLET_MAX_HOURS, and has none of the protected tags below.
#
# Usage: delete-test-droplets.sh [--dry-run]
# Needs DIGITALOCEAN_TOKEN with droplet:read and droplet:delete, curl and jq.
set -euo pipefail

tag="${TEST_DROPLET_TAG:-ephemeral}"
max_hours="${TEST_DROPLET_MAX_HOURS:-24}"
api="${DIGITALOCEAN_API_URL:-https://api.digitalocean.com}"
protected='^(production|prod|staging|stage|env:.*|managed[:_-].*|role:.*|webhook-listener|runner-controller-.*)$'

fail() {
  printf 'delete-test-droplets: %s\n' "$*" >&2
  exit 1
}

dry_run=false
(($# <= 1)) || fail 'too many arguments'
case "${1:-}" in
  '') ;;
  --dry-run) dry_run=true ;;
  *) fail "unknown argument: $1" ;;
esac

[[ "$tag" =~ ^[A-Za-z0-9:_-]+$ ]] || fail 'TEST_DROPLET_TAG is empty or not a valid tag'
[[ "$max_hours" =~ ^[1-9][0-9]{0,3}$ ]] || fail 'TEST_DROPLET_MAX_HOURS must be a whole number from 1 to 9999'
[[ -n "${DIGITALOCEAN_TOKEN:-}" ]] || fail 'DIGITALOCEAN_TOKEN is not set'

# The token goes through a pipe so that it never appears in the process list.
request() {
  printf 'header = "Authorization: Bearer %s"\n' "$DIGITALOCEAN_TOKEN" |
    curl --config - --fail --silent --show-error --max-time 30 "$@"
}

response="$(request "$api/v2/droplets?tag_name=$tag&per_page=200")" || fail 'cannot list droplets'

# The tag is checked again here, in case the server ignores the filter.
selected="$(jq --raw-output --slurp \
  --arg tag "$tag" --arg protected "$protected" --argjson hours "$max_hours" '
  if length != 1 or (.[0].droplets | type) != "array" then error("unexpected response") else .[0].droplets[] end
  | select(.tags | index($tag))
  | select(any(.tags[]; test($protected; "i")) | not)
  | select((now - (.created_at | fromdate)) > $hours * 3600)
  | [.id, .name, .size_slug, .created_at] | @tsv' <<<"$response")" || fail 'cannot read the droplet list'

[[ -n "$selected" ]] || exit 0

status=0
while IFS=$'\t' read -r id name size created; do
  [[ "$id" =~ ^[0-9]+$ ]] || fail 'unexpected droplet ID'
  if "$dry_run"; then
    printf 'would delete %s %s (%s, created %s)\n' "$id" "$name" "$size" "$created"
  elif request --request DELETE "$api/v2/droplets/$id"; then
    printf 'deleted %s %s (%s, created %s)\n' "$id" "$name" "$size" "$created"
  else
    printf 'delete-test-droplets: cannot delete %s %s\n' "$id" "$name" >&2
    status=1
  fi
done <<<"$selected"
exit "$status"
