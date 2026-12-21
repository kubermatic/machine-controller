#!/usr/bin/env bash

# Copyright 2026 The Machine Controller Authors.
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

# Regenerates cidata-golden.iso from the files in cidata/, using the same
# genisoimage/mkisofs invocation the vSphere provider used before it switched
# to the pure-Go ISO writer. The golden ISO is the reference the Go
# implementation is compared against in helper_test.go.

set -euo pipefail

cd "$(dirname "$0")"

out=cidata-golden.iso
src=cidata

if command -v genisoimage > /dev/null; then
  genisoimage -o "$out" -volid cidata -joliet -rock "$src"
elif command -v mkisofs > /dev/null; then
  mkisofs -o "$out" -V cidata -J -R "$src"
else
  echo "genisoimage or mkisofs is required to generate $out" >&2
  exit 1
fi
