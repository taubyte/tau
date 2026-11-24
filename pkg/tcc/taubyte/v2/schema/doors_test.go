package schema_test

import (
	"context"
	"testing"

	"github.com/spf13/afero"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"gotest.tools/v3/assert"
)

// compileError is what compiling docs, beside the standing packages, refuses.
func compileError(t *testing.T, docs map[string]string) error {
	t.Helper()
	fs := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(fs, "/project.yaml", []byte("environments:\n    prod:\n        branches: [\"*\"]\n"), 0o644))
	for path, body := range standingPackages {
		assert.NilError(t, afero.WriteFile(fs, path, []byte(body), 0o644))
	}
	for path, body := range docs {
		assert.NilError(t, afero.WriteFile(fs, path, []byte(body), 0o644))
	}
	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	_, _, err = c.Compile(context.Background())
	return err
}

const (
	doorZone    = "id: " + "a1d5c7e2-5b8e-4f1a-9c3d-2e7f6a8b9c01" + "\nfqdn: example.com\n"
	doorMailer  = appBody + "ports:\n    smtp:\n        number: 25\n"
	doorStorage = "id: 2a1f3e16-b741-874a-b24b-6e39c8755eee\nobject:\n    size: 1MB\n"
	doorIntake  = "id: 5df0c243-ff40-82e6-b78f-3dd5f2ec2eed\npackage:\n    name: wasm\nimplements: smtp-handler\nexecution: {call: c, timeout: 1s, memory: 1MB}\n"
	doorGuard   = "id: 7c3e9a1b-2d4f-4e6a-8b0c-1f2e3d4c5b6a\npackage:\n    name: wasm\nimplements: smtp-authorizer\nexecution: {call: c, timeout: 1s, memory: 1MB}\n"
)

func mailDocs(smtp string) map[string]string {
	return map[string]string{
		"/zone/example-com.yaml": doorZone,
		"/service/mailer.yaml":   doorMailer,
		"/storage/mailbox.yaml":  doorStorage,
		"/function/intake.yaml":  doorIntake,
		"/function/guard.yaml":   doorGuard,
		"/smtp/shop.yaml":        "id: 3b8f2c4d-6e1a-4b7c-9d2e-5f6a7b8c9d0e\n" + smtp,
	}
}

func TestAMailDoorThatFitsIsClean(t *testing.T) {
	found := auditDocs(t, nil, mailDocs(`domain: shop.example.com
authorizer: {name: guard}
routes:
    - to: orders
      function: {name: intake}
    - to: billing
      service: {name: mailer, port: smtp}
    - to: "*"
      storage: {name: mailbox, path: "{domain}/{local}/{date}/{id}.eml"}
`))
	for _, f := range found {
		if f.Severity == schema.Broken && (f.Kind == "smtp" || f.Kind == "function") {
			t.Fatalf("unexpected %v", f)
		}
	}
}

func TestAMailDoorIsRefused(t *testing.T) {
	type testCase struct{ smtp, says string }
	for _, c := range []testCase{
		{"domain: shop.example.org\nroutes:\n    - to: a\n      storage: {name: mailbox, path: \"{local}/{id}.eml\"}\n", "receives mail for shop.example.org, which is in no zone of this project"},
		{"domain: shop.example.com\n", "has no routes, so nothing it receives goes anywhere"},
		{"domain: shop.example.com\nroutes:\n    - to: Orders@\n      storage: {name: mailbox, path: \"{local}/{id}.eml\"}\n", `matches a recipient "Orders@", which is not one`},
		{"domain: shop.example.com\nroutes:\n    - to: \"*\"\n      storage: {name: mailbox, path: \"{local}/{id}.eml\"}\n    - to: a\n      storage: {name: mailbox, path: \"{local}/{id}.eml\"}\n", `matches "a" after "*", so it is never reached`},
		{"domain: shop.example.com\nroutes:\n    - to: a\n      storage: {name: mailbox, path: \"{local}/{id}.eml\"}\n    - to: a\n      function: {name: intake}\n", `matches "a" twice, so the second is never reached`},
		{"domain: shop.example.com\nroutes:\n    - to: a\n      worker: {name: nobody}\n", `sends "a" to worker nobody, which this project does not have`},
		{"domain: shop.example.com\nroutes:\n    - to: a\n      service: {name: mailer, port: smpt}\n", `reaches port "smpt" on service mailer, which declares smtp`},
		{"domain: shop.example.com\nroutes:\n    - to: a\n      storage: {name: mailbox}\n", `keeps "a" in storage mailbox and says nowhere in it`},
	} {
		t.Run(c.says, func(t *testing.T) {
			has(t, auditDocs(t, nil, mailDocs(c.smtp)), schema.Broken, c.says)
		})
	}
}

// A message is kept at a path filled for each one, and {id} keeps two apart.
func TestAMailStoragePathIsFilledPerMessage(t *testing.T) {
	type testCase struct{ path, refused string }
	for _, c := range []testCase{
		{"{domain}/{local}/{date}/{id}.eml", ""},
		{"{to}-{id}", ""},
		{"{local}/{date}.eml", "holds no {id}"},
		{"{id}/{subject}", "fills {subject}, which is not one of {to} {local} {domain} {date} {id}"},
		{"/{id}", "not a path inside the storage"},
		{"../{id}", "not a path inside the storage"},
	} {
		t.Run(c.path, func(t *testing.T) {
			err := compileError(t, mailDocs("domain: shop.example.com\nroutes:\n    - to: a\n      storage: {name: mailbox, path: \""+c.path+"\"}\n"))
			if c.refused == "" {
				assert.NilError(t, err)
				return
			}
			assert.ErrorContains(t, err, c.refused)
		})
	}
}

func TestADomainIsReceivedForOnce(t *testing.T) {
	docs := mailDocs("domain: shop.example.com\nroutes:\n    - to: a\n      storage: {name: mailbox, path: \"{local}/{id}.eml\"}\n")
	docs["/smtp/again.yaml"] = "id: 4c9e3d5f-7a2b-4c8d-ae3f-6a7b8c9d0e1f\ndomain: Shop.Example.com.\nroutes:\n    - to: b\n      storage: {name: mailbox, path: \"{local}/{id}.eml\"}\n"
	has(t, auditDocs(t, nil, docs), schema.Broken, "receives mail for shop.example.com, as smtp")
}

func TestAMailDoorsFunctionsAreBuiltForMail(t *testing.T) {
	docs := mailDocs("domain: shop.example.com\nauthorizer: {name: intake}\nroutes:\n    - to: a\n      function: {name: guard}\n")
	found := auditDocs(t, nil, docs)
	has(t, found, schema.Broken, `is used as a smtp-authorizer by smtp/shop authorizer, and implements smtp-handler`)
	has(t, found, schema.Broken, `is used as a smtp-handler by smtp/shop to "a", and implements smtp-authorizer`)
}

func sshDocs(ssh string) map[string]string {
	return map[string]string{
		"/service/mailer.yaml":  doorMailer,
		"/storage/mailbox.yaml": doorStorage,
		"/function/shell.yaml":  "id: 5df0c243-ff40-82e6-b78f-3dd5f2ec2eed\npackage:\n    name: wasm\nimplements: ssh-handler\nexecution: {call: c, timeout: 1s, memory: 1MB}\n",
		"/function/keys.yaml":   "id: 7c3e9a1b-2d4f-4e6a-8b0c-1f2e3d4c5b6a\npackage:\n    name: wasm\nimplements: ssh-authorizer\nexecution: {call: c, timeout: 1s, memory: 1MB}\n",
		"/ssh/ops.yaml":         "id: 3b8f2c4d-6e1a-4b7c-9d2e-5f6a7b8c9d0e\n" + ssh,
	}
}

func TestAnSSHGatewayThatFitsIsClean(t *testing.T) {
	found := auditDocs(t, nil, sshDocs(`authorizer: {name: keys}
routes:
    - user: files
      storage: {name: mailbox, path: "home/{user}"}
    - user: deploy
      service: {name: mailer}
    - user: db
      service: {name: mailer, port: smtp}
    - user: "*"
      function: {name: shell}
`))
	for _, f := range found {
		if f.Severity == schema.Broken && (f.Kind == "ssh" || f.Kind == "function") {
			t.Fatalf("unexpected %v", f)
		}
	}
}

func TestAnSSHGatewayIsRefused(t *testing.T) {
	type testCase struct{ ssh, says string }
	for _, c := range []testCase{
		{"description: nothing\n", "has no routes, so nothing it receives goes anywhere"},
		{"routes:\n    - user: Root User\n      storage: {name: mailbox}\n", `matches a user "Root User", which is not one`},
		{"routes:\n    - user: \"*\"\n      storage: {name: mailbox}\n    - user: a\n      storage: {name: mailbox}\n", `matches "a" after "*", so it is never reached`},
		{"routes:\n    - user: a\n      storage: {name: mailbox}\n    - user: a\n      function: {name: shell}\n", `matches "a" twice, so the second is never reached`},
		{"routes:\n    - user: a\n      storage: {name: nobody}\n", `sends "a" to storage nobody, which this project does not have`},
		{"routes:\n    - user: a\n      service: {name: mailer, port: ssh}\n", `reaches port "ssh" on service mailer, which declares smtp`},
		{"authorizer: {name: shell}\nroutes:\n    - user: a\n      function: {name: keys}\n", `is used as a ssh-authorizer by ssh/ops authorizer, and implements ssh-handler`},
		{"routes:\n    - user: a\n      function: {name: keys}\n", `is used as a ssh-handler by ssh/ops user "a", and implements ssh-authorizer`},
	} {
		t.Run(c.says, func(t *testing.T) {
			has(t, auditDocs(t, nil, sshDocs(c.ssh)), schema.Broken, c.says)
		})
	}
}

// A session sees the storage from its path down, which only the user may fill.
func TestAnSSHStoragePathFillsOnlyTheUser(t *testing.T) {
	assert.NilError(t, compileError(t, sshDocs("routes:\n    - user: a\n      storage: {name: mailbox, path: \"home/{user}\"}\n")))
	assert.NilError(t, compileError(t, sshDocs("routes:\n    - user: a\n      storage: {name: mailbox, path: shared}\n")))
	assert.ErrorContains(t, compileError(t, sshDocs("routes:\n    - user: a\n      storage: {name: mailbox, path: \"{id}\"}\n")),
		"fills {id}, which is not one of {user}")
}

// A generated name is the id's, so an ssh gateway and a proxy of one name answer
// apart.
func TestAnSSHGatewayAnswersOnItsOwnGeneratedName(t *testing.T) {
	docs := sshDocs("routes:\n    - user: a\n      storage: {name: mailbox}\n")
	docs["/proxy/ops.yaml"] = "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nforward:\n    service:\n        name: mailer\n        port: smtp\n"
	hasNo(t, auditDocs(t, nil, docs), "generated")
}

// A route goes to one place: its target is a choice, so two or none never compile.
func TestADoorRouteHasOneTarget(t *testing.T) {
	err := compileError(t, mailDocs("domain: shop.example.com\nroutes:\n    - to: a\n      storage: {name: mailbox, path: \"{local}/{id}.eml\"}\n      function: {name: intake}\n"))
	assert.ErrorContains(t, err, "each match, and only one may be set")
	assert.ErrorContains(t, compileError(t, mailDocs("domain: shop.example.com\nroutes:\n    - to: a\n")), "target/kind has an empty key")
	err = compileError(t, sshDocs("routes:\n    - user: a\n      storage: {name: mailbox}\n      service: {name: mailer}\n"))
	assert.ErrorContains(t, err, "each match, and only one may be set")

	// one authorizer, for the whole door
	assert.ErrorContains(t, compileError(t, sshDocs("routes:\n    - user: a\n      storage: {name: mailbox}\n      authorizer: {name: keys}\n")), "authorizer")
}
