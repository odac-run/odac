#!/bin/sh
# Collects the license notices that have to travel with the ODAC binaries.
#
#   scripts/licenses.sh <output directory>
#
# Run from the module root with the module cache filled (the Dockerfile does it in the
# build stage). It asks the Go toolchain which modules are linked into ./cmd/... for the
# current GOOS/GOARCH, so a new dependency is covered without touching this file, and it
# fails when one of them carries no license file.
set -eu

out=${1:?usage: licenses.sh <output directory>}
rm -rf "$out"
mkdir -p "$out/go"

cp LICENSE "$out/ODAC-LICENSE"
cp internal/proxy/errorpage/font/OFL.txt "$out/DM-Sans-OFL.txt"

# The Go runtime and standard library are part of every binary.
mkdir -p "$out/go/std"
cp "$(go env GOROOT)/LICENSE" "$(go env GOROOT)/PATENTS" "$out/go/std/"

list=$(mktemp)
trap 'rm -f "$list"' EXIT
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/... > "$list.raw"
sort -u "$list.raw" | sed '/^$/d' > "$list"
rm -f "$list.raw"
[ -s "$list" ] || { echo "licenses.sh: go list named no module" >&2; exit 1; }

{
  echo "Go modules linked into the ODAC binaries. The unmodified source of each one can be"
  echo "downloaded from the address next to it; its license files are in the directory of the"
  echo "same name."
  echo
} > "$out/go/MODULES.txt"

while read -r path version dir; do
  dest="$out/go/$path@$version"
  # Subdirectories too: some modules bundle code under a license of its own.
  (cd "$dir" && find . \( -name testdata -o -name contrib -o -name .github \) -prune -o -type f \
    \( -iname 'license*' -o -iname 'licence*' -o -iname 'copying*' -o -iname 'notice*' -o -iname 'patents*' \) \
    ! -name '*.go' -print) | while read -r file; do
    mkdir -p "$dest/$(dirname "$file")"
    cp "$dir/$file" "$dest/$file"
    chmod 644 "$dest/$file"
  done
  if [ -z "$(find "$dest" -maxdepth 1 -type f 2>/dev/null)" ]; then
    echo "licenses.sh: $path $version has no license file" >&2
    exit 1
  fi
  # The module proxy escapes a capital letter as "!" and its lowercase form.
  escaped=$(printf '%s' "$path" | sed 's/[A-Z]/!&/g' | tr '[:upper:]' '[:lower:]')
  echo "$path $version  https://proxy.golang.org/$escaped/@v/$version.zip" >> "$out/go/MODULES.txt"
done < "$list"

echo "licenses.sh: $(wc -l < "$list" | tr -d ' ') modules"
