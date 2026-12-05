package cmd

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	internalConfig "github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/spf13/cobra"
)

func newLoginCmd() *cobra.Command {
	var server string
	var defaultNamespace string
	var legacyNamespace string
	var token string
	var tokenFile string
	var tokenStdin bool
	var contextName string
	var noVerify bool
	var asRefresh bool
	var enrollCode string

	cmd := &cobra.Command{
		Use:   "login [context-name]",
		Short: "Login and create/update a context (shortcut to 'rune context set')",
		Long: `Login and create/update a context.

This is a shortcut for 'rune context set' that creates or updates a context
and optionally sets it as the current context.

If context-name is not provided, it will use "default".
If --set-current is provided, the new context will become the current context.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if enrollCode == "" && token == "" && tokenFile == "" && !tokenStdin {
				return fmt.Errorf("must provide --token, --token-file, --token-stdin, or --enroll")
			}

			// Resolve --default-namespace, accepting deprecated --namespace as a fallback.
			// Cobra's MarkDeprecated already prints a deprecation notice when --namespace is set.
			if cmd.Flags().Changed("namespace") && !cmd.Flags().Changed("default-namespace") {
				defaultNamespace = legacyNamespace
			}

			// Set default context name
			if len(args) > 0 {
				contextName = args[0]
			} else {
				contextName = "default"
			}

			// Read token from file if specified
			if token == "" && tokenFile != "" {
				b, err := os.ReadFile(tokenFile)
				if err != nil {
					return fmt.Errorf("failed to read token file: %w", err)
				}
				token = strings.TrimSpace(string(b))
			}

			// Read token from stdin if requested. Designed for CI: callers
			// pipe the secret in (`echo "$TOKEN" | rune login --token-stdin`)
			// so it never appears on the process argv where it could be
			// captured by /proc, ps, shell history, or CI log scrubbers.
			if token == "" && tokenStdin {
				r := bufio.NewReader(cmd.InOrStdin())
				line, err := r.ReadString('\n')
				if err != nil && line == "" {
					return fmt.Errorf("failed to read token from stdin: %w", err)
				}
				token = strings.TrimSpace(line)
				if token == "" {
					return fmt.Errorf("empty token read from stdin")
				}
			}

			// Load existing config or create new one
			config, err := loadContextConfig()
			if err != nil {
				config = &ContextConfig{
					CurrentContext: contextName,
					Contexts:       make(map[string]Context),
				}
			}

			// Resolve the target server before dialing. An unset --server keeps
			// the target context's existing server; a brand-new context defaults
			// to localhost. Dials below use the target context's own TLS
			// settings (not the ambient current context's), so logging into
			// prod while "staging" is current uses prod's pin, not staging's.
			tctx := config.Contexts[contextName]
			if server == "" {
				if tctx.Server != "" {
					server = tctx.Server
				} else {
					server = fmt.Sprintf("localhost:%d", internalConfig.DefaultGRPCPort)
				}
			}
			errOut := cmd.ErrOrStderr()
			dialOpts := func(tok string) *client.ClientOptions {
				return loginDialOptions(server, tctx, tok)
			}
			// For a trust-hint on an untrusted cert: whether a CA was chosen
			// (changes the advice), how the user authenticated (enroll/refresh
			// can't re-run with --no-verify), and the credential flag to echo
			// back so the suggested verify command is runnable.
			caFileSet := dialOpts("").TLSCertFile != ""
			enrollOrRefresh := enrollCode != "" || asRefresh
			// The credential flag echoed into a runnable hint. A bare placeholder
			// word (not <token>, which the shell reads as redirection) for the
			// user to replace; the file path shell-quoted so a space or
			// metacharacter survives the paste. These are flag names, not secrets.
			credFlags := "--token TOKEN" //nolint:gosec // G101: flag name + placeholder, not a credential
			switch {
			case tokenStdin:
				credFlags = "--token-stdin" //nolint:gosec // G101: flag name, not a credential
			case tokenFile != "":
				credFlags = "--token-file " + shellSingleQuote(tokenFile)
			}
			connectErr := func(err error) error {
				return loginConnectError(server, contextName, credFlags, enrollOrRefresh, caFileSet, err)
			}
			dialNoAuth := func() (*client.Client, error) {
				o := dialOpts("")
				// No bearer, but the enrollment code / refresh grant in the RPC
				// body are secrets, so warn on a plaintext non-loopback dial —
				// honouring the target context's insecurePlaintext opt-out.
				if shouldWarnPlaintextSecret(o, tctx.InsecurePlaintext) {
					fmt.Fprintf(errOut, "warning: sending the enrollment/refresh secret over plaintext gRPC to %s\n", o.Address)
				}
				return loginDial(o)
			}

			// RUNE-201 refresh-grant login: exchange the grant for an initial
			// access token (this also verifies it), and store the rotated grant
			// so the client can transparently renew the session later.
			var refreshTokenVal string
			if enrollCode != "" {
				// Redeem a one-time enrollment code: the refresh secret is minted
				// server-side and returned directly to us — the admin who issued
				// the code never handled it.
				api, err := dialNoAuth()
				if err != nil {
					return connectErr(err)
				}
				defer api.Close()

				grantName, _ := os.Hostname()
				ac := generated.NewAuthServiceClient(api.Conn())
				rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				resp, err := ac.RedeemEnrollment(rctx, &generated.RedeemEnrollmentRequest{Code: enrollCode, GrantName: grantName})
				if err != nil {
					return fmt.Errorf("failed to redeem enrollment code: %w", err)
				}
				refreshTokenVal = resp.GetRefreshToken()
				token = resp.GetAccessToken()
				// Do NOT fall back to storing the refresh secret as the bearer:
				// FindRequestBearer rejects refresh-kind tokens. If only a refresh
				// grant came back (older server with no refresh manager), leave
				// Token empty and let the client mint an access token on first use.
				if token == "" && refreshTokenVal == "" {
					return fmt.Errorf("server returned no session credentials")
				}
			} else if asRefresh {
				api, err := dialNoAuth()
				if err != nil {
					return connectErr(err)
				}
				defer api.Close()

				ac := generated.NewAuthServiceClient(api.Conn())
				rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				resp, err := ac.Refresh(rctx, &generated.RefreshRequest{RefreshToken: token})
				if err != nil {
					return fmt.Errorf("failed to exchange refresh grant with server %s: %w", server, err)
				}
				refreshTokenVal = resp.GetRefreshToken()
				token = resp.GetAccessToken() // store the minted access token as the bearer
			} else if !noVerify {
				// Verify credentials with server before saving context, using
				// the target context's TLS settings and warning if the token
				// would cross a plaintext non-loopback link.
				o := dialOpts(token)
				warnPlaintextCredential(errOut, o, tctx.InsecurePlaintext, contextName)
				api, err := loginDial(o)
				if err != nil {
					return connectErr(err)
				}
				defer api.Close()

				ac := generated.NewAuthServiceClient(api.Conn())
				whoCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if _, err := ac.WhoAmI(whoCtx, &generated.WhoAmIRequest{}); err != nil {
					return fmt.Errorf("failed to verify credentials with server %s: %w", server, err)
				}
			}

			// Merge onto any existing context so logging in again keeps TLS
			// settings rather than silently dropping to plaintext. A changed
			// server invalidates the old pin, so clear it (shared with
			// `context set`). Store a grpcs:// scheme as a stripped host:port
			// plus an explicit tls: true (the dials above used the raw value,
			// scheme and all), so the saved form matches `context set`.
			ctx := clearPinOnServerChange(tctx, server, contextName)
			storedServer, schemeTLS := resolveSavedServer(tctx.Server, server)
			ctx.Server = storedServer
			if schemeTLS {
				ctx.TLS = true
			}
			ctx.Token = token
			ctx.RefreshToken = refreshTokenVal
			if defaultNamespace != "" {
				ctx.DefaultNamespace = defaultNamespace
			}

			config.Contexts[contextName] = ctx

			// Automatically switch to the new context
			config.CurrentContext = contextName

			// Save the configuration
			if err := saveContextConfig(config); err != nil {
				return fmt.Errorf("failed to save config: %w", err)
			}

			fmt.Printf("Context '%s' configured successfully and set as current context\n", contextName)

			return nil
		},
	}
	// Empty default: an unset --server keeps the target context's existing
	// server (a brand-new context falls back to localhost in RunE). A
	// localhost default here would force localhost on every pinned context.
	cmd.Flags().StringVar(&server, "server", "", "Rune gRPC server address (host:port); defaults to the context's server, else localhost")
	cmd.Flags().StringVar(&defaultNamespace, "default-namespace", "", "Default namespace stored in this context (used by future commands)")
	cmd.Flags().StringVar(&legacyNamespace, "namespace", "", "Deprecated: alias for --default-namespace")
	_ = cmd.Flags().MarkDeprecated("namespace", "use --default-namespace instead")
	cmd.Flags().StringVar(&token, "token", "", "Bearer token value")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Path to file containing the bearer token")
	cmd.Flags().BoolVar(&tokenStdin, "token-stdin", false, "Read the bearer token from stdin (recommended for CI)")
	cmd.Flags().BoolVar(&noVerify, "no-verify", false, "Skip server verification and just set the context")
	cmd.Flags().BoolVar(&asRefresh, "refresh", false, "Treat the provided token as a RUNE-201 refresh grant: exchange it for an access token and store it for transparent session renewal")
	cmd.Flags().StringVar(&enrollCode, "enroll", "", "Redeem a one-time enrollment code (from 'rune admin user enroll') to self-provision a session")
	return cmd
}
