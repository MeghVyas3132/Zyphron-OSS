#!/usr/bin/env bash
# update-builds.sh DIR: the versions update.sh installs, as a mirror serves
# them. 99.0.1 and 99.0.5 stop as soon as they are ready, 99.0.2 cannot change
# the database; the others are this source as it is.
set -euo pipefail
cd "$(dirname "$0")/../.."
repo=$PWD out=${1:?where to} arch=$(go env GOARCH)
mkdir -p "$out/overlay" "$out/mirror" && out=$(realpath "$out")
sed 's|log.Info("zyphron server ready")|os.Exit(3)|' internal/cli/server.go >"$out/overlay/server.go"
cmp -s internal/cli/server.go "$out/overlay/server.go" && { echo "server.go changed: 99.0.1 would not be broken" >&2; exit 1; }
echo 'alter table no_such_table add column x int;' >"$out/overlay/bad.sql"
echo '{}' >"$out/overlay/none.json"
echo "{\"Replace\": {\"$repo/internal/cli/server.go\": \"$out/overlay/server.go\"}}" >"$out/overlay/99.0.1.json"
cp "$out/overlay/99.0.1.json" "$out/overlay/99.0.5.json"
echo "{\"Replace\": {\"$repo/internal/server/db/migrations/9999_bad.sql\": \"$out/overlay/bad.sql\"}}" >"$out/overlay/99.0.2.json"
for v in 99.0.0 99.0.1 99.0.2 99.0.3 99.0.4 99.0.5; do
  overlay=$out/overlay/$v.json
  [[ -f $overlay ]] || overlay=$out/overlay/none.json
  mkdir -p "$out/mirror/v$v"
  GOOS=linux CGO_ENABLED=0 go build -trimpath -overlay "$overlay" \
    -ldflags "-s -w -X github.com/MeghVyas3132/Zyphron-OSS/internal/version.Version=$v" -o "$out/zyphron" ./cmd/zyphron
  tar -C "$out" -czf "$out/mirror/v$v/zyphron_${v}_linux_$arch.tar.gz" zyphron
  (cd "$out/mirror/v$v" && shasum -a 256 ./*.tar.gz | sed 's|\./||' >checksums.txt)
done
rm "$out/zyphron"
