#!/bin/bash
# Copyright 2026 The argocd-agent Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -euo pipefail

if [[ $# -ne 3 || ! "$1" =~ ^[0-9][0-9A-Za-z.+-]*$ ||
      ! "$2" =~ ^[[:xdigit:]]{64}$ || -z "$3" ]]; then
  printf 'Usage: %s VERSION SHA256 INSTALL_DIR\n' "$0" >&2
  exit 1
fi

version=$1
sha256=$2
bin_dir=$3
archive="git-cliff-${version}-x86_64-unknown-linux-musl.tar.gz"
download_dir=$(mktemp -d)
trap 'rm -rf -- "$download_dir"' EXIT

curl --fail --silent --show-error --location --retry 3 \
  --output "$download_dir/$archive" \
  "https://github.com/orhun/git-cliff/releases/download/v${version}/${archive}"
printf '%s  %s\n' "$sha256" "$download_dir/$archive" | sha256sum --check

tar -xzf "$download_dir/$archive" -C "$download_dir" "git-cliff-${version}/git-cliff"
install -D -m 0755 -- "$download_dir/git-cliff-${version}/git-cliff" "$bin_dir/git-cliff"
