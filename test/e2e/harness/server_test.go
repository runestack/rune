//go:build e2e
// +build e2e

package harness

import (
	"errors"
	"net"
	"testing"
)

// Each case holds one of the first attempt's ports, as another process would.
func TestLaunchServer_RetriesWhenAPortIsTaken(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()

	for name, field := range map[string]func(*serverAddrs) *string{
		"grpc":          func(a *serverAddrs) *string { return &a.grpc },
		"http":          func(a *serverAddrs) *string { return &a.http },
		"ingress http":  func(a *serverAddrs) *string { return &a.ingressHTTP },
		"ingress https": func(a *serverAddrs) *string { return &a.ingressHTTPS },
	} {
		t.Run(name, func(t *testing.T) {
			attempts := 0
			_, err := launchServer(t, Options{}, func(t *testing.T) serverAddrs {
				attempts++
				addrs := pickServerAddrs(t)
				if attempts == 1 {
					*field(&addrs) = taken.Addr().String()
				}
				return addrs
			})
			if err != nil {
				t.Fatalf("server did not start: %v", err)
			}
			if attempts != 2 {
				t.Errorf("started runed %d times, want 2", attempts)
			}
		})
	}
}

// The other runed answers health checks on the first attempt's gRPC port, so
// the health check alone can't tell that our own runed exited.
func TestLaunchServer_IsNotFooledByAnotherRuned(t *testing.T) {
	other := startServer(t, Options{})

	attempts := 0
	s, err := launchServer(t, Options{}, func(t *testing.T) serverAddrs {
		attempts++
		addrs := pickServerAddrs(t)
		if attempts == 1 {
			addrs.grpc = other.GRPCAddr
		}
		return addrs
	})
	if err != nil {
		t.Fatalf("server did not start: %v", err)
	}
	if attempts != 2 || s.GRPCAddr == other.GRPCAddr {
		t.Errorf("started runed %d times and got %s, want 2 and not %s", attempts, s.GRPCAddr, other.GRPCAddr)
	}
}

func TestLaunchServer_GivesUpWhenPortsStayTaken(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()

	attempts := 0
	_, err = launchServer(t, Options{}, func(t *testing.T) serverAddrs {
		attempts++
		addrs := pickServerAddrs(t)
		addrs.ingressHTTPS = taken.Addr().String()
		return addrs
	})
	if !errors.Is(err, errExitedEarly) || attempts != maxStartAttempts {
		t.Fatalf("err = %v after %d attempts, want %v after %d", err, attempts, errExitedEarly, maxStartAttempts)
	}
}

func TestLaunchServer_DoesNotRetryOtherFailures(t *testing.T) {
	attempts := 0
	_, err := launchServer(t, Options{RunefileExtra: "not toml"}, func(t *testing.T) serverAddrs {
		attempts++
		return pickServerAddrs(t)
	})
	if !errors.Is(err, errExitedEarly) || attempts != 1 {
		t.Fatalf("err = %v after %d attempts, want %v after 1", err, attempts, errExitedEarly)
	}
}

// Enough ports that, on Linux, picking them one by one would repeat some.
func TestFreeAddrs_AreDistinct(t *testing.T) {
	seen := map[string]bool{}
	for _, addr := range freeAddrs(t, 1000) {
		if seen[addr] {
			t.Fatalf("%s picked twice", addr)
		}
		seen[addr] = true
	}
}
