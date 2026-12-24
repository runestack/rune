package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// ContextConfig represents the structure of the Rune config file
type ContextConfig struct {
	CurrentContext string             `yaml:"current-context"`
	Contexts       map[string]Context `yaml:"contexts"`
}

// Context represents a single context configuration
type Context struct {
	Server           string `yaml:"server"`
	Token            string `yaml:"token"`
	DefaultNamespace string `yaml:"defaultNamespace,omitempty"`
	// RefreshToken is the RUNE-201 refresh grant. When present, the client
	// transparently renews Token on Unauthenticated and rewrites both here.
	RefreshToken string `yaml:"refreshToken,omitempty"`

	// TLS turns on gRPC-over-TLS for this context. A grpcs:// server URL
	// implies it.
	TLS bool `yaml:"tls,omitempty"`
	// CAFingerprint pins the server certificate's SPKI fingerprint
	// ("sha256:<hex>"), the shape runed logs and `rune context trust`
	// records. The right anchor for runed's self-signed, IP-addressed cert.
	CAFingerprint string `yaml:"caFingerprint,omitempty"`
	// CAFile is a PEM bundle to verify the server against instead of a pin,
	// for a cert from a private CA. Pin takes precedence if both are set.
	CAFile string `yaml:"caFile,omitempty"`
	// InsecurePlaintext acknowledges sending credentials over plaintext to a
	// non-loopback server; without it the CLI warns on every such call.
	InsecurePlaintext bool `yaml:"insecurePlaintext,omitempty"`
}

// persistRefreshedTokens writes rotated session credentials back to the current
// context (RUNE-201). Used as the client's OnRefresh callback so transparent
// refreshes survive across CLI invocations. Best-effort: a save failure is
// returned to the caller, which logs but does not fail the in-flight request.
func persistRefreshedTokens(accessToken, refreshToken string) error {
	cfg, err := loadContextConfig()
	if err != nil {
		return err
	}
	ctx, ok := cfg.Contexts[cfg.CurrentContext]
	if !ok {
		return fmt.Errorf("current context %q not found", cfg.CurrentContext)
	}
	ctx.Token = accessToken
	if refreshToken != "" {
		ctx.RefreshToken = refreshToken
	}
	cfg.Contexts[cfg.CurrentContext] = ctx
	return saveContextConfig(cfg)
}

func newContextCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "context",
		Short: "Manage Rune CLI contexts (server, token, default namespace)",
		Long: `Manage Rune CLI contexts.

A context bundles the server address, bearer token, and default
namespace used by every Rune CLI command. Use this group to:

- View the current context
- Set or update a context
- Switch between contexts
- List or delete contexts`,
	}

	cmd.AddCommand(newContextViewCmd())
	cmd.AddCommand(newContextSetCmd())
	cmd.AddCommand(newContextUseCmd())
	cmd.AddCommand(newContextListCmd())
	cmd.AddCommand(newContextDeleteCmd())
	cmd.AddCommand(newContextTrustCmd())

	return cmd
}

func newContextViewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "view",
		Short: "View current configuration",
		RunE: func(cmd *cobra.Command, args []string) error {
			config, err := loadContextConfig()
			if err != nil {
				return fmt.Errorf("failed to load config: %w", err)
			}

			fmt.Printf("Current Context: %s\n", config.CurrentContext)
			fmt.Println()

			if currentCtx, exists := config.Contexts[config.CurrentContext]; exists {
				fmt.Printf("Server: %s\n", currentCtx.Server)
				fmt.Printf("Token: %s...\n", maskToken(currentCtx.Token))
				if currentCtx.DefaultNamespace != "" {
					fmt.Printf("Default Namespace: %s\n", currentCtx.DefaultNamespace)
				}
			} else {
				fmt.Println("Current context not found in configuration")
			}

			return nil
		},
	}

	return cmd
}

func newContextSetCmd() *cobra.Command {
	var server string
	var token string
	var tokenFile string
	var namespace string

	cmd := &cobra.Command{
		Use:   "set [context-name]",
		Short: "Set or update a context configuration",
		Long: `Set or update a context configuration.

If context-name is not provided, it will use "default".
You must provide --server and --token (or --token-file) to configure the context.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			contextName := "default"
			if len(args) > 0 {
				contextName = args[0]
			}

			if server == "" {
				return fmt.Errorf("--server is required")
			}
			if token == "" && tokenFile == "" {
				return fmt.Errorf("must provide --token or --token-file")
			}

			// Read token from file if specified
			if token == "" && tokenFile != "" {
				b, err := os.ReadFile(tokenFile)
				if err != nil {
					return fmt.Errorf("failed to read token file: %w", err)
				}
				token = strings.TrimSpace(string(b))
			}

			// Load existing config or create new one
			config, err := loadContextConfig()
			if err != nil {
				config = &ContextConfig{
					CurrentContext: contextName,
					Contexts:       make(map[string]Context),
				}
			}

			// Normalize the server for storage. A grpcs://scheme is stripped to
			// host:port and turned into an explicit tls: true (matching `rune
			// login`), and a legacy grpcs:// stored for the same host is carried
			// over — otherwise the scheme would be dropped and the TLS lost.
			normalizedServer, schemeTLS := resolveSavedServer(config.Contexts[contextName].Server, server)

			// Merge onto the existing context so re-running `context set`
			// keeps fields it doesn't manage — TLS, pin, CA file. A changed
			// server invalidates the old pin (bound to the old host), so clear
			// it. An empty --default-namespace leaves the stored one untouched.
			ctx := clearPinOnServerChange(config.Contexts[contextName], normalizedServer, contextName)
			ctx.Server = normalizedServer
			if schemeTLS {
				ctx.TLS = true
			}
			ctx.Token = token
			if namespace != "" {
				ctx.DefaultNamespace = namespace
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

	cmd.Flags().StringVar(&server, "server", "", "Rune API server URL (required)")
	cmd.Flags().StringVar(&token, "token", "", "Bearer token value")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Path to file containing the bearer token")
	cmd.Flags().StringVar(&namespace, "default-namespace", "", "Optional default namespace")

	return cmd
}

func newContextUseCmd() *cobra.Command {
	var defaultNamespace string
	cmd := &cobra.Command{
		Use:   "use [context-name]",
		Short: "Switch to a different context",
		Long: `Switch to a different context.

This command changes the current context to the specified one.
The context must already exist in your configuration.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			contextName := args[0]

			config, err := loadContextConfig()
			if err != nil {
				return fmt.Errorf("failed to load config: %w", err)
			}

			if _, exists := config.Contexts[contextName]; !exists {
				return fmt.Errorf("context '%s' does not exist. Use 'rune context set %s' to create it first", contextName, contextName)
			}

			// Optionally update default namespace on the selected context
			if strings.TrimSpace(defaultNamespace) != "" {
				ctx := config.Contexts[contextName]
				ctx.DefaultNamespace = defaultNamespace
				config.Contexts[contextName] = ctx
			}

			config.CurrentContext = contextName

			if err := saveContextConfig(config); err != nil {
				return fmt.Errorf("failed to save config: %w", err)
			}

			fmt.Printf("Switched to context '%s'\n", contextName)
			return nil
		},
	}

	cmd.Flags().StringVar(&defaultNamespace, "default-namespace", "", "Set default namespace for this context")
	return cmd
}

func newContextListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List all available contexts",
		RunE: func(cmd *cobra.Command, args []string) error {
			config, err := loadContextConfig()
			if err != nil {
				return fmt.Errorf("failed to load config: %w", err)
			}

			if len(config.Contexts) == 0 {
				fmt.Println("No contexts configured")
				return nil
			}

			fmt.Printf("Available contexts:\n")
			for name, ctx := range config.Contexts {
				marker := " "
				if name == config.CurrentContext {
					marker = "*"
				}
				fmt.Printf("%s %s\n", marker, name)
				fmt.Printf("    Server: %s\n", ctx.Server)
				fmt.Printf("    Token: %s...\n", maskToken(ctx.Token))
				if ctx.DefaultNamespace != "" {
					fmt.Printf("    Default Namespace: %s\n", ctx.DefaultNamespace)
				}
				fmt.Println()
			}

			return nil
		},
	}

	return cmd
}

func newContextDeleteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delete [context-name]",
		Short: "Delete a context",
		Long: `Delete a context from your configuration.

You cannot delete the current context. Switch to a different context first.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			contextName := args[0]

			config, err := loadContextConfig()
			if err != nil {
				return fmt.Errorf("failed to load config: %w", err)
			}

			if _, exists := config.Contexts[contextName]; !exists {
				return fmt.Errorf("context '%s' does not exist", contextName)
			}

			if contextName == config.CurrentContext {
				return fmt.Errorf("cannot delete current context '%s'. Switch to a different context first", contextName)
			}

			delete(config.Contexts, contextName)

			if err := saveContextConfig(config); err != nil {
				return fmt.Errorf("failed to save config: %w", err)
			}

			fmt.Printf("Context '%s' deleted successfully\n", contextName)
			return nil
		},
	}

	return cmd
}

// loadContextConfig loads the context configuration from file
func loadContextConfig() (*ContextConfig, error) {
	configPath := getConfigPath()

	data, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return &ContextConfig{
				CurrentContext: "default",
				Contexts:       make(map[string]Context),
			}, nil
		}
		return nil, err
	}

	var config ContextConfig
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}
	if config.Contexts == nil { // an empty file, or "contexts:" without a value
		config.Contexts = make(map[string]Context)
	}

	return &config, nil
}

// saveContextConfig saves the context configuration to file
func saveContextConfig(config *ContextConfig) error {
	configPath := getConfigPath()

	// Ensure directory exists
	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	data, err := yaml.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}

	if err := os.WriteFile(configPath, data, 0600); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	// WriteFile only sets the mode when it creates the file; an existing config
	// (or a mounted one) keeps its old, possibly looser, mode. Tighten it to 0600
	// when it's a regular file we own. Best effort: a mount we can't chmod, or a
	// non-regular file, is left as-is rather than failing the save.
	if fi, err := os.Stat(configPath); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm() != 0600 {
		_ = os.Chmod(configPath, 0600)
	}

	return nil
}

// getConfigPath returns the path to the config file
func getConfigPath() string {
	if cfgFile != "" {
		return cfgFile
	}
	if envPath, ok := os.LookupEnv("RUNE_CLI_CONFIG"); ok && envPath != "" {
		return envPath
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "./.rune/config.yaml"
	}

	return filepath.Join(home, ".rune", "config.yaml")
}
