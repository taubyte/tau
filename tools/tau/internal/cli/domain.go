package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
)

// domainCommand prints the TXT record that proves a custom domain is the
// project's, which a deploy declaring a zone is refused until it is set, and what
// the cloud gave a deployment: its domain, its proxies' SRV names and the
// certificates its names are served with.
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

	var chainOnly bool
	certificate := &cobra.Command{
		Use:   "certificate <name>",
		Short: "print the certificate the cloud serves one of an environment's names with",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSuffix(strings.ToLower(arg(args, 0)), ".")
			if name == "" {
				return errors.New("a name is required")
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
			c, err := cl.Certificate(cmd.Context(), id, e, name)
			if connect.CodeOf(err) == connect.CodeNotFound {
				return fmt.Errorf("the cloud serves %s in %s with no certificate it keeps: it is not one of the environment's names, none is issued yet, or you hold no role on this project", name, e)
			}
			if err != nil {
				return err
			}
			if chainOnly {
				_, err := fmt.Fprint(cmd.OutOrStdout(), c.Chain)
				return err
			}
			t := theme(env)
			what := c.Name
			if c.ID != "" {
				what = "certificate " + c.ID + ", covering " + strings.Join(c.Names, ", ")
			}
			text := fmt.Sprintf("%s\n  %s\n  expires %s, kept %s\n", t.Title.Render(name+"'s certificate in "+e),
				t.Accent.Render(what), c.NotAfter.Format(time.RFC3339), c.KeptAt.Format(time.RFC3339))
			return emit(cmd, env, c, text)
		},
	}
	certificate.Flags().BoolVar(&chainOnly, "chain", false, "print only the chain, PEM, leaf first")
	addDir(certificate)
	addProject(certificate)
	addEnv(certificate)

	root := &cobra.Command{
		Use:   "domain",
		Short: "prove a custom domain is the project's, or read the names and certificates the cloud gave it",
	}
	root.AddCommand(claim, generated, srv, certificate)
	return root
}

const proxyKind = "proxy"
