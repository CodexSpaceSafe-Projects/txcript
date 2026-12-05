#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 ]]; then
    printf 'Usage: %s VERSION OUTPUT_DIRECTORY\n' "$0" >&2
    exit 2
fi

version=$1
version_pattern='^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$'
if [[ $version != dev && ! $version =~ $version_pattern ]]; then
    printf 'VERSION must be dev or a version tag such as v1.2.3.\n' >&2
    exit 2
fi

for program in go tar gzip zip; do
    if ! command -v "$program" >/dev/null; then
        printf 'Release packaging requires %s.\n' "$program" >&2
        exit 1
    fi
done
if command -v sha256sum >/dev/null; then
    checksum=(sha256sum)
elif command -v shasum >/dev/null; then
    checksum=(shasum -a 256)
else
    printf 'Release packaging requires sha256sum or shasum.\n' >&2
    exit 1
fi

repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)
mkdir -p -- "$2"
output_dir=$(cd -- "$2" && pwd -P)
work_dir=$(mktemp -d "$output_dir/.txcript-build.XXXXXX")
trap 'rm -rf -- "$work_dir"' EXIT

export GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=0 GOWORK=off GOFLAGS=
export TZ=UTC
unset GZIP TAR_OPTIONS ZIPOPT
umask 022

tar_options=(--format ustar)
case $(tar --version 2>/dev/null || true) in
    *'GNU tar'*) tar_options+=(--owner=0 --group=0 --numeric-owner) ;;
    *bsdtar*) tar_options+=(--uid 0 --gid 0 --uname root --gname root) ;;
esac

cd -- "$repo_root"
host_os=$(go env GOHOSTOS)
host_arch=$(go env GOHOSTARCH)
archives=()
for target_os in linux darwin windows; do
    for target_arch in amd64 arm64; do
        platform="$target_os-$target_arch"
        stage_dir="$work_dir/$platform"
        mkdir -- "$stage_dir"
        executable=txcript
        extension=tar.gz
        if [[ $target_os == windows ]]; then
            executable=txcript.exe
            extension=zip
        fi

        archive="txcript-$version-$platform.$extension"
        printf 'Building %s\n' "$archive"
        GOOS=$target_os GOARCH=$target_arch go build -trimpath -buildvcs=false \
            -ldflags "-s -w -X main.version=$version" -o "$stage_dir/$executable" .
        if [[ $target_os == "$host_os" && $target_arch == "$host_arch" ]]; then
            test "$("$stage_dir/$executable" --version)" = "txcript $version"
        fi

        cp -- README.md LICENSE "$stage_dir/"
        chmod 0755 "$stage_dir/$executable"
        chmod 0644 "$stage_dir/README.md" "$stage_dir/LICENSE"
        touch -t 200001010000 "$stage_dir/$executable" "$stage_dir/README.md" "$stage_dir/LICENSE"
        if [[ $target_os == windows ]]; then
            (cd -- "$stage_dir" && zip -X -q -9 "$work_dir/$archive" "$executable" README.md LICENSE)
        else
            tar "${tar_options[@]}" -C "$stage_dir" -cf - "$executable" README.md LICENSE \
                | gzip -n -9 > "$work_dir/$archive"
        fi
        archives+=("$archive")
    done
done

(cd -- "$work_dir" && "${checksum[@]}" "${archives[@]}" > SHA256SUMS)
for file in "${archives[@]}" SHA256SUMS; do
    mv -f -- "$work_dir/$file" "$output_dir/$file"
done
