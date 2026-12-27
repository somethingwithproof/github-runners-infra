#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Thomas Vincent <thomasvincent@gmail.com>
# SPDX-License-Identifier: MIT
#
# Report jobs that wait too long for a self-hosted runner, and runner versions
# that GitHub will soon refuse.
#
# The check asks GitHub, not the controller, so it also notices a controller
# that is down, an expired runner version or a provider without capacity.
# It starts ALERT_WORKFLOW in ALERT_REPOSITORY once when a problem starts and
# once when it ends. That workflow opens and closes the issue.
#
# Usage: runner-watch.sh
# Settings:
#   APP_ID, APP_INSTALLATION_ID, APP_PRIVATE_KEY_FILE  as for the controller
#   ALLOWED_REPOSITORIES  as for the controller: the repositories to check
#   RUNNER_VERSION      as for the controller: checked if it is set
#   WATCH_NAME          name of the pool in the alert
#   ALERT_REPOSITORY    owner/name
#   ALERT_INSTALLATION_ID  app installation of ALERT_REPOSITORY, if it differs
#   ALERT_WORKFLOW      default runner-alert.yml
#   MAX_QUEUE_MINUTES   default 10
#   STATE_DIRECTORY     where the last reported state is kept
# Needs curl, jq and openssl. The app needs "actions: write".
set -euo pipefail

api="${GITHUB_API_URL:-https://api.github.com}"
workflow="${ALERT_WORKFLOW:-runner-alert.yml}"
max_minutes="${MAX_QUEUE_MINUTES:-10}"

fail() {
  printf 'runner-watch: %s\n' "$*" >&2
  exit 1
}

for name in APP_ID APP_INSTALLATION_ID APP_PRIVATE_KEY_FILE ALLOWED_REPOSITORIES WATCH_NAME ALERT_REPOSITORY STATE_DIRECTORY; do
  [[ -n "${!name:-}" ]] || fail "$name is not set"
done
repository='^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$'
[[ "$ALERT_REPOSITORY" =~ $repository ]] || fail 'ALERT_REPOSITORY must be owner/name'
[[ "$workflow" =~ ^[A-Za-z0-9_.-]+$ ]] || fail 'ALERT_WORKFLOW must be a file name'
[[ "$WATCH_NAME" =~ ^[A-Za-z0-9_-]+$ ]] || fail 'WATCH_NAME may hold letters, digits, - and _'
[[ "$max_minutes" =~ ^[1-9][0-9]{0,3}$ ]] || fail 'MAX_QUEUE_MINUTES must be a whole number from 1 to 9999'
alert_installation="${ALERT_INSTALLATION_ID:-$APP_INSTALLATION_ID}"
[[ "$APP_ID" =~ ^[0-9]+$ && "$APP_INSTALLATION_ID" =~ ^[0-9]+$ && "$alert_installation" =~ ^[0-9]+$ ]] ||
  fail 'APP_ID and the installation IDs must be numbers'

base64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }

# request TOKEN CURL-ARGUMENTS... The token never appears in the process list.
request() {
  local token="$1"
  shift
  printf 'header = "Authorization: Bearer %s"\n' "$token" |
    curl --config - --fail --silent --show-error --max-time 30 \
      --header 'Accept: application/vnd.github+json' "$@"
}

now="$(date +%s)"
unsigned="$(printf '{"alg":"RS256","typ":"JWT"}' | base64url).$(
  printf '{"iat":%d,"exp":%d,"iss":"%s"}' "$((now - 60))" "$((now + 300))" "$APP_ID" | base64url
)"
signature="$(printf '%s' "$unsigned" | openssl dgst -sha256 -sign "$APP_PRIVATE_KEY_FILE" | base64url)" ||
  fail 'cannot sign the app token'
installation_token() {
  request "$unsigned.$signature" --request POST "$api/app/installations/$1/access_tokens" |
    jq --exit-status --raw-output .token
}
token="$(installation_token "$APP_INSTALLATION_ID")" || fail 'cannot get an installation token'
alert_token="$token"
if [[ "$alert_installation" != "$APP_INSTALLATION_ID" ]]; then
  alert_token="$(installation_token "$alert_installation")" || fail 'cannot get a token for the alert repository'
fi

waiting=''
IFS=',' read -ra repositories <<<"$ALLOWED_REPOSITORIES"
for repo in "${repositories[@]}"; do
  [[ "$repo" =~ $repository ]] || fail 'ALLOWED_REPOSITORIES must be a list of owner/name'
  runs=''
  for status in queued in_progress; do
    page="$(request "$token" "$api/repos/$repo/actions/runs?status=$status&per_page=100" |
      jq --exit-status --raw-output '.workflow_runs | map(.id | tostring) | join("\n") + "\n"')" ||
      fail "cannot list the runs of $repo"
    runs+="$page"$'\n'
  done
  while read -r run; do
    [[ -n "$run" ]] || continue
    jobs="$(request "$token" "$api/repos/$repo/actions/runs/$run/jobs?per_page=100")" ||
      fail "cannot list the jobs of run $run in $repo"
    found="$(jq --raw-output --arg repo "$repo" --argjson minutes "$max_minutes" '
      .jobs[]
      | select(.status == "queued" and any(.labels[]; ascii_downcase == "self-hosted"))
      | ((now - (.created_at | fromdate)) / 60 | floor) as $age
      | select($age >= $minutes)
      | "- \($repo): \(.name | gsub("[^A-Za-z0-9 ()_./,:-]"; "")) has waited \($age) minutes. \(.html_url)"' <<<"$jobs")" ||
      fail "cannot read the jobs of run $run in $repo"
    [[ -z "$found" ]] || waiting+="$found"$'\n'
  done < <(sort -u <<<"$runs")
done

# report KIND TITLE PROBLEM RESOLVED: start the workflow if the state changed.
report() {
  local state=resolved body="$4" file="$STATE_DIRECTORY/runner-watch-$WATCH_NAME-$1" previous payload
  if [[ -n "$3" ]]; then
    state=open
    body="$3"
  fi
  previous="$(cat "$file" 2>/dev/null || printf resolved)"
  [[ "$state" != "$previous" ]] || return 0
  payload="$(jq --null-input --compact-output \
    --arg state "$state" --arg title "$2: $WATCH_NAME" --arg body "${body:0:20000}" \
    '{ref: "main", inputs: {state: $state, title: $title, body: $body}}')"
  request "$alert_token" --request POST --data-raw "$payload" \
    "$api/repos/$ALERT_REPOSITORY/actions/workflows/$workflow/dispatches" ||
    fail 'cannot start the alert workflow'
  printf '%s\n' "$state" >"$file.tmp"
  mv "$file.tmp" "$file"
  printf 'reported %s for %s (%s)\n' "$state" "$WATCH_NAME" "$1"
}

report queue 'Jobs are waiting for a runner' "$waiting" \
  "No job is waiting longer than $max_minutes minutes any more."

if [[ -n "${RUNNER_VERSION:-}" ]]; then
  settings="$STATE_DIRECTORY/runner-watch-$WATCH_NAME-settings"
  printf 'RUNNER_VERSION=%s\n' "$RUNNER_VERSION" >"$settings"
  problem=''
  output="$(GITHUB_TOKEN="$token" "${CHECK_RUNNER_VERSION:-check-runner-version}" "$settings" 2>&1)" || problem="${output:-The version check failed without a message.}"
  # Without an answer from GitHub, nothing is known about the version.
  [[ "$problem" != *'could not read the runner releases'* ]] || fail "$problem"
  report version 'The runner version needs an update' "$problem" 'The runner version is current enough.'
fi
