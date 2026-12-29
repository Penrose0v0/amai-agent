package cli

import (
	"context"
	"net"
	"testing"
	"time"
)

// The service may start before the network that other devices come from.
func TestListenWhenThere(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan net.Listener, 1)
	go func() { got <- listenWhenThere(t.Context(), taken.Addr().String(), 10*time.Millisecond) }()
	time.Sleep(50 * time.Millisecond)
	taken.Close()
	select {
	case ln := <-got:
		ln.Close()
	case <-time.After(10 * time.Second):
		t.Fatal("the address became available, but nobody listens")
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if ln := listenWhenThere(ended, "192.0.2.1:7718", time.Hour); ln != nil {
		t.Error("listening on an address of another machine")
	}
}
