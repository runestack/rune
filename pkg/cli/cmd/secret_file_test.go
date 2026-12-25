package cmd

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// tokenServer issues "new-token" for every command that takes --out-file, and
// counts the calls that change something.
type tokenServer struct {
	generated.UnimplementedAdminServiceServer
	generated.UnimplementedAuthServiceServer
	refuse bool
	calls  int
	onCall func()
}

func (s *tokenServer) call() error {
	s.calls++
	if s.onCall != nil {
		s.onCall()
	}
	if s.refuse {
		return status.Error(codes.FailedPrecondition, "refused")
	}
	return nil
}

func (s *tokenServer) AdminBootstrap(context.Context, *generated.AdminBootstrapRequest) (*generated.AdminBootstrapResponse, error) {
	return &generated.AdminBootstrapResponse{TokenSecret: "new-token"}, s.call()
}

func (s *tokenServer) UserCreate(context.Context, *generated.UserCreateRequest) (*generated.UserCreateResponse, error) {
	return &generated.UserCreateResponse{}, s.call()
}

func (s *tokenServer) CreateToken(context.Context, *generated.CreateTokenRequest) (*generated.CreateTokenResponse, error) {
	return &generated.CreateTokenResponse{Secret: "new-token"}, s.call()
}

func startTokenServer(t *testing.T) *tokenServer {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv, g := &tokenServer{}, grpc.NewServer()
	generated.RegisterAdminServiceServer(g, srv)
	generated.RegisterAuthServiceServer(g, srv)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)

	writeCLIConfig(t, "current-context: test\ncontexts:\n  test:\n    server: "+lis.Addr().String()+"\n")
	viper.Reset()
	t.Cleanup(viper.Reset)
	return srv
}

func TestOutFileIsOpenedBeforeTheTokenIsIssued(t *testing.T) {
	commands := map[string]func(out string) *cobra.Command{
		"bootstrap": func(out string) *cobra.Command {
			c := newAdminBootstrapCmd()
			c.SetArgs([]string{"--out-file", out})
			return c
		},
		"token create": func(out string) *cobra.Command {
			c := newAdminTokenCreateCmd()
			c.SetArgs([]string{"--name", "x", "--out-file", out})
			return c
		},
		"service create": func(out string) *cobra.Command {
			c := newAdminServiceCreateCmd()
			c.SetArgs([]string{"x", "--out-file", out})
			return c
		},
	}
	for name, command := range commands {
		t.Run(name, func(t *testing.T) {
			run := func(out string) error {
				c := command(out)
				c.SilenceUsage, c.SilenceErrors = true, true
				c.SetOut(&bytes.Buffer{})
				return c.Execute()
			}
			dir := t.TempDir()

			t.Run("creates the directory", func(t *testing.T) {
				startTokenServer(t)
				out := filepath.Join(dir, "new", "token")
				require.NoError(t, run(out))
				requireFile(t, out, "new-token")
				requireMode(t, out, 0o600)
				requireMode(t, filepath.Dir(out), 0o700)
			})

			t.Run("asks the server for nothing if it can't write", func(t *testing.T) {
				srv := startTokenServer(t)
				require.Error(t, run(dir), "a directory is not a file")
				require.Zero(t, srv.calls)
			})

			t.Run("leaves no file if the server refuses", func(t *testing.T) {
				srv := startTokenServer(t)
				srv.refuse = true
				out := filepath.Join(dir, "refused")
				require.ErrorContains(t, run(out), "refused")
				require.NoFileExists(t, out)
			})

			t.Run("keeps an existing token if the server refuses", func(t *testing.T) {
				srv := startTokenServer(t)
				srv.refuse = true
				out := filepath.Join(dir, "existing")
				require.NoError(t, os.WriteFile(out, []byte("a longer, older token"), 0o600))
				require.Error(t, run(out))
				requireFile(t, out, "a longer, older token")

				srv.refuse = false
				require.NoError(t, run(out))
				requireFile(t, out, "new-token")
			})
		})
	}
}

func TestSecretFilePrintsTheSecretItCannotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	out, err := openSecretFile(path)
	require.NoError(t, err)
	require.NoError(t, out.f.Close()) // every write now fails

	var printed bytes.Buffer
	require.ErrorContains(t, out.save("new-token", &printed), path)
	require.Equal(t, "new-token\n", printed.String())
	out.discard()
	require.NoFileExists(t, path)
}

func TestSecretFileDiscardKeepsAnotherRunsToken(t *testing.T) {
	t.Run("saved to the same file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "token")
		refused, err := openSecretFile(path)
		require.NoError(t, err)
		other, err := openSecretFile(path)
		require.NoError(t, err)
		require.NoError(t, other.save("other-token", &bytes.Buffer{}))

		refused.discard()
		requireFile(t, path, "other-token")
	})

	t.Run("another file in its place, still empty", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "token")
		refused, err := openSecretFile(path)
		require.NoError(t, err)
		require.NoError(t, os.Rename(path, path+".moved"))
		other, err := openSecretFile(path)
		require.NoError(t, err)

		refused.discard()
		require.NoError(t, other.save("other-token", &bytes.Buffer{}))
		requireFile(t, path, "other-token")
	})
}

func TestTokenIsPrintedIfItsFileIsGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	srv := startTokenServer(t)
	srv.onCall = func() { _ = os.Remove(path) }

	var printed bytes.Buffer
	c := newAdminBootstrapCmd()
	c.SetArgs([]string{"--out-file", path})
	c.SilenceUsage, c.SilenceErrors = true, true
	c.SetOut(&printed)
	c.SetErr(&printed)
	require.ErrorContains(t, c.Execute(), "could not be written")
	require.Contains(t, printed.String(), "new-token\n")
}

func TestSecretFileIsPrivateEvenIfItExisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Chmod(path, 0o644))

	out, err := openSecretFile(path)
	require.NoError(t, err)
	defer out.discard()
	requireMode(t, path, 0o600)
}

func TestSecretFileExpandsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())

	out, err := openSecretFile("~/.rune/token")
	require.NoError(t, err)
	require.NoError(t, out.save("new-token", &bytes.Buffer{}))
	requireFile(t, filepath.Join(home, ".rune", "token"), "new-token")

	for _, path := range []string{"~", "~someone/token"} {
		_, err = openSecretFile(path)
		require.Error(t, err, path)
	}
	left, err := os.ReadDir(".")
	require.NoError(t, err)
	require.Empty(t, left, "nothing named ~ may be created")
}

// A pipe can't be truncated, and its mode isn't ours to change.
func TestSecretFileWritesToAPipe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipe")
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	require.NoError(t, os.Chmod(path, 0o640))
	read := make(chan string, 1)
	go func() {
		b, _ := os.ReadFile(path)
		read <- string(b)
	}()

	out, err := openSecretFile(path)
	require.NoError(t, err)
	require.NoError(t, out.save("new-token", &bytes.Buffer{}))
	require.Equal(t, "new-token", <-read)
	requireMode(t, path, 0o640)
}

func requireMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, want, fi.Mode().Perm())
}

func requireFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, string(got))
}
