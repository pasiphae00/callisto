#!/bin/sh
# Writes the license text of every Go module linked into the callisto binary (for the
# GOOS/GOARCH in the environment) to stdout, including licenses one directory down (C
# libraries a module bundles, e.g. libusb and hidapi inside karalabe/usb). Fails if a module has no license file, so a
# new dependency can't ship without its notice.
set -eu
cd "$(dirname "$0")/.."
echo "Third-party software linked into Callisto, with each module's license."
echo "Callisto itself is GPL-3.0-or-later: see LICENSE and NOTICE."
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/callisto |
	sort -u | while read -r path version dir; do
	found=0
	for f in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/License* "$dir"/UNLICENSE* \
		"$dir"/*/LICENSE* "$dir"/*/COPYING*; do
		[ -f "$f" ] || continue
		found=1
		printf '\n\n================================================================\n'
		printf '%s %s  (%s)\n' "$path" "$version" "${f#"$dir"/}"
		printf '================================================================\n\n'
		cat "$f"
	done
	if [ "$found" = 0 ]; then
		echo "no license file found for $path $version in $dir" >&2
		exit 1
	fi
done
