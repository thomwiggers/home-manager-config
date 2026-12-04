#!/bin/bash
# Written by devboxd. Fetches a GitHub App installation token for this
# container from devboxd (POST /v1/github-token, authenticated by the
# root-only secret and this container's registered tailnet node) and makes
# it gh's token for github.com; git uses it through gh's credential helper
# (programs.gh.gitCredentialHelper). The tokens last an hour:
# devbox-gh-token.timer runs this every 20 minutes. When the container has
# no GitHub access (any more), devboxd answers 204 and the copy goes.
set -euo pipefail

# shellcheck source=/dev/null
. /etc/devbox.env
secret=/var/lib/devbox/devboxd-secret
[[ -s $secret ]] || exit 0
home=$(getent passwd "$DEVBOX_USER" | cut -d: -f6)

# The secret goes to curl on stdin, not in its arguments.
token=$(printf 'Authorization: Bearer %s\n' "$(cat "$secret")" |
	curl -fsS --retry 5 --retry-all-errors --max-time 30 -X POST -H @- "$DEVBOXD_URL/v1/github-token")
if [[ -z $token ]]; then
	runuser -u "$DEVBOX_USER" -- rm -f "$home/.config/gh/hosts.yml"
	exit 0
fi
if [[ ! $token =~ ^gh[a-z]_[A-Za-z0-9_]+$ ]]; then
	echo "devboxd returned something that isn't a GitHub token" >&2
	exit 1
fi

# Written as the user, into a directory the user owns.
# shellcheck disable=SC2016 # expanded by the inner sh
printf 'github.com:\n    git_protocol: https\n    users:\n        devbox:\n            oauth_token: %s\n    oauth_token: %s\n    user: devbox\n' "$token" "$token" |
	runuser -u "$DEVBOX_USER" -- sh -c '
		umask 077
		dir="$1/.config/gh"
		mkdir -p "$dir"
		tmp=$(mktemp "$dir/.hosts.yml.XXXXXX")
		cat >"$tmp"
		mv -f "$tmp" "$dir/hosts.yml"
	' _ "$home"
