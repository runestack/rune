package types

import "strconv"

// ServiceNetworkPolicy represents a network policy embedded in a service spec.
type ServiceNetworkPolicy struct {
	// Ingress rules (traffic coming into the service)
	Ingress []IngressRule `json:"ingress,omitempty" yaml:"ingress,omitempty"`

	// Egress rules (traffic going out from the service)
	Egress []EgressRule `json:"egress,omitempty" yaml:"egress,omitempty"`
}

// Validate checks if a service network policy is valid.
func (s *ServiceNetworkPolicy) Validate() error {
	// An explicit empty list (`ingress: []`) is not the same as leaving the field
	// out. It adds no rule, so it restricts nothing — the same as an open service
	// — yet it reads as if it meant "allow no one". Refuse it so the intent is
	// written plainly. A field left out (a nil slice) is the deliberate open case.
	if s.Ingress != nil && len(s.Ingress) == 0 {
		return NewValidationError("networkPolicy.ingress is an empty list, which does not restrict anything. Remove it to leave the service open, or list who may connect.")
	}
	if s.Egress != nil && len(s.Egress) == 0 {
		return NewValidationError("networkPolicy.egress is an empty list, which does not restrict anything. Remove it to leave the service open, or list where it may connect.")
	}
	// Validate each ingress rule
	for i := range s.Ingress {
		if len(s.Ingress[i].From) == 0 {
			return NewValidationError("ingress rule at index " + strconv.Itoa(i) + " must specify 'from' peers")
		}
		for j := range s.Ingress[i].From {
			if err := validatePeer(s.Ingress[i].From[j], "ingress", i, j); err != nil {
				return err
			}
		}
	}
	// Validate each egress rule
	for i := range s.Egress {
		if len(s.Egress[i].To) == 0 {
			return NewValidationError("egress rule at index " + strconv.Itoa(i) + " must specify 'to' peers")
		}
		for j := range s.Egress[i].To {
			if err := validatePeer(s.Egress[i].To[j], "egress", i, j); err != nil {
				return err
			}
		}
	}
	return nil
}

// validatePeer enforces the rules on a single ingress/egress peer: it names at
// least one selector, and it does not mix a cidr with an identity selector.
func validatePeer(p NetworkPolicyPeer, dir string, rule, idx int) error {
	where := dir + " peer at index " + strconv.Itoa(idx) + " in rule " + strconv.Itoa(rule)
	if p.Service == "" && p.Namespace == "" && len(p.ServiceSelector) == 0 && p.CIDR == "" {
		return NewValidationError(where + " must specify service, namespace, serviceSelector, or cidr")
	}
	// cidr selects by address; service / namespace / serviceSelector select by
	// identity. When both are set on one peer only the cidr takes effect, so the
	// identity selector is silently dropped — refuse it, and have the two written
	// as separate peers so each is honoured.
	if p.CIDR != "" && (p.Service != "" || p.Namespace != "" || len(p.ServiceSelector) > 0) {
		return NewValidationError(where + " sets cidr together with service, namespace, or serviceSelector; only cidr takes effect. Write the cidr and the other selector as two separate peers.")
	}
	return nil
}

type IngressRule struct {
	From  []NetworkPolicyPeer `json:"from" yaml:"from"`
	Ports []string            `json:"ports,omitempty" yaml:"ports,omitempty"`
}

type EgressRule struct {
	To    []NetworkPolicyPeer `json:"to" yaml:"to"`
	Ports []string            `json:"ports,omitempty" yaml:"ports,omitempty"`
}

type NetworkPolicyPeer struct {
	Service string `json:"service,omitempty" yaml:"service,omitempty"`
	// Namespace defaults to the policy's own when Service is set. "*" matches
	// every namespace.
	Namespace       string            `json:"namespace,omitempty" yaml:"namespace,omitempty"`
	ServiceSelector map[string]string `json:"serviceSelector,omitempty" yaml:"serviceSelector,omitempty"`
	CIDR            string            `json:"cidr,omitempty" yaml:"cidr,omitempty"`
}
