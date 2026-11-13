package cli

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// signUp makes the account name and signs it in as the profile of the same name.
func (x *tester) signUp(name string) {
	x.t.Helper()
	x.stdin = name + "'s password\n"
	x.ok("signup", "--profile", name, "--cloud", "test.example", "--auth", x.f.srv.URL, "--plm", x.f.srv.URL, "--name", name, "--invite", "taui_code", "--password-stdin")
	x.stdin = ""
}

// An org is made by its owner, who invites others to it or to one of its spaces;
// they accept or decline, and the owner sets their roles or removes them.
func TestPeopleWorkTogetherInAnOrg(t *testing.T) {
	x := newTester(t)
	x.signUp("ada")
	x.signUp("bob")
	ada, bob := []string{"--profile", "ada"}, []string{"--profile", "bob"}
	as := func(who []string, args ...string) []string { return append(args, who...) }

	require.Contains(t, x.ok(as(ada, "org", "create", "acme")...), "made the org acme")
	var orgs []orgJSON
	require.NoError(t, json.Unmarshal([]byte(x.ok(as(ada, "org", "list", "-o", "json")...)), &orgs))
	require.Equal(t, []orgJSON{{ID: orgs[0].ID, Name: "acme", Role: "owner"}, {ID: orgs[1].ID, Name: "ada", Personal: true, Role: "owner"}}, orgs)
	require.Contains(t, x.ok(as(ada, "org", "list")...), "yours")

	require.Contains(t, x.ok(as(ada, "space", "create", "acme", "web")...), "made the space acme/web")
	var spaces []spaceJSON
	require.NoError(t, json.Unmarshal([]byte(x.ok(as(ada, "space", "list", "acme", "-o", "json")...)), &spaces))
	require.Len(t, spaces, 2)
	require.Contains(t, x.ok(as(ada, "space", "list", "acme")...), "acme/web")

	var in invitationJSON
	require.NoError(t, json.Unmarshal([]byte(x.ok(as(ada, "invite", "bob", "--org", "acme", "--role", "contributor", "-o", "json")...)), &in))
	require.Equal(t, "contributor", in.Role)
	require.Contains(t, x.ok(as(bob, "invitations")...), "acme as contributor")
	require.Contains(t, x.ok(as(ada, "invitations", "--org", "acme")...), "bob")
	require.Contains(t, x.ok(as(bob, "accept", in.ID)...), "joined acme as contributor")
	require.Contains(t, x.ok(as(bob, "invitations")...), "no pending invitations")

	require.Contains(t, x.ok(as(ada, "member", "set", "bob", "admin", "--org", "acme")...), "bob is admin in acme")
	var ms []memberJSON
	require.NoError(t, json.Unmarshal([]byte(x.ok(as(ada, "member", "list", "--org", "acme", "-o", "json")...)), &ms))
	require.Len(t, ms, 2)
	require.Contains(t, x.ok(as(ada, "member", "list", "--org", "acme")...), "bob")

	require.NoError(t, json.Unmarshal([]byte(x.ok(as(ada, "invite", "bob", "--org", "acme", "--space", "web", "--role", "owner", "-o", "json")...)), &in))
	require.Contains(t, x.ok(as(bob, "decline", in.ID)...), "declined")

	require.Contains(t, x.ok(as(ada, "member", "remove", "bob", "--org", "acme")...), "removed bob from acme")
	require.Contains(t, x.ok(as(ada, "space", "delete", "acme", "web")...), "deleted the space acme/web")
	require.Contains(t, x.ok(as(ada, "org", "delete", "acme")...), "deleted the org acme")

	require.Contains(t, x.run(as(ada, "invite", "bob", "--org", "acme", "--role", "emperor")...).stderr, "a role is viewer")
	require.Contains(t, x.run(as(ada, "member", "set", "bob", "emperor", "--org", "ada")...).stderr, "a role is viewer")
	require.Contains(t, x.run(as(ada, "invite", "bob", "--org", "ada")...).stderr, "personal")
	require.Contains(t, x.run(as(bob, "accept", "nope")...).stderr, "not found")
	require.NotZero(t, x.run(as(bob, "decline", "nope")...).code)
	require.NotZero(t, x.run(as(bob, "org", "delete", "ada")...).code)
	require.NotZero(t, x.run(as(bob, "org", "create", "ada")...).code)
	require.NotZero(t, x.run(as(bob, "space", "list", "ada")...).code)
	require.NotZero(t, x.run(as(bob, "space", "create", "ada", "x")...).code)
	require.NotZero(t, x.run(as(bob, "space", "delete", "ada", "default")...).code)
	require.NotZero(t, x.run(as(bob, "member", "list", "--org", "ada")...).code)
	require.NotZero(t, x.run(as(bob, "member", "remove", "ada", "--org", "ada")...).code)
	require.NotZero(t, x.run(as(bob, "invitations", "--org", "ada")...).code)
	require.Contains(t, x.run("member", "list").stderr, "org", "--org is required")
}

func TestEveryOrgCommandNeedsASignIn(t *testing.T) {
	x := newTester(t)
	for _, args := range [][]string{
		{"org", "list"}, {"org", "create", "a"}, {"org", "delete", "a"},
		{"space", "list", "a"}, {"space", "create", "a", "b"}, {"space", "delete", "a", "b"},
		{"member", "list", "--org", "a"}, {"member", "set", "u", "viewer", "--org", "a"}, {"member", "remove", "u", "--org", "a"},
		{"invite", "u", "--org", "a"}, {"invitations"}, {"accept", "i"}, {"decline", "i"},
		{"projects"}, {"project", "create", "p"}, {"unlink", "github.com/a/b"},
	} {
		require.Contains(t, x.run(args...).stderr, "tau login", args)
	}
}
