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
#   REQUIRED_LABEL      as for the controller: also marks a job for this pool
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

# all_pages URL FILTER: print the output of FILTER for every page of a list.
all_pages() {
  local page answer
  for page in {1..20}; do
    answer="$(request "$token" "$1&per_page=100&page=$page")" || return 1
    jq --exit-status --raw-output --arg repo "$repo" --argjson minutes "$max_minutes" \
      --arg required "${REQUIRED_LABEL:-self-hosted}" "$2 | if length == 0 then \"\" else .[] end" <<<"$answer" || return 1
    (($(jq '[.workflow_runs, .jobs] | map(length) | add' <<<"$answer") == 100)) || return 0
  done
}

waiting=''
unreadable=''
IFS=',' read -ra repositories <<<"$ALLOWED_REPOSITORIES"
for repo in "${repositories[@]}"; do
  repo="${repo//[[:space:]]/}"
  [[ -n "$repo" ]] || continue
  if ! [[ "$repo" =~ $repository ]]; then
    unreadable+="- An entry in ALLOWED_REPOSITORIES is not owner/name."$'\n'
    continue
  fi
  if ! queued="$(all_pages "$api/repos/$repo/actions/runs?status=queued" '.workflow_runs | map(.id)')" ||
    ! started="$(all_pages "$api/repos/$repo/actions/runs?status=in_progress" '.workflow_runs | map(.id)')"; then
    unreadable+="- Cannot list the workflow runs of $repo."$'\n'
    continue
  fi
  while read -r run; do
    [[ -n "$run" ]] || continue
    # shellcheck disable=SC2016 # The variables belong to jq.
    if ! found="$(all_pages "$api/repos/$repo/actions/runs/$run/jobs?filter=latest" '
      [ .jobs[]
        | select(.status == "queued")
        | select(any(.labels[] | ascii_downcase; . == "self-hosted" or . == ($required | ascii_downcase)))
        | ((now - (.created_at | fromdate)) / 60 | floor) as $age
        | select($age >= $minutes)
        | "- \($repo): \(.name | gsub("[^A-Za-z0-9 ()_./,:-]"; "")) has waited \($age) minutes. \(.html_url)" ]')"; then
      unreadable+="- Cannot list the jobs of run $run in $repo."$'\n'
      continue
    fi
    found="$(sed '/^$/d' <<<"$found")"
    [[ -z "$found" ]] || waiting+="$found"$'\n'
  done < <(printf '%s\n%s\n' "$queued" "$started" | sort -u)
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
  # The text names jobs, so it stays out of the process list.
  payload="$(jq --raw-input --slurp --compact-output --arg state "$state" --arg title "$2: $WATCH_NAME" \
    '{ref: "main", inputs: {state: $state, title: $title, body: .}}' <<<"${body:0:20000}")"
  request "$alert_token" --request POST --data-binary @/dev/fd/3 \
    "$api/repos/$ALERT_REPOSITORY/actions/workflows/$workflow/dispatches" 3<<<"$payload" ||
    fail 'cannot start the alert workflow'
  printf '%s\n' "$state" >"$file.tmp"
  mv "$file.tmp" "$file"
  printf 'reported %s for %s (%s)\n' "$state" "$WATCH_NAME" "$1"
}

# Report unreadable repositories only after three checks in a row, because GitHub
# has short outages.
failures_file="$STATE_DIRECTORY/runner-watch-$WATCH_NAME-failures"
failures=0
if [[ -n "$unreadable" ]]; then
  printf 'runner-watch: %s' "$unreadable" >&2
  failures="$(cat "$failures_file" 2>/dev/null || printf 0)"
  [[ "$failures" =~ ^[0-9]{1,6}$ ]] || failures=0
  failures=$((10#$failures + 1))
fi
printf '%d\n' "$failures" >"$failures_file"
if ((failures == 0 || failures >= 3)); then
  report access 'The runner check cannot read a repository' "$unreadable" 'Every repository can be read again.'
fi

# A job may be hidden in a repository that could not be read, so "resolved" needs
# a complete answer.
if [[ -n "$waiting" || -z "$unreadable" ]]; then
  report queue 'Jobs are waiting for a runner' "$waiting" \
    "No job is waiting longer than $max_minutes minutes any more."
fi

if [[ -n "${RUNNER_VERSION:-}" ]]; then
  settings="$STATE_DIRECTORY/runner-watch-$WATCH_NAME-settings"
  printf 'RUNNER_VERSION=%s\n' "$RUNNER_VERSION" >"$settings"
  problem=''
  output="$(GITHUB_TOKEN="$token" "${CHECK_RUNNER_VERSION:-check-runner-version}" "$settings" 2>&1)" || problem="${output:-The version check failed without a message.}"
  # Without an answer from GitHub, nothing is known about the version.
  [[ "$problem" != *'could not read the runner releases'* ]] || fail "$problem"
  report version 'The runner version needs an update' "$problem" 'The runner version is current enough.'
fi

[[ -z "$unreadable" ]] || exit 1
