-- EchoPBX configuration lifecycle for internal extensions and carrier SIP domains.
-- Apply to the `echopbx` database as `echopbx_migrator`.
BEGIN;

ALTER TABLE public.extensions
    ADD COLUMN IF NOT EXISTS provisioning_state TEXT NOT NULL DEFAULT 'active';

DO $$ BEGIN
    ALTER TABLE public.extensions
        ADD CONSTRAINT extensions_provisioning_state_check
        CHECK (provisioning_state IN ('pending', 'active', 'error'));
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;

CREATE TABLE IF NOT EXISTS public.sip_trunks (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name TEXT NOT NULL,
    provider TEXT NOT NULL DEFAULT 'generic',
    sip_domain TEXT NOT NULL,
    outbound_proxy TEXT NOT NULL DEFAULT '',
    auth_type TEXT NOT NULL DEFAULT 'ip_acl',
    auth_username TEXT NOT NULL DEFAULT '',
    secret_ciphertext BYTEA,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    provisioning_state TEXT NOT NULL DEFAULT 'pending',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT sip_trunks_provider_check CHECK (provider IN ('generic', 'twilio')),
    CONSTRAINT sip_trunks_auth_type_check CHECK (auth_type IN ('ip_acl', 'credentials')),
    CONSTRAINT sip_trunks_provisioning_state_check CHECK (provisioning_state IN ('pending', 'active', 'error')),
    CONSTRAINT sip_trunks_name_unique UNIQUE (name),
    CONSTRAINT sip_trunks_auth_consistency_check CHECK (
        (auth_type = 'ip_acl' AND auth_username = '' AND secret_ciphertext IS NULL)
        OR
        (auth_type = 'credentials' AND auth_username <> '' AND secret_ciphertext IS NOT NULL)
    )
);

CREATE INDEX IF NOT EXISTS sip_trunks_enabled ON public.sip_trunks(enabled, name);

COMMIT;
