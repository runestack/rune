package manager

import "sync"

// Resolved registry credentials are held here, in memory, instead of in
// viper. Startup resolves fromSecret references and ${ENV} placeholders into
// real credentials for the image puller; keeping them out of viper means
// viper's docker.registries stays exactly as the operator wrote it, so an
// admin registry edit (which calls viper.WriteConfig) can never serialize a
// resolved secret into the plaintext runefile.
var (
	resolvedRegMu sync.RWMutex
	resolvedRegs  []map[string]any
)

// SetResolvedRegistries records the credentials the image puller should use.
// Called once at startup, after secret resolution. Passing nil clears them
// (tests reset this way, since the holder is process-global).
func SetResolvedRegistries(regs []map[string]any) {
	resolvedRegMu.Lock()
	defer resolvedRegMu.Unlock()
	resolvedRegs = regs
}

// GetResolvedRegistries returns the resolved credentials and whether startup
// ran the resolver. When it did not, callers fall back to viper's
// docker.registries (the path tests and nodes without registry bootstrap take).
// Startup always records a non-nil slice — empty when every entry was skipped —
// so nil unambiguously means the resolver never ran, not "resolved to nothing".
func GetResolvedRegistries() ([]map[string]any, bool) {
	resolvedRegMu.RLock()
	defer resolvedRegMu.RUnlock()
	return resolvedRegs, resolvedRegs != nil
}
