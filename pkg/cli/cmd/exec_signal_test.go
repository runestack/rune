package cmd

import (
	"os"
	"syscall"
	"testing"
	"time"
)

func TestRelayExecSignals(t *testing.T) {
	sigChan := make(chan os.Signal, 2)
	done := make(chan struct{})
	sent := make(chan string, 2)
	go relayExecSignals(sigChan, done, func(name string) error {
		sent <- name
		return nil
	})

	sigChan <- syscall.SIGINT
	select {
	case got := <-sent:
		if got != "SIGINT" {
			t.Fatalf("forwarded signal = %q, want SIGINT", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SIGINT was not forwarded")
	}

	sigChan <- syscall.SIGTERM
	select {
	case got := <-sent:
		if got != "SIGTERM" {
			t.Fatalf("forwarded signal = %q, want SIGTERM", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SIGTERM was not forwarded")
	}

	close(done)
}
