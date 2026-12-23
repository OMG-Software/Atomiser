#!/bin/bash
# Moves the tag "latest" to the commit being built and replaces the packages of the
# release with that name. Called by .github/workflows/ci.yml.
#   packaging/publish-latest.sh DIRECTORY
set -euo pipefail
dir="$1"
repo="$GITHUB_REPOSITORY" commit="$GITHUB_SHA"

# Two merges close together may finish in the wrong order.
if tag="$(gh api "repos/$repo/git/ref/tags/latest" --jq .object.sha 2>/dev/null)"; then
	if [[ "$(gh api "repos/$repo/compare/$tag...$commit" --jq .status)" = behind ]]; then
		echo "latest is already at $tag, which is newer than $commit"
		exit 0
	fi
	gh api -X PATCH "repos/$repo/git/refs/tags/latest" -f sha="$commit" -F force=true --silent
else
	gh api "repos/$repo/git/refs" -f ref=refs/tags/latest -f sha="$commit" --silent
fi

notes="$(mktemp)"
cat >"$notes" <<TEXT
Built from the newest commit on \`main\`, $commit, on $(date -u '+%Y-%m-%d %H:%M UTC'). Every merge replaces these packages.

| System | Package |
|---|---|
| Ubuntu 24.04 and newer | \`atomiser-ubuntu-amd64.deb\` |
| Debian 12 and newer | \`atomiser-debian-amd64.deb\` |
| Fedora | \`atomiser-fedora-x86_64.rpm\` |
| RHEL 9 and 10, and rebuilds such as AlmaLinux and Rocky | \`atomiser-rhel-x86_64.rpm\` |

Back up the database before an upgrade. How to install: [deployment guide](https://github.com/$repo/blob/latest/docs/DEPLOYMENT.md#install-a-package).
TEXT

if gh release view latest -R "$repo" >/dev/null 2>&1; then
	gh release upload latest -R "$repo" --clobber "$dir"/*
	gh release edit latest -R "$repo" --title "Latest build" --notes-file "$notes" --latest
else
	gh release create latest -R "$repo" --verify-tag --title "Latest build" --notes-file "$notes" --latest "$dir"/*
fi
