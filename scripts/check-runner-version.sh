#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
# SPDX-License-Identifier: MIT
#
# Fail if a settings file pins an actions/runner version that GitHub will soon
# refuse. GitHub stops giving jobs to a version 63 days after a newer one becomes
# available. The droplet then starts, but its runner never comes online.
#
# Usage: check-runner-version.sh FILE...
# MAX_AGE_DAYS (default 30): how long a newer release may exist before this fails.
# GITHUB_TOKEN (optional): raises the API rate limit.
# Needs curl and jq.
set -euo pipefail

releases_url=${RELEASES_URL:-https://api.github.com/repos/actions/runner/releases?per_page=100}
max_age_days=${MAX_AGE_DAYS:-30}

if [ $# -eq 0 ]; then
  echo "usage: $0 FILE..." >&2
  exit 2
fi
if ! [[ $max_age_days =~ ^[0-9]{1,4}$ ]]; then
  echo "MAX_AGE_DAYS must be a whole number of days" >&2
  exit 2
fi

# The token goes through standard input, so it never appears in the process list.
releases=$(
  if [ -n "${GITHUB_TOKEN:-}" ]; then
    printf 'header = "Authorization: Bearer %s"\n' "$GITHUB_TOKEN"
  fi | curl --config - --fail --silent --show-error --location --retry 3 "$releases_url"
) || releases=
# Some curl versions exit 0 after a failed request, so check the answer too.
# --slurp makes jq 1.6 reject empty input as well.
if ! jq --exit-status --slurp 'length == 1 and (.[0] | type == "array" and length > 0)' \
  <<<"$releases" >/dev/null 2>&1; then
  echo "could not read the runner releases from GitHub" >&2
  exit 1
fi
result=0

for file in "$@"; do
  # Only this line is read, so the script is safe to run on a live settings file.
  version=$(sed -n 's/^RUNNER_VERSION=//p' "$file")
  # systemd accepts a value in matching quotes.
  if [[ $version =~ ^\"([^\"]*)\"$ || $version =~ ^\'([^\']*)\'$ ]]; then
    version=${BASH_REMATCH[1]}
  fi
  if ! [[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "$file: no valid RUNNER_VERSION" >&2
    result=1
    continue
  fi
  # Prints "<ok or old> <days since the oldest newer release> <latest version>".
  if ! answer=$(jq --exit-status --raw-output --arg version "$version" --arg limit "$max_age_days" '
    def parts: ltrimstr("v") | split(".") | map(tonumber);
    [.[] | select((.draft or .prerelease) | not)]
    | if any(.[]; .tag_name == "v" + $version) then . else error("unknown version") end
    | (max_by(.tag_name | parts).tag_name | ltrimstr("v")) as $latest
    | [.[] | select((.tag_name | parts) > ($version | parts)) | .published_at | fromdate]
    | (if length == 0 then 0 else (now - min) / 86400 end) as $days
    | (if $days > ($limit | tonumber) then "old" else "ok" end) as $state
    | "\($state) \($days | floor) \($latest)"' <<<"$releases" 2>/dev/null); then
    echo "$file: runner $version is not a listed release" >&2
    result=1
    continue
  fi
  read -r state days latest <<<"$answer"
  if [ "$state" != ok ]; then
    echo "$file: runner $version was superseded $days days ago; update to $latest" >&2
    result=1
  else
    echo "$file: runner $version is current enough (latest is $latest)"
  fi
done

exit "$result"
