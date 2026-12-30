-- GXW4108 FXO lines and the per-extension outside-call switch.
-- A line is a sip_trunks row with provider 'gxw4108': its own SIP user and
-- password, one call at a time, belonging to one tenant. Its incoming calls ring
-- inbound_number, a number routed inside the tenant.
-- Apply once after 013, as echopbx_migrator or a superuser:
-- psql -v ON_ERROR_STOP=1 -f 014_fxo_lines.sql
BEGIN;

ALTER TABLE public.sip_trunks
    ADD COLUMN inbound_number TEXT NOT NULL DEFAULT '';

ALTER TABLE public.sip_trunks DROP CONSTRAINT IF EXISTS sip_trunks_provider_check;
ALTER TABLE public.sip_trunks
    ADD CONSTRAINT sip_trunks_provider_check CHECK (provider IN ('generic', 'twilio', 'gxw4108'));

ALTER TABLE public.sip_trunks
    ADD CONSTRAINT sip_trunks_gxw4108_credentials_check CHECK (provider <> 'gxw4108' OR auth_type = 'credentials');

CREATE UNIQUE INDEX IF NOT EXISTS sip_trunks_gxw4108_auth_username
    ON public.sip_trunks (auth_username) WHERE provider = 'gxw4108';

ALTER TABLE public.extensions
    ADD COLUMN outside_calls_enabled BOOLEAN NOT NULL DEFAULT FALSE;

COMMIT;
