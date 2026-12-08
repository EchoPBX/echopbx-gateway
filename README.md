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

## Keycloak sign-in

The console uses a server-side OIDC authorization-code flow with PKCE S256. The
Gateway validates the ID token and establishes its own HttpOnly session; browser
JavaScript never receives Keycloak access or ID tokens. Configure
`ECHOPBX_OIDC_ISSUER`, `ECHOPBX_OIDC_CLIENT_ID`, `ECHOPBX_OIDC_CLIENT_SECRET`,
`ECHOPBX_OIDC_REDIRECT_URL`, and `ECHOPBX_OIDC_CONSOLE_URL` in the ignored local
environment file. Keep the confidential-client secret out of Git and chat.

The first Keycloak sign-in links only to an existing active EchoPBX account with
the same verified email address. EchoPBX roles remain authoritative; new users
must first be provisioned in EchoPBX. Apply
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

The automated tests cover API authorization, extension assignment, credential
handling, Realtime projection, and SIP WebSocket proxy behavior with fakes.
They do not prove compatibility with the actual configured PostgreSQL/Asterisk
instance or end-to-end WebRTC media. Perform interoperability testing only on
a disposable Asterisk 24 and TURN environment; do not test-call the in-use VM.
