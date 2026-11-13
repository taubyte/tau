package cli

import (
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	"github.com/taubyte/tau/tools/tau/internal/config"
)

// projects.go is the projects auth holds (D69, D73): each made in an org's space,
// where auth issues its id, before any repository is linked to it.

type projectJSON struct {
	ID    string `json:"id"`
	Org   string `json:"org"`
	Space string `json:"space"`
	Name  string `json:"name"`
}

func projectOut(p *authv2.OrgProject) projectJSON {
	return projectJSON{ID: p.GetId(), Org: p.GetOrg(), Space: p.GetSpace(), Name: p.GetName()}
}

func (p projectJSON) path() string { return p.Org + "/" + p.Space + "/" + p.Name }

// projectsCommand lists the projects the caller may see.
func projectsCommand(env Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "projects",
		Short: "the projects you may see, in every org or the one named",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			resp, err := cl.Orgs().ListProjects(cmd.Context(), connect.NewRequest(&authv2.ListOrgProjectsRequest{Org: flagString(cmd, "org"), Space: flagString(cmd, "space")}))
			if err != nil {
				return err
			}
			t := theme(env)
			out := []projectJSON{}
			var b strings.Builder
			for _, p := range resp.Msg.GetProjects() {
				j := projectOut(p)
				out = append(out, j)
				fmt.Fprintf(&b, "%s  %s\n", t.Accent.Render(j.path()), t.Muted.Render(j.ID))
			}
			if len(out) == 0 {
				b.WriteString(t.Muted.Render("no projects yet: run `tau project create <name>`") + "\n")
			}
			return emit(cmd, env, out, b.String())
		},
	}
	cmd.Flags().String("org", "", "only this org's projects")
	cmd.Flags().String("space", "", "with --org, only this space's projects")
	return cmd
}

// projectCommand makes projects.
func projectCommand(env Env) *cobra.Command {
	create := &cobra.Command{
		Use:   "create <name>",
		Short: "make a project in an org's space and bind this directory to it",
		Long: "auth issues the project's id. The org defaults to your own, named after your username, and the\n" +
			"space to the org's default one. Link its repositories afterwards with `tau link`, the main one first.\n" +
			"The directory is bound to the project in " + config.LinkFile + ".",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			org := flagString(cmd, "org")
			if org == "" {
				who, err := cl.Sessions().Whoami(cmd.Context(), connect.NewRequest(&authv2.WhoamiRequest{}))
				if err != nil {
					return err
				}
				org = who.Msg.GetName()
			}
			resp, err := cl.Orgs().CreateProject(cmd.Context(), connect.NewRequest(&authv2.CreateProjectRequest{Org: org, Space: flagString(cmd, "space"), Name: args[0]}))
			if err != nil {
				return err
			}
			p := projectOut(resp.Msg)
			dir := flagString(cmd, "dir")
			if err := config.WriteLink(dir, config.Link{ProjectID: p.ID, Name: p.path(), Profile: flagString(cmd, "profile")}); err != nil {
				return err
			}
			t := theme(env)
			text := t.Done(fmt.Sprintf("made %s as %s", p.path(), p.ID)) +
				t.Muted.Render("next: `tau link` its main repository") + "\n"
			return emit(cmd, env, p, text)
		},
	}
	addDir(create)
	create.Flags().String("org", "", "the org to make it in (default: your own)")
	create.Flags().String("space", "", "the org's space to make it in (default: the default space)")

	cmd := &cobra.Command{Use: "project", Short: "make a project on the cloud"}
	cmd.AddCommand(create)
	return cmd
}
