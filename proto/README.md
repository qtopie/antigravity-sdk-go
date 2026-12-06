# proto

`src/google/antigravity/proto/*.proto` are copied verbatim from
[antigravity-sdk-python](https://github.com/google-antigravity/antigravity-sdk-python) v0.1.24
(`edition = "2024"`). Regenerate the `*.pb.go` files with `./generate.sh`; this needs
protoc >= 32 (tested with 33.0) and protoc-gen-go >= 1.36.

Edition 2024 generates the **Opaque API**: construct messages with `proto.X_builder{...}.Build()`
and read them with getters (`GetFoo()`); oneofs are inspected with `WhichXxx()`.
