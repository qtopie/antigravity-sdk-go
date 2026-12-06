#!/bin/sh
# Regenerates the Go bindings from the upstream protos (edition 2024 => protoc >= 32).
# Requires protoc >= 32 and protoc-gen-go >= 1.36 on PATH.
set -e
cd "$(dirname "$0")"
D=google/antigravity/proto
G=github.com/qtopie/antigravity-sdk-go/proto
M=""
for f in localharness content skill genai_json_annotations; do M="$M,M$D/$f.proto=$G;proto"; done
OUT=$(mktemp -d)
protoc -I src ${PROTOC_INCLUDE:+-I $PROTOC_INCLUDE} --go_out="$OUT" --go_opt="paths=source_relative$M" \
  $D/localharness.proto $D/content.proto $D/skill.proto $D/genai_json_annotations.proto
cp "$OUT/$D"/*.pb.go .
rm -rf "$OUT"
