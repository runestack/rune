// Environment preparation and {{...}} template interpolation against
// secrets/configmaps. Split from instance_controller.go (RUNE-311).

package instance

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
)

// envResolver owns environment preparation and {{...}} template
// interpolation. It depends on the secret/config repos alone (RUNE-311
// Phase 2), so it is constructible — and unit-testable — without an
// instanceController.
type envResolver struct {
	secretRepo *repos.SecretRepo
	configRepo *repos.ConfigmapRepo
}

func newEnvResolver(secretRepo *repos.SecretRepo, configRepo *repos.ConfigmapRepo) *envResolver {
	return &envResolver{secretRepo: secretRepo, configRepo: configRepo}
}

// Thin delegators: lifecycle code and existing tests call these on the
// controller; the logic lives on envResolver.
func (c *Controller) prepareEnvVars(ctx context.Context, service *types.Service, instance *types.Instance) (map[string]string, error) {
	return c.env.prepareEnvVars(ctx, service, instance)
}

func (c *Controller) interpolateEnv(ctx context.Context, value, defaultNamespace string) (string, error) {
	return c.env.interpolateEnv(ctx, value, defaultNamespace)
}

// prepareEnvVars prepares environment variables for an instance
func (r *envResolver) prepareEnvVars(ctx context.Context, service *types.Service, instance *types.Instance) (map[string]string, error) {
	envVars, _, err := r.resolveEnvVars(ctx, service, instance)
	return envVars, err
}

// resolveEnvVars is prepareEnvVars that also returns the secret values it used.
func (r *envResolver) resolveEnvVars(ctx context.Context, service *types.Service, instance *types.Instance) (envVars map[string]string, secrets []string, err error) {
	envVars = make(map[string]string)

	// 1) Import from envFrom sources in order
	secrets, err = r.importEnvFrom(ctx, service.EnvFrom, envVars)
	if err != nil {
		return nil, nil, err
	}

	// 2) Add service-defined environment variables with interpolation (override imported)
	for _, key := range slices.Sorted(maps.Keys(service.Env)) { // the first error is always the same one
		value := service.Env[key]
		resolved, used, err := r.interpolate(ctx, value, service.Namespace)
		secrets = append(secrets, used...)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to interpolate env %s: %w", types.QuoteEnvName(key), err)
		}
		envVars[key] = resolved
		// A short one is only recognized as a whole value, not inside a URL.
		if slices.ContainsFunc(used, func(v string) bool { return !utils.HiddenAnywhere(v) }) {
			secrets = append(secrets, resolved)
		}
	}

	// Add built-in environment variables
	envVars["RUNE_SERVICE_NAME"] = service.Name
	envVars["RUNE_SERVICE_NAMESPACE"] = service.Namespace
	envVars["RUNE_INSTANCE_ID"] = instance.ID

	// Add normalized environment variables (for compatibility)
	serviceName := strings.ToUpper(service.Name)
	serviceName = strings.ReplaceAll(serviceName, "-", "_")

	envVars[fmt.Sprintf("%s_SERVICE_HOST", serviceName)] = fmt.Sprintf("%s.%s.rune", service.Name, service.Namespace)

	// Add port-related environment variables
	for _, port := range service.Ports {
		portName := strings.ToUpper(port.Name)
		portName = strings.ReplaceAll(portName, "-", "_")

		envVars[fmt.Sprintf("%s_SERVICE_PORT_%s", serviceName, portName)] = fmt.Sprintf("%d", port.Port)

		// If this is the first port, also set the default port
		if len(envVars[fmt.Sprintf("%s_SERVICE_PORT", serviceName)]) == 0 {
			envVars[fmt.Sprintf("%s_SERVICE_PORT", serviceName)] = fmt.Sprintf("%d", port.Port)
		}
	}

	return envVars, secrets, nil
}

// importEnvFrom adds the keys of sources to envVars, in order, and returns the
// secret values among them.
func (r *envResolver) importEnvFrom(ctx context.Context, sources []types.EnvFromSource, envVars map[string]string) (secrets []string, err error) {
	for _, src := range sources {
		var data map[string]string
		if src.SecretName != "" {
			sec, err := r.secretRepo.Get(ctx, src.Namespace, src.SecretName)
			if err != nil {
				return nil, fmt.Errorf("envFrom secret %s.%s: %w", src.Namespace, src.SecretName, err)
			}
			data = sec.Data
			secrets = slices.AppendSeq(secrets, maps.Values(data))
		} else if src.ConfigmapName != "" {
			cfg, err := r.configRepo.Get(ctx, src.Namespace, src.ConfigmapName)
			if err != nil {
				return nil, fmt.Errorf("envFrom configmap %s.%s: %w", src.Namespace, src.ConfigmapName, err)
			}
			data = cfg.Data
		}
		for k, v := range data {
			key := k
			if src.Prefix != "" {
				key = src.Prefix + key
			}
			if !isValidEnvKey(key) {
				return nil, fmt.Errorf("invalid environment variable name from envFrom: %s", types.QuoteEnvName(key))
			}
			envVars[key] = v
		}
	}
	return secrets, nil
}

// isValidEnvKey checks if key matches ^[A-Z_][A-Z0-9_]*$
func isValidEnvKey(key string) bool {
	if len(key) == 0 {
		return false
	}
	// First char: A-Z or _
	c0 := key[0]
	if !((c0 >= 'A' && c0 <= 'Z') || c0 == '_') {
		return false
	}
	for i := 1; i < len(key); i++ {
		c := key[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// interpolateEnv resolves template variables in the format {{type:reference}} using the controller's repos
func (r *envResolver) interpolateEnv(ctx context.Context, value, defaultNamespace string) (string, error) {
	resolved, _, err := r.interpolate(ctx, value, defaultNamespace)
	return resolved, err
}

// interpolate is interpolateEnv that also returns the secret values it used.
func (r *envResolver) interpolate(ctx context.Context, value, defaultNamespace string) (result string, secrets []string, err error) {
	// Check if the value contains template syntax
	if !strings.Contains(value, "{{") || !strings.Contains(value, "}}") {
		// No template syntax, return as-is
		return value, nil, nil
	}

	// Find all template variables and replace them
	result = value
	start := 0
	for {
		openIdx := strings.Index(result[start:], "{{")
		if openIdx == -1 {
			break
		}
		openIdx += start

		closeIdx := strings.Index(result[openIdx:], "}}")
		if closeIdx == -1 {
			break
		}
		closeIdx += openIdx

		// Extract the template variable content and trim whitespace inside the braces
		templateVar := trimWhitespaces(result[openIdx+2 : closeIdx])

		// Resolve the template variable
		resolvedValue, kind, err := r.resolveTemplateVariable(ctx, templateVar, defaultNamespace)
		if err != nil {
			return "", nil, fmt.Errorf("failed to resolve template variable %s: %w", templateVar, err)
		}
		if kind == types.ResourceTypeSecret {
			secrets = append(secrets, resolvedValue)
		}

		// Replace the template variable with the resolved value
		result = result[:openIdx] + resolvedValue + result[closeIdx+2:]

		// Update start position for next iteration
		start = openIdx + len(resolvedValue)
	}

	return result, secrets, nil
}

// resolveTemplateVariable parses and resolves a single template variable
func (r *envResolver) resolveTemplateVariable(ctx context.Context, templateVar, defaultNamespace string) (value string, kind types.ResourceType, err error) {
	// Parse the template variable as a resource reference
	resourceRef, err := types.ParseResourceRefWithDefaultNamespace(templateVar, defaultNamespace)
	if err != nil {
		return "", "", fmt.Errorf("failed to parse template variable %s: %w", templateVar, err)
	}

	// Fail fast if no key is specified - we need a key to extract a value
	if !resourceRef.HasKey() {
		return "", "", fmt.Errorf("template variable must include a key for interpolation: %s", templateVar)
	}

	// Resolve the resource reference
	switch resourceRef.Type {
	case types.ResourceTypeSecret:
		value, err = r.resolveSecretValue(ctx, resourceRef)
	case types.ResourceTypeConfigmap:
		value, err = r.resolveConfigmapValue(ctx, resourceRef)
	default:
		return "", "", fmt.Errorf("unsupported resource type %s in template variable: %s", resourceRef.Type, templateVar)
	}
	return value, resourceRef.Type, err
}

// resolveSecretValue fetches and extracts a value from a secret
func (r *envResolver) resolveSecretValue(ctx context.Context, resourceRef types.ResourceRef) (string, error) {
	sec, err := r.secretRepo.Get(ctx, resourceRef.Namespace, resourceRef.Name)
	if err != nil {
		return "", fmt.Errorf("get secret %s.%s: %w", resourceRef.Namespace, resourceRef.Name, err)
	}
	if sec.Data == nil {
		return "", fmt.Errorf("secret %s.%s has no data", resourceRef.Namespace, resourceRef.Name)
	}
	v, ok := sec.Data[resourceRef.Key]
	if !ok {
		return "", fmt.Errorf("key %s not found in secret %s.%s", resourceRef.Key, resourceRef.Namespace, resourceRef.Name)
	}
	return v, nil
}

// resolveConfigmapValue fetches and extracts a value from a configmap
func (r *envResolver) resolveConfigmapValue(ctx context.Context, resourceRef types.ResourceRef) (string, error) {
	cfg, err := r.configRepo.Get(ctx, resourceRef.Namespace, resourceRef.Name)
	if err != nil {
		return "", fmt.Errorf("get configmap %s.%s: %w", resourceRef.Namespace, resourceRef.Name, err)
	}
	if cfg.Data == nil {
		return "", fmt.Errorf("configmap %s.%s has no data", resourceRef.Namespace, resourceRef.Name)
	}
	v, ok := cfg.Data[resourceRef.Key]
	if !ok {
		return "", fmt.Errorf("key %s not found in configmap %s.%s", resourceRef.Key, resourceRef.Namespace, resourceRef.Name)
	}
	return v, nil
}
