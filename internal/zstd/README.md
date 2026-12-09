# zstd

A decompressor for zstd streams: the source files of the package
`internal/zstd` of the Go standard library (Go 1.26.2), unchanged, which
a program outside the standard library cannot import. They are under the
license of the Go project, in `LICENSE`.

Container image layers may be compressed with zstd; package `oci` reads
them with this.
