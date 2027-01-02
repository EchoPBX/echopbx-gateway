# EchoPBX Gateway

The Go gateway is the server-side integration boundary between the EchoPBX
console, EchoPBX's configuration database, and Asterisk. It provides session
authentication, user/extension configuration APIs, encrypted SIP credential
storage, Asterisk Realtime projection, and an authenticated SIP-over-WebSocket
proxy for the browser phone.

The browser must never receive ARI credentials or connect directly to
Asterisk's private SIP WebSocket endpoint. The browser connects to the gateway
over WSS; the gateway proxies signaling to Asterisk. WebRTC media is separate
from SIP signaling and requires the configured TURN/ICE path. See the
[development environment guide](../../dev-environment/README.md) for network
flows, database setup, and safe local-development instructions.

## Run locally

From `repos/echopbx-gateway`, configure the ignored workspace file
`dev-environment/.env` using `.env.example`, then run:

```sh
ECHOPBX_ENV_FILE=../../dev-environment/.env go run ./cmd/echopbx-gateway
```

Development mode binds to loopback by default. Keep it local; use a trusted
TLS-terminating ingress or configure TLS before exposing a deployment. Never
expose Asterisk ARI or its private `/ws` listener to browsers or the public
internet.

## Tenants

Every user role, extension, trunk, contact, call and dialplan context belongs to
a tenant. An account (one per email) can be a member of several, with a role in
each. Platform admins manage tenants and accounts under `/v1/platform/*`, and
act as owner in every tenant. Requests name their tenant with the
`X-EchoPBX-Tenant` header (`?tenant=` for the softphone WebSocket). People join
through invite links, which work once and expire after 7 days.
An invite lapses if its sender loses the right to send it, and removing a member
withdraws the invites pending for their address. Only owners and admins can give
out permissions they do not hold themselves.

**Before deploying this gateway, apply `db/migrations/012_tenants.sql`.** It does
not work against the older schema. Back up the EchoPBX application database
first (not Asterisk Realtime), then apply it once as `echopbx_migrator` or a
superuser:

```sh
pg_dump -Fc -f echopbx-before-tenants.dump echopbx
psql -v ON_ERROR_STOP=1 -d echopbx -f db/migrations/012_tenants.sql
```

It moves existing data into tenant 1 (`Default`) and makes existing owners
platform admins.

By default only tenant 1 is written to Asterisk; other tenants' extensions and
dialplan routes stay pending.

### Tenant contexts

`ASTERISK_TENANT_CONTEXTS=true` (YAML `asterisk_realtime.tenant_contexts`) puts
every tenant in Asterisk. Tenant 1 keeps the configured PJSIP context; tenant N
uses `echopbx-tNNN-internal`. EchoPBX owns the `ast_config` rows of
`echopbx_dialplan.conf` and reloads `pbx_config.so` over ARI when contexts
change. Configure Asterisk first:

- `extconfig.conf`: map `echopbx_dialplan.conf` to the `ast_config` table of the
  Realtime database, in `[settings]`:
  `echopbx_dialplan.conf => odbc,<res_odbc id>,ast_config`.
- `extensions.conf`: add `#tryinclude echopbx_dialplan.conf`. Keep the
  configured PJSIP context declared here, and declare no other context EchoPBX
  manages.
- The Realtime role needs SELECT, INSERT and DELETE on `ast_config`, and USAGE
  on `ast_config_id_seq`.
- The ARI user must not be read-only, or every reload is refused.

Extensions of tenants 2+ that are pending need "Retry provisioning" once; that
also publishes the tenant's stored routes. Turning the flag off again does not
remove anything from Asterisk: the other tenants' phones keep registering and
calling until their extensions are deleted. Deleting an extension, route or
tenant still removes it from Asterisk. Context lines in `ast_config` stay.

## Call queues

Apply `db/migrations/019_queues.sql` after 018. The queues run in the gateway:
they start when the database and `ASTERISK_ARI_BASE_URL` are configured, and
their dialplan needs tenant contexts (above).

- AMI is used to pull a queued caller back out of an event branch, and to read
  line registrations: `ASTERISK_AMI_ADDRESS` (`host:port`),
  `ASTERISK_AMI_USERNAME` and `ASTERISK_AMI_PASSWORD` (YAML `ami`), all three or
  none. Give the AMI user `write = call` and `read = security`, limited to the
  gateway's address. In `manager.conf`, write `deny` before `permit`: the last
  rule that matches wins. Without AMI, or while not logged in, callers in an
  event branch are not offered to members.
- The ARI user must not be read-only.
- Run one gateway at a time: stop the old one before starting its replacement
  (Kubernetes: one replica, strategy `Recreate`).
- SIGHUP reloads the ARI and AMI settings, but does not move the ARI event
  connection to a new server or user: restart after changing those. Queues that
  were off at startup need a restart to start.

## Extension devices

Apply `db/migrations/013_extension_devices.sql` after 012. Each extension has two
devices: the EchoPBX softphone (on for existing extensions) and an external SIP
account (off), the PJSIP endpoint `<endpoint id>_sip` with its own password.
Routes name the extension and ring every device that is switched on.

- `ASTERISK_SIP_ADDRESS` (YAML `asterisk_realtime.sip_address`): the server, as
  `host:port`, that external phones are told to use. Without it no SIP password
  can be generated.
- `ASTERISK_SIP_TRANSPORT` (YAML `asterisk_realtime.sip_transport`, default
  `transport-udp`): the PJSIP transport of external accounts. It must exist in
  `pjsip.conf`.

The Realtime `ps_endpoints` table needs `rtp_symmetric`, `force_rport`,
`rewrite_contact` and `moh_suggest`, which Asterisk's own schema has.

A SIP password is given to administrators, and to assigned users who have both
`calls.register_extension` and `calls.make_call`.

Unassigning, removing a member, deleting an account and taking away
`calls.register_extension` or `calls.make_call` replace both passwords, delete the registrations in
`ps_contacts` and close the softphone connections. They do this for the user's
assigned extensions and for any extension whose current external password was
generated by that user, assigned or not. Losing `extensions.manage`, or platform
admin rights, does the same for the latter, unless the user is still assigned to
the extension and keeps both `calls` permissions. If Asterisk Realtime cannot be
updated the request fails with 502, nothing is changed, and it can be repeated.
Calls already in progress are not hung up.

## GXW4108 lines and outside calls

Apply `db/migrations/014_fxo_lines.sql` after 013, before starting this gateway.
A line is one FXO port of a Grandstream GXW4108: a trunk with provider
`gxw4108`, its own SIP user and password, one call at a time, belonging to one
tenant. Generic and Twilio trunks are only saved; they are never sent to
Asterisk.

- Lines need `ASTERISK_TENANT_CONTEXTS=true`, also for tenant 1, and
  `ASTERISK_SIP_ADDRESS` to show a password. The gateway registers over
  `ASTERISK_SIP_TRANSPORT`. Without the flag a new line stays pending.
- Incoming calls ring the line's inbound number, a copy of that number's route
  in `echopbx-tNNN-inbound`. That context never dials out. The route may not use
  `goto`.
- Outside calls are off by default and switched on per extension. Dial `0`
  before the number; emergency numbers need it too (`0112`). Only digits are
  dialled, and numbers starting `99` after the prefix are refused, because the
  GXW4108 uses that to choose a port. The tenant's lines are tried in name order.
  Transferring a call to an outside number is refused.
- `ps_endpoints` also needs `identify_by`, `allow_transfer`, `allow_subscribe`,
  `trust_id_inbound` and `dtmf_mode`.
- A change that cannot be written to Asterisk leaves the tenant's published lines
  in state `error`. The next change that is written restores each line whose SIP
  account Asterisk still has; retry any other with
  `POST /v1/sip-trunks/{id}/provision`.
- At startup the gateway rewrites every tenant's line dialplans, retrying while
  Asterisk Realtime is unavailable.

The generated dialplan has not yet been run on an Asterisk or a GXW4108.

## Calls between tenants

**Apply `db/migrations/015_tenant_links.sql` as `echopbx_migrator` or a
superuser, after backing up, before starting this gateway.** Without it,
provisioning extensions and deleting extensions or tenants fail.

Two tenants that both agree can call each other's chosen extensions by dialling
`*<tenant number>*<extension>`, for example `*12*101`. The tenant number has no
leading zeros. It needs `ASTERISK_TENANT_CONTEXTS=true`; with the flag off,
links can still be revoked, but not requested, accepted or changed.

An administrator of one tenant asks another by its number, and an administrator
of that tenant accepts. Each side then chooses which of its own extensions the
other may call; none by default. Either side can revoke. Calls in progress
finish.

| Route | Who | Result |
|---|---|---|
| `GET /v1/tenant-links` | owner or admin, platform admin | the tenant's links |
| `POST /v1/tenant-links` `{"tenantNumber":12}` | own administrator | 201 with the link; 400, 404, 409 |
| `POST /v1/tenant-links/{id}/accept` | own administrator of the tenant asked | 204; 403, 409 |
| `DELETE /v1/tenant-links/{id}` | pending: own administrator (cancel or reject); accepted or revoked: own administrator or platform admin | 204; 502 |
| `PUT /v1/tenant-links/{id}/extensions` `{"extensionIds":[]}` | own administrator | 204; 400, 409, 502 |

An "own administrator" holds the `owner` or `admin` role in a membership of that
tenant. Being a platform admin is not enough, and custom roles do not count. A
tenant that is not one of the two gets 404.

- Every extension of the calling tenant, on either device, may dial what the
  other side chose. There is no choice per caller.
- A call rings the chosen extension's switched-on devices for 30 seconds. Its
  tenant's dialplan route for that number is not run, and phone forwarding is
  ignored. With no device on, the number does not exist. The called phone shows
  `*<caller tenant>*<caller extension>`, which can be called back only if that
  extension is chosen in the other direction.
- Nobody can be blind-transferred into a link, and trunk calls cannot use it.
- **Not prevented:** a person on a phone can still join two of their own calls
  by attended transfer or a three-way call, connecting a linked tenant to a
  third tenant or an outside caller.
- A revocation that cannot be written to Asterisk answers 502 and leaves the
  link listed as `revoked`, with calls possibly still going through. Repeat the
  request; the gateway also finishes it at startup.
- Deleting an extension or a tenant removes it from other tenants' dialplans
  first, and is refused if that cannot be done.
- Patterns starting `_*` in a phone context are reserved.

The generated dialplan has not yet been run on an Asterisk.

## Keycloak sign-in

The console uses a server-side OIDC authorization-code flow with PKCE S256. The
Gateway validates the ID token and establishes its own HttpOnly session; browser
JavaScript never receives Keycloak access or ID tokens. Configure
`ECHOPBX_OIDC_ISSUER`, `ECHOPBX_OIDC_CLIENT_ID`, `ECHOPBX_OIDC_CLIENT_SECRET`,
`ECHOPBX_OIDC_REDIRECT_URL`, and `ECHOPBX_OIDC_CONSOLE_URL` in the ignored local
environment file. Keep the confidential-client secret out of Git and chat.

The first Keycloak sign-in links to the active EchoPBX account with the same
verified email address, or creates an account that belongs to no tenant until it
accepts an invite. EchoPBX roles remain authoritative. Apply
`db/migrations/004_keycloak_identity.sql` to the EchoPBX application database
before trying the first OIDC login. Do not apply it to Asterisk Realtime.

The development Keycloak client allows the local callback URLs and local
post-logout URLs. Add `https://echopbx.mariopdev.com/v1/auth/callback` and the
matching production post-logout URL to the client once that deployment route is
active; do not broaden redirects to wildcards.

## Sound library

Apply `db/migrations/020_sounds.sql`. Uploaded prompts and hold music are
stored in the application database; the `echopbx-sounds` program on the
Asterisk machine fetches them from `/v1/sync/` (`make sounds-agent`,
`packaging/sounds/install.sh`). Installing it is described in
[packaging/sounds/README.md](packaging/sounds/README.md).

- `ECHOPBX_SYNC_TOKEN` (YAML `sync.token`): the secret that program signs in
  with, at least 32 bytes (`openssl rand -hex 32`). The gateway refuses to start
  with a shorter one, and serves `/v1/sync/` only when it is set. It covers every
  tenant's sounds: set the same value in `/etc/echopbx/sounds.env` on the
  Asterisk machine and keep it out of Git and chat.

## Validate

```sh
go test ./...
go vet ./...
```

The database tests skip unless `ECHOPBX_TEST_DATABASE_URL` is set. To run them
against a disposable PostgreSQL container, first `eval "$(scripts/test-db.sh)"`.

The automated tests cover API authorization, extension assignment, credential
handling, Realtime projection, and SIP WebSocket proxy behavior with fakes.
They do not prove compatibility with the actual configured PostgreSQL/Asterisk
instance or end-to-end WebRTC media. Perform interoperability testing only on
a disposable Asterisk 24 and TURN environment; do not test-call the in-use VM.
