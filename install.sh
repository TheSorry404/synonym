#!/bin/sh
# Installs synonym on Linux and macOS, or updates it:
#
#   curl -fsSL https://github.com/TheSorry404/synonym/releases/latest/download/install.sh | sh
#
# It installs one file, syn, into ~/.local/bin, or into /usr/local/bin if you are
# root. If that folder is not on your PATH, it adds a line to the settings file of
# your shell. Nothing else is changed.
#
# To change where it goes or where it comes from, such as a mirror you trust or an
# older version, set one of these in front of "sh":
#
#   SYNONYM_INSTALL_DIR=/opt/bin
#   SYNONYM_DOWNLOAD_URL=https://github.com/TheSorry404/synonym/releases/download/v0.1.1

set -eu

fail() {
	echo "Error: $1" >&2
	exit 1
}

# fetch URL FILE
fetch() {
	if command -v curl >/dev/null 2>&1; then
		if [ -t 2 ]; then bar=--progress-bar; else bar=--silent; fi
		curl $bar --show-error --fail --location --retry 3 --connect-timeout 20 --output "$2" "$1"
	elif [ -t 2 ] && wget --help 2>&1 | grep -q -e --show-progress; then
		wget -q --show-progress -O "$2" "$1"
	else
		wget -q -O "$2" "$1"
	fi
}

main() {
	from=${SYNONYM_DOWNLOAD_URL:-https://github.com/TheSorry404/synonym/releases/latest/download}
	command -v curl >/dev/null 2>&1 || command -v wget >/dev/null 2>&1 || fail "this needs curl or wget"

	case $(uname -s) in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*) fail "this is for Linux and macOS. On Windows, use install.ps1" ;;
	esac
	case $(uname -m) in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	armv[678]*) arch=arm ;;
	*) fail "there is no ready-made syn for $(uname -m). See https://github.com/TheSorry404/synonym#build-it-yourself" ;;
	esac
	# Under Rosetta, a Mac with an Apple processor claims to have one from Intel.
	if [ $os = darwin ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null)" = 1 ]; then
		arch=arm64
	fi

	if [ -n "${SYNONYM_INSTALL_DIR:-}" ]; then
		dir=$SYNONYM_INSTALL_DIR
	elif [ "$(id -u)" = 0 ]; then
		dir=/usr/local/bin
	else
		dir=$HOME/.local/bin
	fi
	mkdir -p "$dir"
	dir=$(CDPATH='' cd -- "$dir" && pwd)
	[ -w "$dir" ] || fail "you may not write to $dir"

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 1' HUP INT TERM

	name=synonym-$os-$arch
	echo "Downloading synonym for $os/$arch"
	if ! fetch "$from/SHA256SUMS" "$tmp/SHA256SUMS" 2>"$tmp/why"; then
		fail "cannot download $from/SHA256SUMS. $(cat "$tmp/why")"
	fi
	fetch "$from/$name.tar.gz" "$tmp/$name.tar.gz" || fail "the download failed. Please try again"
	want=$(sed -n "s/  $name\.tar\.gz\$//p" "$tmp/SHA256SUMS")
	if command -v sha256sum >/dev/null 2>&1; then
		have=$(sha256sum "$tmp/$name.tar.gz")
	else
		have=$(shasum -a 256 "$tmp/$name.tar.gz")
	fi
	[ "${have%% *}" = "$want" ] || fail "the download is damaged. Please try again"

	# The new file replaces the old one in one step. Writing into the old one would
	# fail while it is running, and macOS would not start it any more.
	tar -xzf "$tmp/$name.tar.gz" -C "$tmp"
	new=$dir/.syn.$$
	if ! { cp "$tmp/$name/syn" "$new" && chmod 755 "$new" && mv -f "$new" "$dir/syn"; }; then
		rm -f "$new"
		fail "cannot write to $dir"
	fi
	version=$("$dir/syn" version) || fail "$dir/syn does not run on this machine"
	echo "Installed $version as $dir/syn"

	# /usr/local/bin is on the normal PATH, even where it is not on the one of sudo.
	case ":$PATH:/usr/local/bin:" in
	*":$dir:"* | *":$dir/:"*)
		first=$(command -v syn || true)
		if [ -n "$first" ] && [ "$first" != "$dir/syn" ]; then
			echo "But typing syn starts a different program, which comes first on your PATH: $first"
		fi
		return
		;;
	esac

	case $dir in
	"$HOME"/*) folder="\$HOME${dir#"$HOME"}" ;;
	*) folder=$dir ;;
	esac
	line="export PATH=\"$folder:\$PATH\""
	shell=${SHELL:-}
	case ${shell##*/} in
	zsh) file=${ZDOTDIR:-$HOME}/.zshrc ;;
	bash)
		file=$HOME/.bashrc
		if [ $os = darwin ]; then
			# Terminal windows on a Mac are login shells, which read only the first
			# of these files that exists. Without any, it will be the usual one.
			for file in "$HOME/.bash_profile" "$HOME/.bash_login" "$HOME/.profile" "$HOME/.bash_profile"; do
				if [ -e "$file" ]; then break; fi
			done
		fi
		;;
	fish)
		file=${XDG_CONFIG_HOME:-$HOME/.config}/fish/conf.d/synonym.fish
		line="contains -- \"$folder\" \$PATH; or set -gx PATH \"$folder\" \$PATH"
		mkdir -p "${file%/*}"
		;;
	*) file=$HOME/.profile ;;
	esac
	if ! grep -qsxF -e "$line" "$file"; then
		printf '\n# Added by the installer of synonym\n%s\n' "$line" >>"$file" ||
			fail "cannot change $file. Add this line to the settings of your shell: $line"
		echo "Added $dir to your PATH in $file"
	fi
	printf 'It works in new terminal windows. For this one, run:\n\n    %s\n\n' "$line"
}

# At the very end, so that nothing happens if only a part of this file arrived.
main
