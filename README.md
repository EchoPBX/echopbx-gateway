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

Only tenant 1 is written to Asterisk for now. Other tenants' extensions and
dialplan routes stay pending until Asterisk contexts are per tenant.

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
