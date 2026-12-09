-- EchoPBX dialplan routes. Asterisk Realtime rows are a projection of these tables.
-- Apply to the EchoPBX database as echopbx_migrator or a superuser.
BEGIN;

CREATE TABLE IF NOT EXISTS public.dialplan_contexts (
    name TEXT PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT dialplan_contexts_name_check CHECK (name ~ '^echopbx-[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$')
);

CREATE TABLE IF NOT EXISTS public.dialplan_routes (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    context TEXT NOT NULL REFERENCES public.dialplan_contexts (name) ON UPDATE CASCADE ON DELETE RESTRICT,
    extension TEXT NOT NULL,
    display_name TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT dialplan_routes_extension_check CHECK (extension ~ '^[0-9]{1,16}$' OR extension ~ '^_[0-9XZN.*#]{1,16}$'),
    CONSTRAINT dialplan_routes_name_length CHECK (char_length(display_name) <= 80),
    CONSTRAINT dialplan_routes_context_extension_unique UNIQUE (context, extension)
);

CREATE TABLE IF NOT EXISTS public.dialplan_steps (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    route_id UUID NOT NULL REFERENCES public.dialplan_routes (id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    kind TEXT NOT NULL,
    config JSONB NOT NULL DEFAULT '{}'::jsonb,
    CONSTRAINT dialplan_steps_position_check CHECK (position BETWEEN 1 AND 40),
    CONSTRAINT dialplan_steps_kind_check CHECK (kind IN ('answer', 'dial', 'playback', 'wait', 'hangup', 'goto', 'noop')),
    CONSTRAINT dialplan_steps_route_position_unique UNIQUE (route_id, position)
);

CREATE INDEX IF NOT EXISTS dialplan_steps_route ON public.dialplan_steps (route_id, position);

ALTER TABLE public.dialplan_contexts OWNER TO echopbx_migrator;
ALTER TABLE public.dialplan_routes OWNER TO echopbx_migrator;
ALTER TABLE public.dialplan_steps OWNER TO echopbx_migrator;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.dialplan_contexts, public.dialplan_routes, public.dialplan_steps TO echopbx_app;

COMMIT;
