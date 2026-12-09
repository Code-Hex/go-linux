package linux_test

import (
	"testing"

	linux "github.com/goccy/go-linux"
)

func TestParseSignal(t *testing.T) {
	for text, want := range map[string]linux.Signal{
		"TERM": linux.SIGTERM, "SIGTERM": linux.SIGTERM, "sigterm": linux.SIGTERM, "15": linux.SIGTERM,
		"SIGRTMIN": 0, "0": 0, "65": 0, "": 0, "KIL": 0,
	} {
		got, err := linux.ParseSignal(text)
		if got != want || (want == 0) != (err != nil) {
			t.Errorf("ParseSignal(%q) = %v, %v; want %v", text, got, err, want)
		}
	}
	if s := linux.SIGUSR1.String(); s != "SIGUSR1" {
		t.Errorf("SIGUSR1 is %q", s)
	}
	if s := linux.Signal(40).String(); s != "signal 40" {
		t.Errorf("signal 40 is %q", s)
	}
}
