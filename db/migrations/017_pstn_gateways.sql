-- Lines are no longer tied to the GXW4108: a PSTN gateway is any analog gateway
-- with one SIP account per port. 'gxw4108' stays as a model, for its setup help.
-- Apply once after 016, as echopbx_migrator or a superuser:
-- psql -v ON_ERROR_STOP=1 -f 017_pstn_gateways.sql
BEGIN;

ALTER TABLE public.gateways
    ADD COLUMN model TEXT NOT NULL DEFAULT 'other' CHECK (model IN ('gxw4108', 'other')),
    ADD COLUMN port_count SMALLINT NOT NULL DEFAULT 8 CHECK (port_count BETWEEN 1 AND 32);
UPDATE public.gateways SET model = 'gxw4108';

ALTER TABLE public.sip_trunks
    DROP CONSTRAINT sip_trunks_provider_check,
    DROP CONSTRAINT sip_trunks_gxw4108_credentials_check,
    DROP CONSTRAINT sip_trunks_port_check;
DROP INDEX public.sip_trunks_gxw4108_auth_username;

UPDATE public.sip_trunks SET provider = 'pstn' WHERE provider = 'gxw4108';

-- A port within the gateway's own count is checked by the gateway.
ALTER TABLE public.sip_trunks
    ADD CONSTRAINT sip_trunks_provider_check CHECK (provider IN ('generic', 'twilio', 'pstn')),
    ADD CONSTRAINT sip_trunks_pstn_credentials_check CHECK (provider <> 'pstn' OR auth_type = 'credentials'),
    ADD CONSTRAINT sip_trunks_port_check CHECK ((gateway_id IS NULL) = (port IS NULL) AND port BETWEEN 1 AND 32 AND (gateway_id IS NULL OR provider = 'pstn'));
CREATE UNIQUE INDEX sip_trunks_pstn_auth_username ON public.sip_trunks (auth_username) WHERE provider = 'pstn';

COMMIT;
