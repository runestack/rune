package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

// allowedPolicyFields names what a policy document may contain, for the error a
// strict parse raises on an unknown or misspelled field.
const allowedPolicyFields = "name, description, and rules (each rule: resource, verbs, namespace)"

func newAdminPolicyCreateCmd() *cobra.Command {
	var file string
	cmd := &cobra.Command{Use: "create", Short: "Create or update a policy",
		RunE: func(cmd *cobra.Command, args []string) error {
			if file == "" {
				return fmt.Errorf("--file is required")
			}
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			p, err := parsePolicyDocument(data)
			if err != nil {
				return fmt.Errorf("parse policy file %s: %w", file, err)
			}
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			ac := generated.NewAdminServiceClient(api.Conn())
			_, err = ac.PolicyCreate(context.Background(), &generated.PolicyCreateRequest{Policy: p})
			return err
		}}
	cmd.Flags().StringVar(&file, "file", "", "Path to policy JSON file")
	return cmd
}

// parsePolicyDocument decodes a policy JSON document strictly. A policy is a
// security grant, so an unknown or misspelled field is refused rather than
// silently dropped: a dropped `namespace` would leave a rule's namespace empty,
// which the authorizer reads as every namespace, so a typo there would widen the
// grant cluster-wide instead of pinning it to the one intended.
func parsePolicyDocument(data []byte) (*generated.Policy, error) {
	// A byte-order mark on a UTF-8 file would be read as part of the first key;
	// drop it so a BOM-prefixed file parses as the same document.
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))

	// A policy file is a single JSON object. Content after it — a second document,
	// or stray text — is refused, not silently ignored: the ignored part could be
	// the rule that pins a grant, and a lenient decoder stored only the first.
	dec := json.NewDecoder(bytes.NewReader(data))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("a policy file must contain a single JSON object; remove anything after the first")
	}

	// An explicit empty or null rule namespace is indistinguishable from an omitted
	// one once decoded (both land as ""), yet it reads as every namespace. Refuse it
	// on the raw bytes, where the two can still be told apart.
	if err := refuseEmptyRuleNamespace(raw); err != nil {
		return nil, err
	}

	// protojson refuses an unknown or duplicate field; encoding/json's
	// DisallowUnknownFields catches neither duplicates (last wins) nor a repeated
	// `"namespace"` whose last value is empty.
	var p generated.Policy
	if err := protojson.Unmarshal(raw, &p); err != nil {
		if strings.Contains(err.Error(), "unknown field") {
			return nil, fmt.Errorf("%w (a policy file accepts only %s)", err, allowedPolicyFields)
		}
		return nil, err
	}
	return &p, nil
}

// refuseEmptyRuleNamespace rejects a rule that sets its namespace to "" or null
// (as opposed to leaving it out). Both decode to the empty string, which the
// authorizer reads as every namespace; "*" is the explicit way to say that.
func refuseEmptyRuleNamespace(doc json.RawMessage) error {
	var d struct {
		// A map per rule, not a struct, so a present-but-null namespace is seen as
		// present: JSON null would nil a *json.RawMessage field and read as absent
		// (= the legitimate cluster-wide case).
		Rules []map[string]json.RawMessage `json:"rules"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil // a malformed document is reported by the typed parse
	}
	for i, r := range d.Rules {
		ns, ok := r["namespace"]
		if !ok {
			continue
		}
		switch tok := strings.TrimSpace(string(ns)); tok {
		case `""`, `null`:
			return fmt.Errorf("rule %d sets namespace to %s; omit it or use \"*\" to mean all namespaces", i+1, tok)
		}
	}
	return nil
}

func newAdminPolicyListCmd() *cobra.Command {
	return &cobra.Command{Use: "list", Short: "List policies", RunE: func(cmd *cobra.Command, args []string) error {
		api, err := newAPIClient("", "")
		if err != nil {
			return err
		}
		defer api.Close()
		ac := generated.NewAdminServiceClient(api.Conn())
		resp, err := ac.PolicyList(context.Background(), &generated.PolicyListRequest{})
		if err != nil {
			return err
		}
		for _, p := range resp.Policies {
			fmt.Println(p.Name)
		}
		return nil
	}}
}

func newAdminPolicyGetCmd() *cobra.Command {
	return &cobra.Command{Use: "get <name>", Short: "Get a policy", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		api, err := newAPIClient("", "")
		if err != nil {
			return err
		}
		defer api.Close()
		ac := generated.NewAdminServiceClient(api.Conn())
		resp, err := ac.PolicyGet(context.Background(), &generated.PolicyGetRequest{Name: name})
		if err != nil {
			return err
		}
		printPolicy(cmd.OutOrStdout(), resp.GetPolicy())
		return nil
	}}
}

// printPolicy writes a policy so an admin can read back what each rule grants.
// The scope matters most: a rule with no namespace (or "*") applies everywhere,
// so it is spelled out as "all namespaces" rather than shown as a blank, which
// would read like a rule scoped to nothing.
func printPolicy(w io.Writer, p *generated.Policy) {
	if p == nil {
		fmt.Fprintln(w, "(no policy returned)")
		return
	}
	fmt.Fprintf(w, "Policy: %s", p.GetName())
	if p.GetBuiltin() {
		fmt.Fprint(w, " (built-in)")
	}
	fmt.Fprintln(w)
	if d := p.GetDescription(); d != "" {
		fmt.Fprintf(w, "Description: %s\n", d)
	}
	if len(p.GetRules()) == 0 {
		fmt.Fprintln(w, "Rules: (none)")
		return
	}
	fmt.Fprintln(w, "Rules:")
	for _, r := range p.GetRules() {
		verbs := strings.Join(r.GetVerbs(), ", ")
		if verbs == "" {
			verbs = "(no verbs)"
		}
		fmt.Fprintf(w, "  - %s [%s] in %s\n", r.GetResource(), verbs, policyRuleScope(r.GetNamespace()))
	}
}

// policyRuleScope renders a rule's namespace scope. An empty namespace and "*"
// both match every namespace in the authorizer, so both read as "all namespaces".
func policyRuleScope(ns string) string {
	if ns == "" || ns == "*" {
		return "all namespaces"
	}
	return fmt.Sprintf("namespace %q", ns)
}

func newAdminPolicyDeleteCmd() *cobra.Command {
	return &cobra.Command{Use: "delete <name>", Short: "Delete a policy", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		api, err := newAPIClient("", "")
		if err != nil {
			return err
		}
		defer api.Close()
		ac := generated.NewAdminServiceClient(api.Conn())
		_, err = ac.PolicyDelete(context.Background(), &generated.PolicyDeleteRequest{Name: name})
		return err
	}}
}

func newAdminPolicyAttachCmd() *cobra.Command {
	var subject, subjectType, policy string
	cmd := &cobra.Command{Use: "attach", Short: "Attach a policy to a subject",
		RunE: func(cmd *cobra.Command, args []string) error {
			if subject == "" || policy == "" {
				return fmt.Errorf("--subject and --policy are required")
			}
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			ac := generated.NewAdminServiceClient(api.Conn())
			_, err = ac.PolicyAttachToSubject(context.Background(), &generated.PolicyAttachToSubjectRequest{SubjectName: subject, SubjectKind: subjectType, PolicyName: policy})
			return err
		}}
	cmd.Flags().StringVar(&subject, "subject", "", "Subject name")
	cmd.Flags().StringVar(&subjectType, "subject-type", "user", "Subject type (user|service)")
	cmd.Flags().StringVar(&policy, "policy", "", "Policy name or id")
	return cmd
}

func newAdminPolicyDetachCmd() *cobra.Command {
	var subject, subjectType, policy string
	cmd := &cobra.Command{Use: "detach", Short: "Detach a policy from a subject",
		RunE: func(cmd *cobra.Command, args []string) error {
			if subject == "" || policy == "" {
				return fmt.Errorf("--subject and --policy are required")
			}
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			ac := generated.NewAdminServiceClient(api.Conn())
			_, err = ac.PolicyDetachFromSubject(context.Background(), &generated.PolicyDetachFromSubjectRequest{SubjectName: subject, SubjectKind: subjectType, PolicyName: policy})
			return err
		}}
	cmd.Flags().StringVar(&subject, "subject", "", "Subject name")
	cmd.Flags().StringVar(&subjectType, "subject-type", "user", "Subject type (user|service)")
	cmd.Flags().StringVar(&policy, "policy", "", "Policy name or id")
	return cmd
}
