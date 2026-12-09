package main

import (
	"strings"
	"testing"
)

// version prints the version a release build gives golinux, and
// without one a version all the same.
func TestVersionPrintsGolinuxsVersion(t *testing.T) {
	code, stdout, stderr := call(t, "", printVersion)
	if code != 0 || !strings.HasPrefix(stdout, "golinux ") || len(strings.TrimSpace(stdout)) == len("golinux") || stderr != "" {
		t.Errorf("a build without a release's version: %d, %q, %q", code, stdout, stderr)
	}
	defer func(was string) { version = was }(version)
	version = "v1.2.3"
	if code, stdout, _ := call(t, "", printVersion); code != 0 || stdout != "golinux v1.2.3\n" {
		t.Errorf("a release build: %d, %q", code, stdout)
	}
}
