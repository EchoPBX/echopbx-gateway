-- A GXW4108 is one device with 8 FXO ports. A gateway groups its lines, and each
-- line sits on one port. Lines made before this are placed in name order, eight
-- to a gateway; check their port numbers in the console.
-- Apply once after 015, as echopbx_migrator or a superuser:
-- psql -v ON_ERROR_STOP=1 -f 016_gateways.sql
BEGIN;

CREATE TABLE public.gateways (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL REFERENCES public.tenants (id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT gateways_tenant_name_unique UNIQUE (tenant_id, name),
    CONSTRAINT gateways_tenant_id_unique UNIQUE (tenant_id, id)
);

ALTER TABLE public.sip_trunks
    ADD COLUMN gateway_id UUID,
    ADD COLUMN port SMALLINT;

WITH placed AS (
    SELECT id, tenant_id, row_number() OVER (PARTITION BY tenant_id ORDER BY name, id) - 1 AS n
    FROM public.sip_trunks WHERE provider = 'gxw4108'
), made AS (
    INSERT INTO public.gateways (tenant_id, name)
    SELECT DISTINCT tenant_id, CASE WHEN n / 8 = 0 THEN 'GXW4108' ELSE 'GXW4108 ' || (n / 8 + 1) END FROM placed
    RETURNING id, tenant_id, name
)
UPDATE public.sip_trunks s SET gateway_id = made.id, port = placed.n % 8 + 1
FROM placed JOIN made ON made.tenant_id = placed.tenant_id
    AND made.name = CASE WHEN placed.n / 8 = 0 THEN 'GXW4108' ELSE 'GXW4108 ' || (placed.n / 8 + 1) END
WHERE s.id = placed.id;

-- The tenant is part of the key, so a line cannot sit on another tenant's gateway.
ALTER TABLE public.sip_trunks
    ADD CONSTRAINT sip_trunks_gateway_fkey FOREIGN KEY (tenant_id, gateway_id) REFERENCES public.gateways (tenant_id, id),
    ADD CONSTRAINT sip_trunks_port_check CHECK ((gateway_id IS NULL) = (port IS NULL) AND port BETWEEN 1 AND 8 AND (gateway_id IS NULL OR provider = 'gxw4108')),
    ADD CONSTRAINT sip_trunks_gateway_port_unique UNIQUE (gateway_id, port);

GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.gateways TO echopbx_app;

COMMIT;
