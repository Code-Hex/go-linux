package main

import (
	"fmt"
	"runtime/debug"
)

// version is the version a release build gives golinux
// (-ldflags "-X main.version=v1.2.3"). Without one, golinux's version is
// its module's, as go install records it.
var version string

// printVersion writes golinux's version.
func printVersion() int {
	fmt.Println("golinux", versionOf())
	return 0
}

// versionOf is golinux's version: the release's, or the module's as the
// build recorded it (go install's, or one of a checkout's commit), or
// "(devel)" where the build recorded none.
func versionOf() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(devel)"
}
