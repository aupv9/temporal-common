#!/usr/bin/env bash
# Compares the module's exported API with the previous release using
# gorelease (golang.org/x/exp/cmd/gorelease) and enforces the semver policy in
# CONTRIBUTING.md:
#
#   - an incompatible change must be listed under "### Breaking" in the
#     changelog section being released ([Unreleased] by default);
#   - a release with incompatible changes must bump the minor version before
#     v1.0.0 and the major version from v1.0.0 on.
#
# Packages under examples/ are not part of the library API and are ignored.
#
# Environment:
#   GORELEASE_VERSION  gorelease version to run (required; set by the Makefile)
#   VERSION            the version being released (release workflow), e.g. v0.4.0
#   BASE               the release to compare with; default: the latest
#                      vX.Y.Z tag before VERSION, or before HEAD
#
# gorelease needs a clean working tree: commit first, then run make api-check.
set -euo pipefail

: "${GORELEASE_VERSION:?set GORELEASE_VERSION (make api-check does)}"
version=${VERSION:-}
base=${BASE:-}

if [[ -z "$base" ]]; then
	rev=HEAD
	[[ -n "$version" ]] && rev="${version}^"
	base=$(git describe --tags --abbrev=0 --match 'v[0-9]*' --exclude '*-*' "$rev" 2>/dev/null || true)
fi
if [[ -z "$base" ]]; then
	echo "api-check: no earlier release tag, nothing to compare with"
	exit 0
fi

if [[ -n "$(git status --porcelain)" ]]; then
	git status --short
	echo "::error::gorelease needs a clean working tree (untracked files count): commit, stash or move the files above"
	exit 1
fi

echo "api-check: comparing with $base"
status=0
report=$(go run "golang.org/x/exp/cmd/gorelease@${GORELEASE_VERSION}" -base="$base" 2>&1) || status=$?
echo "$report"

# gorelease prints "# summary" only once the comparison has completed;
# anything else (dirty tree, base not found, build failure) is an error.
if ! grep -q '^# summary' <<<"$report"; then
	echo "::error::gorelease could not compare with $base"
	exit 1
fi
# On main and pull requests gorelease's verdict counts. When a release is
# tagged, it may already list the new tag and refuse to suggest a version;
# the version is checked below instead.
if [[ -z "$version" && $status -ne 0 ]]; then
	echo "::error::gorelease reported problems (see above)"
	exit "$status"
fi

incompatible=$(awk '
	/^# /                        { pkg = $2 }
	/^## incompatible changes/   { if (pkg !~ /\/examples(\/|$)/) found = 1 }
	END                          { print found ? "yes" : "no" }
' <<<"$report")

if [[ -n "$version" ]]; then
	# Releasing: the changes must be listed in that version's section.
	section=${version#v}
	notes=$(awk -v s="$section" '
		index($0, "## [" s "]") == 1 { found = 1; next }
		found && /^## \[/            { exit }
		found                        { print }
	' CHANGELOG.md)
else
	# Everything newer than the base: [Unreleased], and the section of a
	# release commit whose tag CI cannot see yet.
	section=Unreleased
	notes=$(awk -v b="${base#v}" '
		index($0, "## [" b "]") == 1 { exit }
		/^## \[/                     { found = 1 }
		found                        { print }
	' CHANGELOG.md)
fi

if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
	{
		echo "### API changes since $base"
		echo '```'
		echo "$report"
		echo '```'
	} >>"$GITHUB_STEP_SUMMARY"
fi

if [[ "$incompatible" == no ]]; then
	echo "api-check: no incompatible changes since $base"
	exit 0
fi

if ! grep -q '^### Breaking' <<<"$notes"; then
	echo "::error::incompatible API changes since $base: list them under '### Breaking' in the [$section] section of CHANGELOG.md"
	exit 1
fi

if [[ -n "$version" ]]; then
	IFS=. read -r base_major base_minor _ <<<"${base#v}"
	IFS=. read -r new_major new_minor _ <<<"${version#v}"
	if ((base_major == 0)); then
		ok=$((new_major > 0 || new_minor > base_minor))
		need="v0.$((base_minor + 1)).0"
	else
		ok=$((new_major > base_major))
		need="v$((base_major + 1)).0.0 (and a /v$((base_major + 1)) module path)"
	fi
	if ((!ok)); then
		echo "::error::$version has incompatible API changes since $base; release $need instead"
		exit 1
	fi
fi
echo "api-check: incompatible changes since $base are listed under Breaking"
