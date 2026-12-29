#!/usr/bin/env bash

# Copyright AppsCode Inc. and Contributors.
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

# Summarizes a loop.sh output file: requests, errors, per-site counts, the first and
# last answer of each site, and the longest stretch without a successful answer. With a
# bucket size in seconds as the third argument it also prints, per bucket, the answers by
# site and the errors, so a recovery and any later relapse can be seen.
#
#   hack/mesh-lab/analyze.sh FILE [LABEL [BUCKET_SECONDS]]

awk -v label="${2:-$1}" -v bucket="${3:-0}" '
{ n++; t=$1; if (NR==1) t0=t; b=int((t-t0)/1000/(bucket?bucket:1)); if (bucket) { if ($2==200) bs[b" "$3]++; else be[b]++; if (b>bmax) bmax=b; sites[$3]=1 }
  if ($2==200) { ok++; s[$3]++; if (!($3 in first)) first[$3]=t; last[$3]=t;
      if (lastok && t-lastok>gap) { gap=t-lastok; gapfrom=lastok } lastok=t }
  else { err++; codes[$2]++ } }
END {
  printf "%s: %d requests, %d ok, %d errors", label, n, ok, err;
  for (c in codes) printf " [%s x%d]", c, codes[c];
  printf "\n  sites:";
  for (x in s) printf " %s=%d (first +%.1fs, last +%.1fs)", x, s[x], (first[x]-t0)/1000, (last[x]-t0)/1000;
  printf "\n  longest gap between successful answers: %.1fs (starting +%.1fs)\n", gap/1000, (gapfrom-t0)/1000;
  if (bucket) { for (i=0;i<=bmax;i++) { printf "  +%3ds:", i*bucket; for (x in sites) if (x!="-" && bs[i" "x]) printf " %s=%d", x, bs[i" "x]; if (be[i]) printf " ERR=%d", be[i]; printf "\n" } }
}' "$1"
