package engine_test

import (
	"errors"
	"net"
	"syscall"
	"testing"

	"github.com/goccy/go-linux/engine"
	"github.com/goccy/go-linux/oci"
)

// A daemon cannot listen where another program does.
func TestListenFailsOnAnAddressInUse(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := taken.Close(); err != nil {
			t.Error(err)
		}
	})
	daemon, err := engine.Listen(taken.Addr().String(), engine.Options{Images: oci.Options{CacheDir: t.TempDir()}})
	if err == nil {
		if closeErr := daemon.Close(); closeErr != nil {
			t.Error(closeErr)
		}
		t.Fatal("a daemon listens on an address in use")
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("the failure to listen: %v", err)
	}
}
