-- Tenant sound library: prompts for call flows and tracks grouped in
-- music-on-hold collections. The audio is stored here.
-- Apply once after 019, as echopbx_migrator or a superuser:
-- psql -v ON_ERROR_STOP=1 -f 020_sounds.sql
BEGIN;

CREATE TABLE public.music_collections (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL REFERENCES public.tenants (id) ON DELETE CASCADE,
    -- key names the collection's class in Asterisk.
    key INTEGER GENERATED ALWAYS AS IDENTITY UNIQUE,
    name TEXT NOT NULL,
    CONSTRAINT music_collections_name_unique UNIQUE (tenant_id, name),
    CONSTRAINT music_collections_tenant_id_unique UNIQUE (tenant_id, id),
    CONSTRAINT music_collections_name_length CHECK (char_length(name) BETWEEN 1 AND 80)
);

CREATE TABLE public.sounds (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL REFERENCES public.tenants (id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    kind TEXT NOT NULL,
    -- Set for a track of a collection only.
    collection_id UUID,
    data BYTEA NOT NULL,
    sha256 TEXT NOT NULL,
    bytes INTEGER NOT NULL,
    millis INTEGER NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT sounds_name_length CHECK (char_length(name) BETWEEN 1 AND 80),
    CONSTRAINT sounds_kind_check CHECK (kind IN ('prompt', 'music')),
    CONSTRAINT sounds_collection_check CHECK ((kind = 'music') = (collection_id IS NOT NULL)),
    -- The composite key keeps a track in a collection of its own tenant.
    CONSTRAINT sounds_collection_fkey
        FOREIGN KEY (tenant_id, collection_id) REFERENCES public.music_collections (tenant_id, id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX sounds_prompt_name_unique ON public.sounds (tenant_id, name) WHERE kind = 'prompt';
CREATE UNIQUE INDEX sounds_track_name_unique ON public.sounds (collection_id, name) WHERE kind = 'music';
CREATE INDEX sounds_by_tenant ON public.sounds (tenant_id);

-- The collection a tenant plays on hold.
CREATE TABLE public.tenant_hold_music (
    tenant_id UUID PRIMARY KEY REFERENCES public.tenants (id) ON DELETE CASCADE,
    collection_id UUID NOT NULL,
    CONSTRAINT tenant_hold_music_collection_fkey
        FOREIGN KEY (tenant_id, collection_id) REFERENCES public.music_collections (tenant_id, id) ON DELETE CASCADE
);

-- Owners and admins may manage sounds, as they may extensions.
INSERT INTO public.role_permissions (tenant_id, role_name, permission)
SELECT r.tenant_id, r.name, 'sounds.manage'
  FROM public.roles r
 WHERE r.name IN ('owner', 'admin')
ON CONFLICT DO NOTHING;

ALTER TABLE public.music_collections OWNER TO echopbx_migrator;
ALTER TABLE public.sounds OWNER TO echopbx_migrator;
ALTER TABLE public.tenant_hold_music OWNER TO echopbx_migrator;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.music_collections, public.sounds, public.tenant_hold_music TO echopbx_app;

COMMIT;
