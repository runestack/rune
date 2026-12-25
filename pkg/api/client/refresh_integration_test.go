package client_test

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/api/service"
	"github.com/runestack/rune/pkg/api/session"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// End-to-end: a client holding only a refresh grant (no access token) makes a
// protected call, gets Unauthenticated, transparently refreshes via the gRPC
// Refresh RPC, persists the rotated tokens, and the retried call succeeds.
func TestClientAutoRefresh(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	if err := st.Open(""); err != nil {
		t.Fatalf("open store: %v", err)
	}
	repo := repos.NewTokenRepo(st)

	// Issue a refresh grant; the client starts with only this.
	_, grantSecret, err := repo.IssueRefreshGrant(ctx, "laptop", "alice", "user", time.Hour)
	if err != nil {
		t.Fatalf("issue grant: %v", err)
	}

	authSvc := service.NewAuthService(st, log.GetDefaultLogger())
	authSvc.SetRefreshManager(session.New(st, log.GetDefaultLogger()))

	// Server gate: everything except Refresh requires a valid request bearer —
	// mirroring production (FindRequestBearer rejects refresh tokens too).
	gate := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if info.FullMethod == "/rune.api.AuthService/Refresh" {
			return handler(ctx, req)
		}
		var tok string
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			if v := md.Get("authorization"); len(v) > 0 {
				tok = strings.TrimPrefix(v[0], "Bearer ")
			}
		}
		if _, err := repo.FindRequestBearer(ctx, tok); err != nil {
			return nil, status.Error(codes.Unauthenticated, "invalid bearer")
		}
		return handler(ctx, req)
	}

	srv := grpc.NewServer(grpc.UnaryInterceptor(gate))
	generated.RegisterAuthServiceServer(srv, authSvc)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	var mu sync.Mutex
	var persistedAccess, persistedRefresh string
	c, err := client.NewClient(&client.ClientOptions{
		Address:      lis.Addr().String(),
		RefreshToken: grantSecret, // no access token yet
		DialTimeout:  5 * time.Second,
		CallTimeout:  5 * time.Second,
		Logger:       log.GetDefaultLogger(),
		OnRefresh: func(access, refresh string, _ int64) error {
			mu.Lock()
			persistedAccess, persistedRefresh = access, refresh
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer c.Close()

	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// First protected call: empty bearer → 401 → auto-refresh → retry succeeds.
	if _, err := generated.NewAuthServiceClient(c.Conn()).WhoAmI(callCtx, &generated.WhoAmIRequest{}); err != nil {
		t.Fatalf("WhoAmI after auto-refresh should succeed, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if persistedAccess == "" {
		t.Fatal("OnRefresh was not invoked with a new access token")
	}
	if persistedRefresh == "" || persistedRefresh == grantSecret {
		t.Fatalf("refresh token should have rotated, got %q", persistedRefresh)
	}
}

type refusingAuth struct {
	generated.UnimplementedAuthServiceServer
	refresh codes.Code
}

func (refusingAuth) WhoAmI(context.Context, *generated.WhoAmIRequest) (*generated.WhoAmIResponse, error) {
	return nil, status.Error(codes.Unauthenticated, "expired")
}

func (a refusingAuth) Refresh(context.Context, *generated.RefreshRequest) (*generated.RefreshResponse, error) {
	return nil, status.Error(a.refresh, "refused")
}

// "Unauthenticated" makes people log in again, which fails too while the
// server's disk is full.
func TestClientAutoRefresh_SaysWhenTheServersDiskIsFull(t *testing.T) {
	for refresh, want := range map[codes.Code]codes.Code{
		codes.ResourceExhausted: codes.ResourceExhausted,
		codes.Internal:          codes.Unauthenticated,
	} {
		srv := grpc.NewServer()
		generated.RegisterAuthServiceServer(srv, refusingAuth{refresh: refresh})
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = srv.Serve(lis) }()
		defer srv.Stop()
		c, err := client.NewClient(&client.ClientOptions{Address: lis.Addr().String(), RefreshToken: "r", DialTimeout: 5 * time.Second, CallTimeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := generated.NewAuthServiceClient(c.Conn()).WhoAmI(context.Background(), &generated.WhoAmIRequest{}); status.Code(err) != want {
			t.Errorf("renewal refused with %v: got %v, want %v", refresh, err, want)
		}
	}
}

type slowRefresh struct {
	generated.UnimplementedAuthServiceServer
	asked chan struct{}
}

func (slowRefresh) WhoAmI(context.Context, *generated.WhoAmIRequest) (*generated.WhoAmIResponse, error) {
	return nil, status.Error(codes.Unauthenticated, "expired")
}

func (s slowRefresh) Refresh(ctx context.Context, _ *generated.RefreshRequest) (*generated.RefreshResponse, error) {
	close(s.asked)
	select {
	case <-ctx.Done(): // the answer is lost, though the old token is used up
	case <-time.After(200 * time.Millisecond):
	}
	return &generated.RefreshResponse{AccessToken: "new", RefreshToken: "next"}, nil
}

// The server takes a second use of the old refresh token for theft.
func TestClientAutoRefresh_KeepsTheNewTokenWhenTheCallerGivesUp(t *testing.T) {
	svc := slowRefresh{asked: make(chan struct{})}
	srv := grpc.NewServer()
	generated.RegisterAuthServiceServer(srv, svc)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()
	var saved string
	c, err := client.NewClient(&client.ClientOptions{
		Address: lis.Addr().String(), RefreshToken: "r", DialTimeout: 5 * time.Second, CallTimeout: 5 * time.Second,
		OnRefresh: func(_, refresh string, _ int64) error { saved = refresh; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-svc.asked; cancel() }()
	if _, err := generated.NewAuthServiceClient(c.Conn()).WhoAmI(ctx, &generated.WhoAmIRequest{}); err == nil {
		t.Error("the call went on after it was cancelled")
	}
	if saved != "next" {
		t.Errorf("saved refresh token %q", saved)
	}
}

// frozenRefresh never answers a renewal.
type frozenRefresh struct {
	generated.UnimplementedAuthServiceServer
	asked chan struct{}
}

func (frozenRefresh) WhoAmI(context.Context, *generated.WhoAmIRequest) (*generated.WhoAmIResponse, error) {
	return nil, status.Error(codes.Unauthenticated, "expired")
}

func (s frozenRefresh) Refresh(context.Context, *generated.RefreshRequest) (*generated.RefreshResponse, error) {
	s.asked <- struct{}{}
	time.Sleep(500 * time.Millisecond)
	return nil, status.Error(codes.Unavailable, "no")
}

func TestClientAutoRefresh_NoRenewalForCallersThatGaveUp(t *testing.T) {
	svc := frozenRefresh{asked: make(chan struct{}, 10)}
	srv := grpc.NewServer()
	generated.RegisterAuthServiceServer(srv, svc)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()
	c, err := client.NewClient(&client.ClientOptions{
		Address: lis.Addr().String(), RefreshToken: "r", DialTimeout: 5 * time.Second, CallTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = generated.NewAuthServiceClient(c.Conn()).WhoAmI(ctx, &generated.WhoAmIRequest{})
		}()
	}
	wg.Wait()
	if n := len(svc.asked); n != 1 {
		t.Errorf("%d renewals, want 1", n)
	}
}
