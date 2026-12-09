package main

import (
	"strings"
	"testing"
)

// The command's first argument names its subcommand; without one, or
// with one it does not have, it tells how it is used and ends with 2.
// Each subcommand takes the arguments after it.
func TestMainRunsTheSubcommandItIsGiven(t *testing.T) {
	useTestCache(t)
	const usage = "usage:\n  golinux run [flags] IMAGE [ARG...]"
	for _, c := range []struct {
		args   []string
		code   int
		stdout string
		// usage is how the command tells it is used, which its
		// standard error starts with; empty for a failure, which it
		// tells there in a message.
		usage string
	}{
		{nil, 2, "", usage},
		{[]string{"build", "."}, 2, "", usage},
		{[]string{"pull"}, 2, "", usage},
		{[]string{"rmi"}, 2, "", usage},
		{[]string{"run"}, 2, "", "usage: golinux run [flags] IMAGE [ARG...]\n"},
		{[]string{"save", "alpine"}, 2, "", "usage: golinux save -o FILE IMAGE\n"},
		{[]string{"dockerd", "-h"}, 0, "", "Usage of golinux dockerd:\n"},
		{[]string{"images"}, 0, "ID SIZE CONVERTED REFERENCES", ""},
		{[]string{"console", "-mem", "1"}, 1, "", ""},
	} {
		code, stdout, stderr := command(t, "", c.args...)
		// (The columns of a table are told apart by the spaces between.)
		told := strings.Join(strings.Fields(stdout), " ")
		if code != c.code || told != c.stdout || !strings.HasPrefix(stderr, c.usage) || (code != 0 && stderr == "") {
			t.Errorf("golinux %q: exit code %d, stdout %q, stderr %q", c.args, code, stdout, stderr)
		}
	}
}
