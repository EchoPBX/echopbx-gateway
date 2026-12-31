-- Every user role, extension, trunk, contact, call and dialplan context belongs
-- to a tenant. Existing data moves into tenant 1 ("Default") and existing owners
-- become platform admins.
-- Apply once to the EchoPBX database as echopbx_migrator or a superuser, after
-- backing it up: psql -v ON_ERROR_STOP=1 -f 012_tenants.sql
BEGIN;

CREATE TABLE public.tenants (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    number INTEGER NOT NULL,
    name TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT tenants_number_unique UNIQUE (number),
    CONSTRAINT tenants_number_check CHECK (number BETWEEN 1 AND 999),
    CONSTRAINT tenants_name_length CHECK (char_length(name) BETWEEN 1 AND 80)
);
CREATE UNIQUE INDEX tenants_name_unique ON public.tenants (lower(name));
INSERT INTO public.tenants (number, name) VALUES (1, 'Default');

ALTER TABLE public.users ADD COLUMN platform_admin BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE public.users SET platform_admin = TRUE WHERE lower(role) = 'owner';

-- Roles and their grants are per tenant.
ALTER TABLE public.roles ADD COLUMN tenant_id UUID REFERENCES public.tenants (id) ON DELETE CASCADE;
ALTER TABLE public.role_permissions ADD COLUMN tenant_id UUID;
UPDATE public.roles SET tenant_id = (SELECT id FROM public.tenants WHERE number = 1);
UPDATE public.role_permissions SET tenant_id = (SELECT id FROM public.tenants WHERE number = 1);
-- Platform state is for platform admins only; no tenant role can grant it.
DELETE FROM public.role_permissions WHERE permission = 'system.state.view';
ALTER TABLE public.role_permissions DROP CONSTRAINT role_permissions_role_name_fkey;
ALTER TABLE public.role_permissions DROP CONSTRAINT role_permissions_pkey;
ALTER TABLE public.roles DROP CONSTRAINT roles_pkey;
ALTER TABLE public.roles ALTER COLUMN tenant_id SET NOT NULL;
ALTER TABLE public.roles ADD CONSTRAINT roles_pkey PRIMARY KEY (tenant_id, name);
ALTER TABLE public.role_permissions ALTER COLUMN tenant_id SET NOT NULL;
ALTER TABLE public.role_permissions ADD CONSTRAINT role_permissions_pkey PRIMARY KEY (tenant_id, role_name, permission);
ALTER TABLE public.role_permissions ADD CONSTRAINT role_permissions_role_fkey
    FOREIGN KEY (tenant_id, role_name) REFERENCES public.roles (tenant_id, name) ON UPDATE CASCADE ON DELETE CASCADE;

CREATE TABLE public.tenant_memberships (
    tenant_id UUID NOT NULL REFERENCES public.tenants (id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES public.users (id) ON DELETE CASCADE,
    role TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, user_id),
    CONSTRAINT tenant_memberships_role_fkey
        FOREIGN KEY (tenant_id, role) REFERENCES public.roles (tenant_id, name) ON UPDATE CASCADE
);
CREATE INDEX tenant_memberships_by_user ON public.tenant_memberships (user_id);
-- A role name without a definition would grant nothing; keep the account as an agent.
INSERT INTO public.tenant_memberships (tenant_id, user_id, role)
SELECT t.id, u.id, COALESCE(r.name, 'agent')
  FROM public.users u
  JOIN public.tenants t ON t.number = 1
  LEFT JOIN public.roles r ON r.tenant_id = t.id AND r.name = u.role;

-- Extensions and trunks block deleting their tenant.
ALTER TABLE public.extensions ADD COLUMN tenant_id UUID REFERENCES public.tenants (id);
UPDATE public.extensions SET tenant_id = (SELECT id FROM public.tenants WHERE number = 1);
ALTER TABLE public.extensions ALTER COLUMN tenant_id SET NOT NULL;
ALTER TABLE public.extensions DROP CONSTRAINT extensions_extension_key;
ALTER TABLE public.extensions ADD CONSTRAINT extensions_tenant_extension_unique UNIQUE (tenant_id, extension);
ALTER TABLE public.extensions ADD CONSTRAINT extensions_tenant_id_unique UNIQUE (tenant_id, id);

ALTER TABLE public.sip_trunks ADD COLUMN tenant_id UUID REFERENCES public.tenants (id);
UPDATE public.sip_trunks SET tenant_id = (SELECT id FROM public.tenants WHERE number = 1);
ALTER TABLE public.sip_trunks ALTER COLUMN tenant_id SET NOT NULL;
ALTER TABLE public.sip_trunks DROP CONSTRAINT sip_trunks_name_unique;
ALTER TABLE public.sip_trunks ADD CONSTRAINT sip_trunks_tenant_name_unique UNIQUE (tenant_id, name);

-- Contacts and calls are not tied to a membership: platform admins use tenants
-- they are not members of.
ALTER TABLE public.contacts ADD COLUMN tenant_id UUID REFERENCES public.tenants (id) ON DELETE CASCADE;
UPDATE public.contacts SET tenant_id = (SELECT id FROM public.tenants WHERE number = 1);
ALTER TABLE public.contacts ALTER COLUMN tenant_id SET NOT NULL;
ALTER TABLE public.contacts DROP CONSTRAINT contacts_user_number_unique;
ALTER TABLE public.contacts ADD CONSTRAINT contacts_tenant_user_number_unique UNIQUE (tenant_id, user_id, number);

ALTER TABLE public.call_records ADD COLUMN tenant_id UUID REFERENCES public.tenants (id) ON DELETE CASCADE;
UPDATE public.call_records SET tenant_id = (SELECT id FROM public.tenants WHERE number = 1);
ALTER TABLE public.call_records ALTER COLUMN tenant_id SET NOT NULL;
ALTER TABLE public.call_records DROP CONSTRAINT call_records_extension_id_fkey;
ALTER TABLE public.call_records ADD CONSTRAINT call_records_extension_fkey
    FOREIGN KEY (tenant_id, extension_id) REFERENCES public.extensions (tenant_id, id) ON DELETE SET NULL (extension_id);
CREATE INDEX call_records_tenant_user_started ON public.call_records (tenant_id, user_id, started_at DESC);

-- Context names stay unique across tenants: Asterisk has one namespace.
ALTER TABLE public.dialplan_contexts ADD COLUMN tenant_id UUID REFERENCES public.tenants (id) ON DELETE CASCADE;
UPDATE public.dialplan_contexts SET tenant_id = (SELECT id FROM public.tenants WHERE number = 1);
ALTER TABLE public.dialplan_contexts ALTER COLUMN tenant_id SET NOT NULL;
CREATE INDEX dialplan_contexts_by_tenant ON public.dialplan_contexts (tenant_id);

-- An assignment joins a member and an extension of the same tenant.
ALTER TABLE public.user_extensions ADD COLUMN tenant_id UUID;
UPDATE public.user_extensions SET tenant_id = (SELECT id FROM public.tenants WHERE number = 1);
ALTER TABLE public.user_extensions ALTER COLUMN tenant_id SET NOT NULL;
ALTER TABLE public.user_extensions ADD CONSTRAINT user_extensions_extension_tenant_fkey
    FOREIGN KEY (tenant_id, extension_id) REFERENCES public.extensions (tenant_id, id) ON DELETE CASCADE;
ALTER TABLE public.user_extensions ADD CONSTRAINT user_extensions_membership_fkey
    FOREIGN KEY (tenant_id, user_id) REFERENCES public.tenant_memberships (tenant_id, user_id) ON DELETE CASCADE;
CREATE INDEX user_extensions_by_member ON public.user_extensions (tenant_id, user_id);

-- Only the SHA-256 digest of an invite token is stored.
CREATE TABLE public.invites (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email TEXT NOT NULL,
    token_hash BYTEA NOT NULL UNIQUE,
    created_by UUID REFERENCES public.users (id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    accepted_at TIMESTAMPTZ
);
CREATE TABLE public.invite_tenants (
    invite_id UUID NOT NULL REFERENCES public.invites (id) ON DELETE CASCADE,
    tenant_id UUID NOT NULL REFERENCES public.tenants (id) ON DELETE CASCADE,
    role TEXT NOT NULL,
    PRIMARY KEY (invite_id, tenant_id),
    CONSTRAINT invite_tenants_role_fkey
        FOREIGN KEY (tenant_id, role) REFERENCES public.roles (tenant_id, name) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX invite_tenants_by_tenant ON public.invite_tenants (tenant_id);

ALTER TABLE public.tenants OWNER TO echopbx_migrator;
ALTER TABLE public.tenant_memberships OWNER TO echopbx_migrator;
ALTER TABLE public.invites OWNER TO echopbx_migrator;
ALTER TABLE public.invite_tenants OWNER TO echopbx_migrator;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.tenants, public.tenant_memberships, public.invites, public.invite_tenants TO echopbx_app;

COMMIT;
