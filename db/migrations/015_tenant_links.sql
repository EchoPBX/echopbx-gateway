-- Links between tenants. An admin of one tenant asks the other tenant to link;
-- an admin of the other tenant accepts. Each side then chooses which of its own
-- extensions the other side may call. One link per pair of tenants.
-- Apply once after 014, as echopbx_migrator or a superuser, after backing up:
-- psql -v ON_ERROR_STOP=1 -f 015_tenant_links.sql
BEGIN;

CREATE TABLE public.tenant_links (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    requester_id UUID NOT NULL REFERENCES public.tenants (id) ON DELETE CASCADE,
    target_id UUID NOT NULL REFERENCES public.tenants (id) ON DELETE CASCADE,
    state TEXT NOT NULL DEFAULT 'pending',
    requested_by UUID REFERENCES public.users (id) ON DELETE SET NULL,
    accepted_by UUID REFERENCES public.users (id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT tenant_links_state_check CHECK (state IN ('pending', 'accepted', 'revoked')),
    CONSTRAINT tenant_links_not_self CHECK (requester_id <> target_id)
);
-- Either direction counts as the same pair.
CREATE UNIQUE INDEX tenant_links_pair_unique
    ON public.tenant_links (least(requester_id, target_id), greatest(requester_id, target_id));
CREATE INDEX tenant_links_by_requester ON public.tenant_links (requester_id);
CREATE INDEX tenant_links_by_target ON public.tenant_links (target_id);

-- The extensions one side has chosen for the other. tenant_id is the side that
-- chose them; the application keeps it to a party of the link.
CREATE TABLE public.tenant_link_extensions (
    link_id UUID NOT NULL REFERENCES public.tenant_links (id) ON DELETE CASCADE,
    tenant_id UUID NOT NULL,
    extension_id UUID NOT NULL,
    PRIMARY KEY (link_id, extension_id),
    CONSTRAINT tenant_link_extensions_extension_fkey
        FOREIGN KEY (tenant_id, extension_id) REFERENCES public.extensions (tenant_id, id) ON DELETE CASCADE
);
CREATE INDEX tenant_link_extensions_by_extension ON public.tenant_link_extensions (tenant_id, extension_id);

ALTER TABLE public.tenant_links OWNER TO echopbx_migrator;
ALTER TABLE public.tenant_link_extensions OWNER TO echopbx_migrator;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.tenant_links, public.tenant_link_extensions TO echopbx_app;

COMMIT;
