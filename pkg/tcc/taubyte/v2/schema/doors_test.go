package schema_test

import (
	"testing"

	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

const (
	doorZone    = "id: " + "a1d5c7e2-5b8e-4f1a-9c3d-2e7f6a8b9c01" + "\nfqdn: example.com\n"
	doorMailer  = appBody + "ports:\n    smtp:\n        number: 25\n"
	doorStorage = "id: 2a1f3e16-b741-874a-b24b-6e39c8755eee\nobject:\n    size: 1MB\n"
	doorIntake  = "id: 5df0c243-ff40-82e6-b78f-3dd5f2ec2eed\npackage:\n    name: wasm\nimplements: smtp-handler\nexecution: {call: c, timeout: 1s, memory: 1MB}\n"
	doorGuard   = "id: 7c3e9a1b-2d4f-4e6a-8b0c-1f2e3d4c5b6a\npackage:\n    name: wasm\nimplements: smtp-authorizer\nexecution: {call: c, timeout: 1s, memory: 1MB}\n"
)

func mailDocs(smtp string) map[string]string {
	return map[string]string{
		"/zone/example_com.yaml": doorZone,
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
rules:
    - to: orders
      function: {name: intake}
    - to: billing
      service: {name: mailer, port: smtp}
      authorizer: {name: guard}
    - to: "*"
      storage: {name: mailbox}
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
		{"domain: shop.example.org\nrules:\n    - to: a\n      storage: {name: mailbox}\n", "receives mail for shop.example.org, which is in no zone of this project"},
		{"domain: shop.example.com\n", "has no rules, so nothing it receives goes anywhere"},
		{"domain: shop.example.com\nrules:\n    - to: Orders@\n      storage: {name: mailbox}\n", `matches a recipient "Orders@", which is not one`},
		{"domain: shop.example.com\nrules:\n    - to: \"*\"\n      storage: {name: mailbox}\n    - to: a\n      storage: {name: mailbox}\n", `matches "a" after "*", so it is never reached`},
		{"domain: shop.example.com\nrules:\n    - to: a\n      storage: {name: mailbox}\n    - to: a\n      function: {name: intake}\n", `matches "a" twice, so the second is never reached`},
		{"domain: shop.example.com\nrules:\n    - to: a\n      storage: {name: mailbox}\n      function: {name: intake}\n", `sends "a" to 2 places`},
		{"domain: shop.example.com\nrules:\n    - to: a\n", `sends "a" to 0 places`},
		{"domain: shop.example.com\nrules:\n    - to: a\n      worker: {name: nobody}\n", `sends "a" to worker nobody, which this project does not have`},
		{"domain: shop.example.com\nrules:\n    - to: a\n      service: {name: mailer, port: smpt}\n", `reaches port "smpt" on service mailer, which declares smtp`},
	} {
		t.Run(c.says, func(t *testing.T) {
			has(t, auditDocs(t, nil, mailDocs(c.smtp)), schema.Broken, c.says)
		})
	}
}

func TestADomainIsReceivedForOnce(t *testing.T) {
	docs := mailDocs("domain: shop.example.com\nrules:\n    - to: a\n      storage: {name: mailbox}\n")
	docs["/smtp/again.yaml"] = "id: 4c9e3d5f-7a2b-4c8d-ae3f-6a7b8c9d0e1f\ndomain: Shop.Example.com.\nrules:\n    - to: b\n      storage: {name: mailbox}\n"
	has(t, auditDocs(t, nil, docs), schema.Broken, "receives mail for shop.example.com, as smtp")
}

func TestAMailDoorsFunctionsAreBuiltForMail(t *testing.T) {
	docs := mailDocs("domain: shop.example.com\nauthorizer: {name: intake}\nrules:\n    - to: a\n      function: {name: guard}\n")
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
      storage: {name: mailbox}
    - user: deploy
      service: {name: mailer}
    - user: db
      service: {name: mailer, port: smtp}
      authorizer: {name: keys}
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
		{"routes:\n    - user: a\n      storage: {name: mailbox}\n      service: {name: mailer}\n", `sends "a" to 2 places`},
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

func TestAnSSHGatewayAnswersOnItsOwnGeneratedName(t *testing.T) {
	docs := sshDocs("routes:\n    - user: a\n      storage: {name: mailbox}\n")
	docs["/proxy/ops.yaml"] = "id: 8d549006-918a-8c67-b9d7-597d6b1375f6\nforward:\n    service:\n        name: mailer\n        port: smtp\n"
	has(t, auditDocs(t, nil, docs), schema.Broken, "answers on the same generated name as")
}
