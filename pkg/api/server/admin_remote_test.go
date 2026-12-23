package server

import (
	"context"
	"net"
	"testing"

	"github.com/spf13/viper"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// ctxFromAddr returns a context carrying a gRPC peer at addr, or no peer when
// addr is empty (an in-process call whose locality can't be proven).
func ctxFromAddr(addr string) context.Context {
	if addr == "" {
		return context.Background()
	}
	return peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(addr), Port: 4444}})
}

func invokeAdmin(t *testing.T, s *APIServer, method, peerAddr string) error {
	t.Helper()
	called := false
	handler := func(ctx context.Context, req any) (any, error) { called = true; return nil, nil }
	_, err := s.adminUnaryInterceptor()(ctxFromAddr(peerAddr), nil,
		&grpc.UnaryServerInfo{FullMethod: method}, handler)
	if err == nil && !called {
		t.Fatalf("handler not called though no error was returned")
	}
	return err
}

// The admin interceptor gates remote admin on the cached allowRemoteAdmin flag,
// not on a live viper read, so flipping viper after construction changes
// nothing — and a remote caller is refused only while the flag is false.
func TestAdminInterceptor_RemoteGatedByCachedFlag(t *testing.T) {
	const adminMethod = "/rune.api.AdminService/ListRegistries"

	// Flag false: remote refused, loopback allowed.
	denied := &APIServer{allowRemoteAdmin: false}
	if err := invokeAdmin(t, denied, adminMethod, "203.0.113.7"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("remote admin with flag off: want PermissionDenied, got %v", err)
	}
	if err := invokeAdmin(t, denied, adminMethod, "127.0.0.1"); err != nil {
		t.Fatalf("loopback admin with flag off: want allow, got %v", err)
	}

	// Flag true but viper says false: the cached flag wins, so remote is allowed.
	viper.Reset()
	defer viper.Reset()
	viper.Set("auth.allow_remote_admin", false)
	allowed := &APIServer{allowRemoteAdmin: true}
	if err := invokeAdmin(t, allowed, adminMethod, "203.0.113.7"); err != nil {
		t.Fatalf("remote admin with flag on: want allow despite viper=false, got %v", err)
	}
}

// New caches auth.allow_remote_admin at construction: the interceptor reads the
// cached field, so New must actually copy viper's value into it (the gate test
// hand-builds the struct and so never exercises this wiring).
func TestNew_CachesAllowRemoteAdminFromViper(t *testing.T) {
	viper.Reset()
	defer viper.Reset()

	viper.Set("auth.allow_remote_admin", true)
	s, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !s.allowRemoteAdmin {
		t.Fatal("New did not read auth.allow_remote_admin=true into the cached flag")
	}

	viper.Set("auth.allow_remote_admin", false)
	s, err = New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.allowRemoteAdmin {
		t.Fatal("New did not read auth.allow_remote_admin=false into the cached flag")
	}
}

// AdminBootstrap is locked to a local caller regardless of allowRemoteAdmin, and
// fails closed when the peer's locality can't be proven.
func TestAdminInterceptor_BootstrapAlwaysLocal(t *testing.T) {
	const bootstrap = "/rune.api.AdminService/AdminBootstrap"
	s := &APIServer{allowRemoteAdmin: true}
	if err := invokeAdmin(t, s, bootstrap, "203.0.113.7"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("remote bootstrap: want PermissionDenied even with remote admin on, got %v", err)
	}
	if err := invokeAdmin(t, s, bootstrap, ""); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("bootstrap with no provable peer: want PermissionDenied, got %v", err)
	}
	if err := invokeAdmin(t, s, bootstrap, "127.0.0.1"); err != nil {
		t.Fatalf("local bootstrap: want allow, got %v", err)
	}
}
