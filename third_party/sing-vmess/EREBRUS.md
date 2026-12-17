# Local sing-vmess patch

This directory contains the Go sources, module files and license from
[sing-vmess at f97239c](https://github.com/SagerNet/sing-vmess/tree/f97239c0f17eb5f86b032be7631c423fd543227b).
The original module checksum is `h1:jrWUeEsBpvIs3fSVfXUfLy3UbN0jPfgEqZbpptaLTiA=`.

On 2026-12-17 Erebrus modified only `vless/vision.go` and `vless/vision_utls.go`.
Vision needs access to buffered input when switching to direct reads. The TLS
adapters now retain the connection pointer as a Go pointer through the registry.
Vision checks the field types and uses `unsafe.Add` for in-object offsets.
The previous round trip through a stored integer failed Go's checkptr validation.

The root module replacement applies only to the exact version selected by
sing-box 1.14.9. On upgrade, verify both TLS layouts and repeat the race tests
from the repository root. Once upstream passes without this patch, remove
the replacement, this directory and the corresponding Dockerfile COPY steps.

```sh
go test -race -tags with_utls -count=10 -run '^(TestBootstrapHelloAndRotation|TestBootstrapRealityTransport)$' ./internal/node ./internal/stealth
go test -race -tags with_utls -count=1 ./...
```
