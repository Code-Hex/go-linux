# Third-party software

What the `golinux` binaries of go-linux's releases carry that is not
go-linux's own, under which license, and where its source is. Every
program built with go-linux carries the same. go-linux's own code is
MIT licensed ([LICENSE](LICENSE)).

## The kernel

`github.com/goccy/linuxwasm2go` v0.1.0, the Go module go-linux requires,
is the Linux kernel and initramfs that
[unkernel](https://github.com/pithings/unkernel) builds for WebAssembly,
translated into Go by [wasm2go](https://github.com/goccy/wasm2go). It is
licensed GPL-2.0-only as a whole: the full text is
[licenses/unkernel/LICENSE](licenses/unkernel/LICENSE), and unkernel's
own notices for what it carries are
[licenses/unkernel/THIRD-PARTY.md](licenses/unkernel/THIRD-PARTY.md).

It holds:

- **Linux** v7.3.8 with unkernel's patches and its `arch/wasm`, and
  unkernel's own code of the kernel (GPL-2.0).
- **BusyBox** 1.37.0, Alpine Linux's `busybox-static-1.37.0-r31` package,
  in the initramfs (GPL-2.0), linked statically with Alpine's **musl**.
- **unkernel's own programs** of the initramfs, its `kw` layer (`kwbox`,
  `kw-overlay`, `/usr/lib/kw/`, `libvulkan_kw.so`, `kw_drv_video.so` and
  their scripts), GPL-2.0-or-later; the initramfs carries their notice
  (`/usr/share/licenses/unkernel` of its layer). `kwbox` is built with
  Zig 0.16.0 and linked statically with its C library: **musl** 1.2.5
  and **Zig**'s own libc and compiler_rt, which stand in for part of
  musl.
- **musl** is MIT licensed
  ([licenses/musl/COPYRIGHT](licenses/musl/COPYRIGHT), musl 1.2.5's; the
  later releases' differ in a contributor's name), and so is **Zig**
  ([licenses/zig/LICENSE](licenses/zig/LICENSE), Zig 0.16.0's).

Its complete source, at the revisions built:

- unkernel's release
  [v0.3.0-261207-8a09fc1](https://github.com/pithings/unkernel/releases/tag/v0.3.0-261207-8a09fc1)
  (commit
  [8a09fc1](https://github.com/pithings/unkernel/tree/8a09fc177abc18a8b5b92dba0ddb2f1ee2a0ae2f)),
  whose asset `unkernel-up.wasm` (SHA-256
  `74d63419e054458a1a7934b220f74afa78958db161644be58e8f6fed4da418e9`) is
  the kernel translated. Its tree has the kernel's patches
  (`kernel/patches/linux`), unkernel's own code, and how the kernel and
  its initramfs are built (`kernel/build.sh`, `guest/base/pins.sh`).
- Linux at the stable commit
  [5c986616994475d0e5f56f22dfddd2fadcd2c07b](https://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git/commit/?id=5c986616994475d0e5f56f22dfddd2fadcd2c07b)
  (v7.3.8), from kernel.org, which unkernel's build patches.
- BusyBox 1.37.0: <https://busybox.net>, and Alpine's aports at
  [c3ef5d10](https://gitlab.alpinelinux.org/alpine/aports/-/tree/c3ef5d10e6ef6528852c51f0564963e2f8c1be19/main/busybox),
  the package's build of `1.37.0-r31`.
- The translation: [linux-wasm](https://github.com/goccy/linux-wasm)
  v0.1.0, which translates the asset above and attests its output, and
  the module it publishes,
  [linuxwasm2go](https://github.com/goccy/linuxwasm2go) v0.1.0.

## Go

`internal/zstd` holds source files of the Go standard library, and every
Go program carries the Go runtime and standard library: they are under
the Go project's BSD-style license,
[licenses/go/LICENSE](licenses/go/LICENSE).
