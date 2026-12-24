package types

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ValidateEnvName refuses a name that a container can't be given as an
// environment variable. The error never repeats a name with a "=" in it, as
// that usually has the value in it too.
func ValidateEnvName(name string) error {
	if problem := envNameProblem(name); problem != "" {
		return NewValidationError("env: " + problem)
	}
	return nil
}

func envNameProblem(name string) string {
	switch {
	case name == "":
		return "a variable has no name"
	case strings.ContainsRune(name, 0):
		return "a variable name contains a NUL character"
	case strings.Contains(name, "="):
		return `a variable name contains "="; write it as "NAME: value"`
	}
	return ""
}

// QuoteEnvName returns name for use in an error message. See ValidateEnvName.
func QuoteEnvName(name string) string {
	if strings.Contains(name, "=") {
		return `(a name that contains "=")`
	}
	return strconv.Quote(name)
}

// collectServiceEnvNameErrors runs collectEnvNameErrors on one field of a service.
func collectServiceEnvNameErrors(field string, value *yaml.Node, errors *[]string) {
	switch {
	case field == "env":
		collectEnvNameErrors("", value, errors)
	case field == "initSteps" && value.Kind == yaml.SequenceNode:
		for i, step := range value.Content {
			for j := 0; step.Kind == yaml.MappingNode && j+1 < len(step.Content); j += 2 {
				if step.Content[j].Value == "env" {
					collectEnvNameErrors(fmt.Sprintf("initSteps[%d]: ", i), step.Content[j+1], errors)
				}
			}
		}
	}
}

// collectEnvNameErrors checks names as written. Decoding drops a null name, and
// only here is the line known.
func collectEnvNameErrors(where string, env *yaml.Node, errors *[]string) {
	if env.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(env.Content); i += 2 {
		key := env.Content[i]
		name := key.Value
		if key.Tag == "!!null" {
			name = ""
		}
		if problem := envNameProblem(name); problem != "" {
			*errors = append(*errors, fmt.Sprintf("%senv at line %d: %s", where, key.Line, problem))
		}
	}
}

// ValidateRestored is Validate for a service that was accepted before: it may
// have variable names that are refused now, and some of those work.
func (s *Service) ValidateRestored() error {
	rest := *s
	rest.Env = nil
	rest.InitSteps = slices.Clone(s.InitSteps)
	for i := range rest.InitSteps {
		rest.InitSteps[i].Env = nil
	}
	return rest.Validate()
}

func (s *ServiceSpec) validateEnvNames() error {
	if s.restored {
		return nil
	}
	return validateEnvNames(s.Env, s.InitSteps)
}

func validateEnvNames(env map[string]string, steps []InitStep) error {
	if err := checkEnvNames(env, nil); err != nil {
		return err
	}
	for i, step := range steps {
		if err := checkEnvNames(step.Env, nil); err != nil {
			return WrapValidationError(err, "initSteps[%d] (%s)", i, step.Name)
		}
	}
	return nil
}

// ValidateNewEnvNames checks only the names that stored doesn't have yet, so a
// service saved before names were checked can still be changed.
func (s *Service) ValidateNewEnvNames(stored *Service) error {
	if err := checkEnvNames(s.Env, stored.Env); err != nil {
		return err
	}
	storedSteps := make(map[string]map[string]string, len(stored.InitSteps))
	for _, step := range stored.InitSteps {
		storedSteps[step.Name] = step.Env
	}
	for i, step := range s.InitSteps {
		if err := checkEnvNames(step.Env, storedSteps[step.Name]); err != nil {
			return WrapValidationError(err, "initSteps[%d] (%s)", i, step.Name)
		}
	}
	return nil
}

func checkEnvNames(env, known map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(env)) { // the first error is always the same one
		if _, ok := known[name]; ok {
			continue
		}
		if err := ValidateEnvName(name); err != nil {
			return err
		}
	}
	return nil
}
