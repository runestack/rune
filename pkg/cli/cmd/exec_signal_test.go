package cmd

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestRelayExecSignals(t *testing.T) {
	tests := []struct {
		name string
		sig  os.Signal
		want string
	}{
		{name: "SIGINT", sig: syscall.SIGINT, want: "SIGINT"},
		{name: "SIGTERM", sig: syscall.SIGTERM, want: "SIGTERM"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sigChan := make(chan os.Signal, 2)
			done := make(chan struct{})
			sent := make(chan string, 1)
			interrupted := make(chan int, 1)
			go relayExecSignals(sigChan, done, func(name string) error {
				sent <- name
				return nil
			}, func(code int) {
				interrupted <- code
			})
			defer close(done)

			sigChan <- tt.sig
			select {
			case got := <-sent:
				if got != tt.want {
					t.Fatalf("forwarded signal = %q, want %q", got, tt.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s was not forwarded", tt.want)
			}

			select {
			case code := <-interrupted:
				t.Fatalf("unexpected local interrupt exit %d", code)
			default:
			}
		})
	}
}

// A stdin send can hold the stream mutex forever (for example /dev/zero into
// a remote command that never reads). The relay must still see a second
// signal and cancel the session instead of wedging.
func TestRelayExecSignalsSecondInterruptWhileSendBlocked(t *testing.T) {
	tests := []struct {
		name   string
		first  os.Signal
		second os.Signal
		want   int
	}{
		{name: "second Ctrl-C", first: syscall.SIGINT, second: syscall.SIGINT, want: 130},
		{name: "SIGTERM then Ctrl-C", first: syscall.SIGTERM, second: syscall.SIGINT, want: 130},
		{name: "Ctrl-C then SIGTERM", first: syscall.SIGINT, second: syscall.SIGTERM, want: 143},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sigChan := make(chan os.Signal, 2)
			done := make(chan struct{})
			started := make(chan struct{})
			release := make(chan struct{})
			interrupted := make(chan int, 1)

			go relayExecSignals(sigChan, done, func(string) error {
				close(started)
				<-release
				return nil
			}, func(code int) {
				interrupted <- code
			})

			sigChan <- tt.first
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("first signal send did not start")
			}

			sigChan <- tt.second
			select {
			case code := <-interrupted:
				if code != tt.want {
					t.Fatalf("second signal exit code = %d, want %d", code, tt.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("second signal did not cancel the session")
			}
			close(release)
			close(done)
		})
	}
}

// After stdin EOF the send side is closed. A signal cannot be forwarded then,
// but it must still end the session locally with the shell's signal status.
func TestRelayExecSignalsSendFailureEndsLocally(t *testing.T) {
	tests := []struct {
		name string
		sig  os.Signal
		want int
	}{
		{name: "SIGINT after stdin EOF", sig: syscall.SIGINT, want: 130},
		{name: "SIGTERM after stdin EOF", sig: syscall.SIGTERM, want: 143},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sigChan := make(chan os.Signal, 1)
			done := make(chan struct{})
			interrupted := make(chan int, 1)
			go relayExecSignals(sigChan, done, func(string) error {
				return errors.New("send side closed")
			}, func(code int) {
				interrupted <- code
			})

			sigChan <- tt.sig
			select {
			case code := <-interrupted:
				if code != tt.want {
					t.Fatalf("local exit code = %d, want %d", code, tt.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("failed signal send did not end the session locally")
			}
			close(done)
		})
	}
}
