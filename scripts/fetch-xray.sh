#!/bin/sh
# Downloads the official Xray releases and rule data the xray module is tested
# with into OUTPUT/new and OUTPUT/old, which the tests take as AKASTR_XRAY and
# AKASTR_XRAY_OTHER. Nodes do not use this: Cloud names what they run.
set -eu
[ "$#" -eq 1 ] || { echo "usage: fetch-xray.sh OUTPUT_DIRECTORY" >&2; exit 2; }

rules=https://github.com/Loyalsoldier/v2ray-rules-dat/releases/download/202612302203
xray=https://github.com/XTLS/Xray-core/releases/download

fetch() { # URL SHA256 FILE
  curl --fail --silent --show-error --location --retry 5 --output "$3" "$1"
  printf '%s  %s\n' "$2" "$3" | sha256sum --check --quiet
}

mkdir -p "$1/new" "$1/old"
fetch "$rules/geoip.dat" ee2eef2e340ee28729eb2a81929e20fc4662a98151f893f1a04bf4b275606ffc "$1/new/geoip.dat"
fetch "$rules/geosite.dat" e54bde4aa4815a0c31c1ce3d56b2c7a4d92bc91fe11156c61d99b644db9f6322 "$1/new/geosite.dat"
cp "$1/new/geoip.dat" "$1/new/geosite.dat" "$1/old/"
fetch "$xray/v26.12.31/Xray-linux-64.zip" 0bbcb82064445b3bac014f36769a5edb0450572648663980b37348c4ecd2b6dd "$1/new/xray.zip"
fetch "$xray/v26.12.22/Xray-linux-64.zip" 70d9c5eaee8950b117c1a00ee118ae1e65d3bfd4217c7447a4b37b0cb9d7d34e "$1/old/xray.zip"
for release in new old; do
  python3 -m zipfile --extract "$1/$release/xray.zip" "$1/$release/unpacked"
  mv "$1/$release/unpacked/xray" "$1/$release/xray"
  chmod 0755 "$1/$release/xray"
  rm -r "$1/$release/unpacked"
done
