-- Call flows: what happens to a call, drawn as blocks. Each has an internal
-- number; phones dial it and outside lines can be pointed at it.
-- Apply once after 017, as echopbx_migrator or a superuser:
-- psql -v ON_ERROR_STOP=1 -f 018_call_flows.sql
BEGIN;

CREATE TABLE public.call_flows (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL REFERENCES public.tenants (id) ON DELETE CASCADE,
    -- key names the flow's extensions in Asterisk.
    key INTEGER GENERATED ALWAYS AS IDENTITY UNIQUE,
    name TEXT NOT NULL,
    number TEXT NOT NULL,
    graph JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT call_flows_tenant_name_unique UNIQUE (tenant_id, name),
    CONSTRAINT call_flows_tenant_number_unique UNIQUE (tenant_id, number)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.call_flows TO echopbx_app;

COMMIT;
