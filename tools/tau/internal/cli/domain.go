package cli

import (
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
)

// domainCommand prints the TXT record that proves a custom domain is the
// project's, which a deploy declaring a zone is refused until it is set, and the
// domain the cloud gave a deployment.
func domainCommand(env Env) *cobra.Command {
	claim := &cobra.Command{
		Use:   "claim <fqdn>",
		Short: "print the TXT record to set so the cloud serves fqdn for the project",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			fqdn := strings.TrimSuffix(strings.ToLower(arg(args, 0)), ".")
			if fqdn == "" {
				return errors.New("a domain is required")
			}
			id, err := projectID(cmd)
			if err != nil {
				return err
			}
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			c, err := cl.ClaimDomain(cmd.Context(), id, fqdn)
			if err != nil {
				return err
			}
			t := theme(env)
			text := fmt.Sprintf("%s\n  %s  %s  %s\n", t.Title.Render("set this record at "+fqdn+"'s DNS"),
				t.Accent.Render(c.Entry), strings.ToUpper(c.Type), c.Token)
			return emit(cmd, env, c, text)
		},
	}
	addDir(claim)
	addProject(claim)

	generated := &cobra.Command{
		Use:   "generated",
		Short: "print the domain the cloud gave an environment, which its generated names sit under",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := projectID(cmd)
			if err != nil {
				return err
			}
			e, err := environment(cmd, env)
			if err != nil {
				return err
			}
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			d, err := cl.Generated(cmd.Context(), id, e)
			if connect.CodeOf(err) == connect.CodeNotFound {
				return fmt.Errorf("%s has no generated domain: the cloud gives one on its first deploy, or you hold no role on this project", e)
			}
			if err != nil {
				return err
			}
			t := theme(env)
			return emit(cmd, env, d, fmt.Sprintf("%s\n  %s\n", t.Title.Render(e+"'s generated domain"), t.Accent.Render(d.Fqdn)))
		},
	}
	addDir(generated)
	addProject(generated)
	addEnv(generated)

	srv := &cobra.Command{
		Use:   "srv <proxy>",
		Short: "print the name a proxy's port is looked up at, in SRV records",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := arg(args, 0)
			if name == "" {
				return errors.New("a proxy is required: its name, or scope/name")
			}
			p, err := configuration(cmd, proxyKind)
			if err != nil {
				return err
			}
			proxy, err := p.IDOf(proxyKind, name)
			if err != nil {
				return err
			}
			id, err := projectID(cmd)
			if err != nil {
				return err
			}
			e, err := environment(cmd, env)
			if err != nil {
				return err
			}
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			s, err := cl.Srv(cmd.Context(), id, e, proxy)
			if connect.CodeOf(err) == connect.CodeNotFound {
				return fmt.Errorf("%s has no SRV name in %s: the cloud gives one when it deploys the proxy, or you hold no role on this project", name, e)
			}
			if err != nil {
				return err
			}
			t := theme(env)
			return emit(cmd, env, s, fmt.Sprintf("%s\n  %s\n", t.Title.Render(name+"'s SRV name in "+e), t.Accent.Render(s.Fqdn)))
		},
	}
	addDir(srv)
	addProject(srv)
	addEnv(srv)

	root := &cobra.Command{
		Use:   "domain",
		Short: "prove a custom domain is the project's, or read the names the cloud gave it",
	}
	root.AddCommand(claim, generated, srv)
	return root
}

const proxyKind = "proxy"
