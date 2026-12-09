-- Personal address book and web-phone call history, both owned by the EchoPBX user.
-- Apply to the EchoPBX database as echopbx_migrator or a superuser.
BEGIN;

CREATE TABLE IF NOT EXISTS public.contacts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    display_name TEXT NOT NULL,
    number TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT contacts_name_length CHECK (char_length(display_name) BETWEEN 1 AND 80),
    CONSTRAINT contacts_number_length CHECK (char_length(number) BETWEEN 2 AND 32),
    CONSTRAINT contacts_user_number_unique UNIQUE (user_id, number)
);

CREATE TABLE IF NOT EXISTS public.call_records (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    extension_id UUID REFERENCES public.extensions(id) ON DELETE SET NULL,
    direction TEXT NOT NULL,
    remote_number TEXT NOT NULL,
    started_at TIMESTAMPTZ NOT NULL,
    ended_at TIMESTAMPTZ NOT NULL,
    disposition TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT call_records_direction_check CHECK (direction IN ('incoming', 'outgoing')),
    CONSTRAINT call_records_disposition_check CHECK (disposition IN ('answered', 'missed', 'cancelled', 'failed')),
    CONSTRAINT call_records_number_length CHECK (char_length(remote_number) BETWEEN 2 AND 32),
    CONSTRAINT call_records_time_order CHECK (ended_at >= started_at)
);

CREATE INDEX IF NOT EXISTS call_records_user_started ON public.call_records (user_id, started_at DESC);
CREATE INDEX IF NOT EXISTS contacts_user_name ON public.contacts (user_id, lower(display_name));

ALTER TABLE public.contacts OWNER TO echopbx_migrator;
ALTER TABLE public.call_records OWNER TO echopbx_migrator;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.contacts, public.call_records TO echopbx_app;

COMMIT;
