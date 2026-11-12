# spore-drive

spore-drive deploys a tau cloud to a fleet of hosts over SSH. A cloud is described
by its config directory: `cloud.yaml`, `hosts.yaml`, `shapes.yaml`, `auth.yaml`, an
optional `added.yaml`, and the key files they name. The JavaScript and Python
clients under `clients/` drive it.

## Where secrets go

A node's file carries only what a node needs to know. Every secret goes into the
init bundle instead: spore-drive seals it, and at each deploy pipes the same bundle
into `taud init` on every node that runs the secrets service, before the node
starts. `taud init` writes it into the vault. No secret is written to a node's disk
in the clear, and the plain admin password never leaves the machine running
spore-drive.

Every secret lands in the vault scope of the service that reads it, under a fixed
name:

| config | node file | vault |
|---|---|---|
| `auth.admin.name` | yes | |
| `auth.admin.password` | | `cloud/auth` `admin-password`, as an argon2id hash |
| `auth.forges[].host`, `.driver`, `.clientid` | yes | |
| `auth.forges[].clientsecret` | | `cloud/auth` `oauth-<host>` |
| `auth.oidc[].name`, `.issuer`, `.clientid`, `.scopes` | yes | |
| `auth.oidc[].clientsecret` | | `cloud/auth` `oidc-<name>` |
| `cm.acme.accountkey` (a file) | | `cloud/cm` `acme-account` |
| `keys.auth.signing-key` (a file) | | `cloud/auth` `signing-key` |
| `keys.auth.pepper` (a file) | | `cloud/auth` `pepper` |
| `keys.auth.sealing-key` (a file) | | `cloud/auth` `sealing-key` |
| `domain.validation.key.private` (a file) | | `cloud/cm` `domain-key` |

A vault name is one path segment: no `/`, no spaces or unprintable characters, at
most 128 bytes with its prefix. A forge host or an OIDC name that is not a valid
name is refused when the bundle is sealed.

To change a secret, change the config and deploy. The vault keeps the new value as
the newest version.

## Signing in: `cloud.auth`

```yaml
auth:
  admin:
    name: root
    password: <the built-in admin's password>
  signup: invite                 # or open
  redirects:
    - https://console.example.com/auth/callback
  forges:
    - host: github.com
      driver: github
      clientid: <the OAuth app's client id>
      clientsecret: <the OAuth app's client secret>
    - host: gitlab-dedicated.com
      driver: gitlab
      clientid: <...>
      clientsecret: <...>
  oidc:
    - name: corp
      issuer: https://id.example.com
      clientid: <...>
      clientsecret: <...>
      scopes: [email]
```

### Forges

A forge is a git host the cloud signs people in through and builds from. Each
entry under `forges` is one forge, and carries the OAuth app the cloud signs in
with there:

- `host` is the forge's host as it appears in a clone URL: `github.com`,
  `gitlab-dedicated.com`, `git.internal:8443`. One entry per host.
- `driver` is the kind of forge: `github`, `gitlab`, `gitea`, `gogs`, `onedev`,
  `gerrit`, `sourcehut`, `bitbucket`, `bitbucket-server` or `azure`. A self-hosted
  GitLab is `gitlab`, whatever its host.
- `clientid` and `clientsecret` are the OAuth app's, from registering an OAuth
  application on that forge. The client id is in every node's file. The client
  secret is in the vault only, as `oauth-<host>`: the two forges above give
  `oauth-github.com` and `oauth-gitlab-dedicated.com`.

auth reads a forge's client secret the first time a sign-in through that forge
needs it (redeeming a code, a device sign-in, renewing a forge token) and keeps it
for as long as it runs. A changed secret takes effect as each node restarts with
the deploy that wrote it.

A browser sign-in returns to one of `redirects`, matched exactly (the console's
callback). The CLI signs in through a loopback address,
`http://127.0.0.1:<port>/callback`, on any port. The OAuth app's allowed callback
URLs must include the ones your users sign in through.

### OIDC providers

Each entry under `oidc` is an OpenID Connect provider. Its client secret is in the
vault as `oidc-<name>`; everything else is in every node's file.

## The cloud's own keys

These keys belong to the cloud, not to any node: every node uses the same ones.

| key | config | default file | format |
|---|---|---|---|
| the token-signing key | `keys.auth.signing-key` | `keys/auth/signing-key` | ed25519, PKCS#8 PEM |
| the password pepper | `keys.auth.pepper` | `keys/auth/pepper` | at least 32 bytes, base64 |
| the sign-in sealing key | `keys.auth.sealing-key` | `keys/auth/sealing-key` | 32 bytes, base64 |
| the custom-domain claim key | `domain.validation.key.private` | `keys/dv_private.key` | EC P-256, PEM |

`Validate` generates each key whose file is missing and records its path in the
config. It never replaces a file that is already there, so you can supply your own.
`Plan` refuses a config that still lacks one.

To change a key, replace its file and deploy. Every node then uses the new key and
still accepts what the one it replaced made: an access token signed under it, a
password hashed with it, a sign-in sealed under it, a domain claim signed with it.
The vault keeps only one previous version, so after a second change whatever the
first key made is refused. A password hashed under it has to be set again.
