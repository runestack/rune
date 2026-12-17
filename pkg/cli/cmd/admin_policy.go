package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/spf13/cobra"
)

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
			// Expect a minimal YAML with name/description/rules; for MVP, parse via generated structs if using JSON, otherwise require JSON
			// To keep simple, use JSON input for now
			var p generated.Policy
			if err := json.Unmarshal(data, &p); err != nil {
				return err
			}
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			ac := generated.NewAdminServiceClient(api.Conn())
			_, err = ac.PolicyCreate(context.Background(), &generated.PolicyCreateRequest{Policy: &p})
			return err
		}}
	cmd.Flags().StringVar(&file, "file", "", "Path to policy JSON/YAML file")
	return cmd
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
