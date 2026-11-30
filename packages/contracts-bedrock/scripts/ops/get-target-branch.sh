#!/usr/bin/env bash
# Determines the PR target branch and exports TARGET_BRANCH

resolve_pr_target_branch() {
  local pr_number="${CIRCLE_PULL_REQUEST##*/}"
  local response
  local url
  local curl_args=(-fsSL)

  if [ -n "${REPO_GITHUB_TOKEN:-}" ]; then
    curl_args+=(-H "Authorization: Bearer ${REPO_GITHUB_TOKEN}")
  elif [ -n "${GH_TOKEN:-}" ]; then
    curl_args+=(-H "Authorization: Bearer ${GH_TOKEN}")
  elif [ -n "${GITHUB_TOKEN:-}" ]; then
    curl_args+=(-H "Authorization: Bearer ${GITHUB_TOKEN}")
  elif [ -n "${GHTOKEN:-}" ]; then
    curl_args+=(-H "Authorization: Bearer ${GHTOKEN}")
  fi

  if [ -z "${CIRCLE_PROJECT_USERNAME:-}" ] || [ -z "${CIRCLE_PROJECT_REPONAME:-}" ]; then
    echo "Error: CIRCLE_PROJECT_USERNAME and CIRCLE_PROJECT_REPONAME are required to resolve PR target branch" >&2
    return 1
  fi

  url="https://api.github.com/repos/${CIRCLE_PROJECT_USERNAME}/${CIRCLE_PROJECT_REPONAME}/pulls/${pr_number}"
  response="$(curl "${curl_args[@]}" "$url")" || {
    echo "Error: failed to resolve target branch for PR #${pr_number}" >&2
    return 1
  }

  TARGET_BRANCH="$(jq -er '.base.ref | select(type == "string" and length > 0)' <<< "$response")" || {
    echo "Error: GitHub API response did not include base.ref for PR #${pr_number}" >&2
    return 1
  }
}

TARGET_BRANCH=""

# In merge queues, CIRCLE_BRANCH is gh-readonly-queue/<base>/pr-<n>-<sha>.
# Extract the base branch via regex; BASH_REMATCH[1] captures <base>, which may
# itself contain slashes.
if [[ "${CIRCLE_BRANCH:-}" =~ ^gh-readonly-queue/(.+)/pr-[0-9]+- ]]; then
  TARGET_BRANCH="${BASH_REMATCH[1]}"
elif [ -n "${CIRCLE_PULL_REQUEST:-}" ]; then
  # celo: CI has no GitHub token that may read this repository's pull requests, so the API
  # call in resolve_pr_target_branch fails with 403. Compare every PR against a fixed branch
  # instead: the bare upstream tag while the rebase is under review, the celo-rebase-XX
  # branch once it is published.
  TARGET_BRANCH="palango/celo-rebase-20-base"
else
  # Non-PR/manual branch jobs do not have a reliable source for the true base.
  # Use the repository default branch instead of CIRCLE_BRANCH so diff-based
  # checks cannot accidentally compare a branch against itself.
  # celo: the default branch is the current celo-rebase-XX branch; origin/develop is a stale
  # mirror here. Bump this on every rebase.
  TARGET_BRANCH="celo-rebase-20"
fi

echo "Resolved TARGET_BRANCH=$TARGET_BRANCH" >&2
export TARGET_BRANCH
