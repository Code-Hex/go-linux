package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParsePort(t *testing.T) {
	for spec, want := range map[string]port{
		"8080:80":           {"tcp", "127.0.0.1:8080", "127.0.0.1:80"},
		"0:5432":            {"tcp", "127.0.0.1:0", "127.0.0.1:5432"},
		"0.0.0.0:8080:80":   {"tcp", "0.0.0.0:8080", "127.0.0.1:80"},
		"[::1]:8080:80":     {"tcp", "[::1]:8080", "127.0.0.1:80"},
		"5353:53/udp":       {"udp", "127.0.0.1:5353", "127.0.0.1:53"},
		"127.0.0.1:1:2/tcp": {"tcp", "127.0.0.1:1", "127.0.0.1:2"},
	} {
		if got, err := parsePort(spec); err != nil || got != want {
			t.Errorf("%s: %+v, %v; want %+v", spec, got, err, want)
		}
	}
	for _, spec := range []string{"", "80", "a:80", "80:b", "8080:0", "8080:80/sctp", ":8080:80", "70000:80"} {
		if got, err := parsePort(spec); err == nil {
			t.Errorf("%s: read as %+v", spec, got)
		}
	}
}

func TestParseVolume(t *testing.T) {
	// As docker's: a relative path (./ or ../) is made absolute.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for spec, want := range map[string]volume{
		"/host/dir:/data":     {"/host/dir", "/data", false},
		"./relative:/data:ro": {filepath.Join(wd, "relative"), "/data", true},
		"../up:/data":         {filepath.Join(filepath.Dir(wd), "up"), "/data", false},
		"/host/dir:/data:rw":  {"/host/dir", "/data", false},
	} {
		if got, err := parseVolume(spec); err != nil || got != want {
			t.Errorf("%s: %+v, %v; want %+v", spec, got, err, want)
		}
	}
	// A source that is neither names a volume, which golinux has none of.
	for _, spec := range []string{"", "/host", "/host:relative", ":/data", "/host:/data:x", "/a:/b:ro:more", "a-volume:/data"} {
		if got, err := parseVolume(spec); err == nil {
			t.Errorf("%s: read as %+v", spec, got)
		}
	}
}

func TestAllowRule(t *testing.T) {
	for _, spec := range []string{"*", "example.com", "example.com:443", "*.example.com:80"} {
		if _, err := allowRule(spec); err != nil {
			t.Errorf("%s: %v", spec, err)
		}
	}
	for _, spec := range []string{"", ":443", "example.com:0", "example.com:https"} {
		if rule, err := allowRule(spec); err == nil {
			t.Errorf("%s: read as %+v", spec, rule)
		}
	}
}
