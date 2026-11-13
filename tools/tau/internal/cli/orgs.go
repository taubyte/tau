package cli

import (
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
)

// orgs.go is where people work together (D53, D81, D85): orgs and their spaces,
// who holds which role there, and the invitations that add them. A role is owner,
// admin, contributor or viewer; in a space, the higher of a member's org and space
// roles applies (D89).

var orgRoles = []string{"", "viewer", "contributor", "admin", "owner"}

func orgRoleName(r authv2.OrgRole) string {
	if int(r) < len(orgRoles) {
		return orgRoles[r]
	}
	return ""
}

func parseOrgRole(s string) (authv2.OrgRole, error) {
	for i, n := range orgRoles {
		if i > 0 && n == s {
			return authv2.OrgRole(i), nil
		}
	}
	return 0, fmt.Errorf("a role is viewer, contributor, admin or owner, not %q", s)
}

type orgJSON struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Personal bool   `json:"personal,omitempty"`
	Role     string `json:"role,omitempty"`
}

type spaceJSON struct {
	ID   string `json:"id"`
	Org  string `json:"org"`
	Name string `json:"name"`
	Role string `json:"role,omitempty"`
}

type memberJSON struct {
	Org      string `json:"org"`
	Space    string `json:"space,omitempty"`
	User     string `json:"user"`
	Username string `json:"username"`
	Role     string `json:"role"`
}

type invitationJSON struct {
	ID       string `json:"id"`
	Org      string `json:"org"`
	Space    string `json:"space,omitempty"`
	Username string `json:"username"`
	Role     string `json:"role"`
	By       string `json:"invited_by"`
}

func memberOut(m *authv2.Membership) memberJSON {
	return memberJSON{Org: m.GetOrg(), Space: m.GetSpace(), User: m.GetUser(), Username: m.GetUsername(), Role: orgRoleName(m.GetRole())}
}

func invitationOut(in *authv2.Invitation) invitationJSON {
	return invitationJSON{ID: in.GetId(), Org: in.GetOrg(), Space: in.GetSpace(), Username: in.GetUsername(), Role: orgRoleName(in.GetRole()), By: in.GetInvitedBy()}
}

// where is an org, or one of its spaces.
func where(org, space string) string {
	if space == "" {
		return org
	}
	return org + "/" + space
}

func orgCommand(env Env) *cobra.Command {
	list := &cobra.Command{
		Use:   "list",
		Short: "the orgs you hold a role in",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			resp, err := cl.Orgs().ListOrgs(cmd.Context(), connect.NewRequest(&authv2.ListOrgsRequest{}))
			if err != nil {
				return err
			}
			t := theme(env)
			out := []orgJSON{}
			var b strings.Builder
			for _, g := range resp.Msg.GetOrgs() {
				j := orgJSON{ID: g.GetId(), Name: g.GetName(), Personal: g.GetPersonal(), Role: orgRoleName(g.GetRole())}
				out = append(out, j)
				mark := ""
				if j.Personal {
					mark = t.Muted.Render(" yours")
				}
				fmt.Fprintf(&b, "%s %s%s\n", t.Title.Render(j.Name), j.Role, mark)
			}
			return emit(cmd, env, out, b.String())
		},
	}
	create := &cobra.Command{
		Use:   "create <name>",
		Short: "make an org, which you own",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			resp, err := cl.Orgs().CreateOrg(cmd.Context(), connect.NewRequest(&authv2.CreateOrgRequest{Name: args[0]}))
			if err != nil {
				return err
			}
			g := resp.Msg
			return emit(cmd, env, orgJSON{ID: g.GetId(), Name: g.GetName(), Role: orgRoleName(g.GetRole())}, theme(env).Done("made the org "+g.GetName()))
		},
	}
	del := &cobra.Command{
		Use:   "delete <name>",
		Short: "delete an org you own, once it holds no project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			if _, err := cl.Orgs().DeleteOrg(cmd.Context(), connect.NewRequest(&authv2.OrgRequest{Org: args[0]})); err != nil {
				return err
			}
			return emit(cmd, env, map[string]string{"deleted": args[0]}, theme(env).Done("deleted the org "+args[0]))
		},
	}
	cmd := &cobra.Command{Use: "org", Short: "orgs: where people work together"}
	cmd.AddCommand(list, create, del)
	return cmd
}

func spaceCommand(env Env) *cobra.Command {
	list := &cobra.Command{
		Use:   "list <org>",
		Short: "an org's spaces you may see",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			resp, err := cl.Orgs().ListSpaces(cmd.Context(), connect.NewRequest(&authv2.OrgRequest{Org: args[0]}))
			if err != nil {
				return err
			}
			t := theme(env)
			out := []spaceJSON{}
			var b strings.Builder
			for _, s := range resp.Msg.GetSpaces() {
				j := spaceJSON{ID: s.GetId(), Org: s.GetOrg(), Name: s.GetName(), Role: orgRoleName(s.GetRole())}
				out = append(out, j)
				fmt.Fprintf(&b, "%s %s\n", t.Title.Render(where(j.Org, j.Name)), j.Role)
			}
			return emit(cmd, env, out, b.String())
		},
	}
	create := &cobra.Command{
		Use:   "create <org> <name>",
		Short: "make a space in an org; it takes admin",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			resp, err := cl.Orgs().CreateSpace(cmd.Context(), connect.NewRequest(&authv2.CreateSpaceRequest{Org: args[0], Name: args[1]}))
			if err != nil {
				return err
			}
			s := resp.Msg
			return emit(cmd, env, spaceJSON{ID: s.GetId(), Org: s.GetOrg(), Name: s.GetName(), Role: orgRoleName(s.GetRole())}, theme(env).Done("made the space "+where(s.GetOrg(), s.GetName())))
		},
	}
	del := &cobra.Command{
		Use:   "delete <org> <name>",
		Short: "delete a space that holds no project; it takes admin",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			if _, err := cl.Orgs().DeleteSpace(cmd.Context(), connect.NewRequest(&authv2.SpaceRequest{Org: args[0], Space: args[1]})); err != nil {
				return err
			}
			return emit(cmd, env, map[string]string{"deleted": where(args[0], args[1])}, theme(env).Done("deleted the space "+where(args[0], args[1])))
		},
	}
	cmd := &cobra.Command{Use: "space", Short: "spaces: the parts of an org projects live in"}
	cmd.AddCommand(list, create, del)
	return cmd
}

// addWhere is --org and --space, naming an org or one of its spaces.
func addWhere(cmd *cobra.Command) {
	cmd.Flags().String("org", "", "the org")
	cmd.Flags().String("space", "", "one of the org's spaces, rather than the org")
	cmd.MarkFlagRequired("org")
}

func memberCommand(env Env) *cobra.Command {
	list := &cobra.Command{
		Use:   "list",
		Short: "who holds a role in an org, or in one of its spaces",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			resp, err := cl.Orgs().ListMembers(cmd.Context(), connect.NewRequest(&authv2.MembersRequest{Org: flagString(cmd, "org"), Space: flagString(cmd, "space")}))
			if err != nil {
				return err
			}
			t := theme(env)
			out := []memberJSON{}
			var b strings.Builder
			for _, m := range resp.Msg.GetMembers() {
				j := memberOut(m)
				out = append(out, j)
				fmt.Fprintf(&b, "%s %s\n", t.Title.Render(j.Username), j.Role)
			}
			return emit(cmd, env, out, b.String())
		},
	}
	addWhere(list)
	set := &cobra.Command{
		Use:   "set <username> <role>",
		Short: "change a member's role; it takes admin, and owner where an owner is involved",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			role, err := parseOrgRole(args[1])
			if err != nil {
				return err
			}
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			resp, err := cl.Orgs().SetMemberRole(cmd.Context(), connect.NewRequest(&authv2.SetMemberRoleRequest{Org: flagString(cmd, "org"), Space: flagString(cmd, "space"), Username: args[0], Role: role}))
			if err != nil {
				return err
			}
			j := memberOut(resp.Msg)
			return emit(cmd, env, j, theme(env).Done(fmt.Sprintf("%s is %s in %s", j.Username, j.Role, where(j.Org, j.Space))))
		},
	}
	addWhere(set)
	remove := &cobra.Command{
		Use:   "remove <username>",
		Short: "take a member out of an org, or out of one of its spaces",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			org, space := flagString(cmd, "org"), flagString(cmd, "space")
			if _, err := cl.Orgs().RemoveMember(cmd.Context(), connect.NewRequest(&authv2.RemoveMemberRequest{Org: org, Space: space, Username: args[0]})); err != nil {
				return err
			}
			return emit(cmd, env, map[string]string{"removed": args[0]}, theme(env).Done(fmt.Sprintf("removed %s from %s", args[0], where(org, space))))
		},
	}
	addWhere(remove)
	cmd := &cobra.Command{Use: "member", Short: "who holds which role in an org or a space"}
	cmd.AddCommand(list, set, remove)
	return cmd
}

func inviteCommand(env Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "invite <username>",
		Short: "invite a user to an org, or to one of its spaces, with a role; they accept or decline",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			role, err := parseOrgRole(flagString(cmd, "role"))
			if err != nil {
				return err
			}
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			resp, err := cl.Orgs().Invite(cmd.Context(), connect.NewRequest(&authv2.InviteRequest{Org: flagString(cmd, "org"), Space: flagString(cmd, "space"), Username: args[0], Role: role}))
			if err != nil {
				return err
			}
			j := invitationOut(resp.Msg)
			return emit(cmd, env, j, theme(env).Done(fmt.Sprintf("invited %s to %s as %s", j.Username, where(j.Org, j.Space), j.Role)))
		},
	}
	addWhere(cmd)
	cmd.Flags().String("role", "viewer", "viewer, contributor, admin or owner")
	return cmd
}

func invitationsCommand(env Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "invitations",
		Short: "your pending invitations, or an org's with --org",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			resp, err := cl.Orgs().ListInvitations(cmd.Context(), connect.NewRequest(&authv2.ListInvitationsRequest{Org: flagString(cmd, "org")}))
			if err != nil {
				return err
			}
			t := theme(env)
			out := []invitationJSON{}
			var b strings.Builder
			for _, in := range resp.Msg.GetInvitations() {
				j := invitationOut(in)
				out = append(out, j)
				fmt.Fprintf(&b, "%s %s to %s as %s\n", t.Muted.Render(j.ID), t.Title.Render(j.Username), where(j.Org, j.Space), j.Role)
			}
			if len(out) == 0 {
				b.WriteString(t.Muted.Render("no pending invitations") + "\n")
			}
			return emit(cmd, env, out, b.String())
		},
	}
	cmd.Flags().String("org", "", "an org's invitations, which takes admin of it")
	return cmd
}

func acceptCommand(env Env) *cobra.Command {
	return &cobra.Command{
		Use:   "accept <invitation>",
		Short: "accept an invitation to an org or a space",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			resp, err := cl.Orgs().AcceptInvitation(cmd.Context(), connect.NewRequest(&authv2.InvitationRequest{Id: args[0]}))
			if err != nil {
				return err
			}
			j := memberOut(resp.Msg)
			return emit(cmd, env, j, theme(env).Done(fmt.Sprintf("joined %s as %s", where(j.Org, j.Space), j.Role)))
		},
	}
}

func declineCommand(env Env) *cobra.Command {
	return &cobra.Command{
		Use:   "decline <invitation>",
		Short: "decline an invitation, or withdraw one as an admin of its org",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := client(cmd, env)
			if err != nil {
				return err
			}
			if _, err := cl.Orgs().DeclineInvitation(cmd.Context(), connect.NewRequest(&authv2.InvitationRequest{Id: args[0]})); err != nil {
				return err
			}
			return emit(cmd, env, map[string]string{"declined": args[0]}, theme(env).Done("declined "+args[0]))
		},
	}
}
