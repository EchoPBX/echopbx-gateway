-- roles and role_permissions were created by the database owner, so the
-- default privileges for echopbx_migrator never reached echopbx_app.
-- Apply to the EchoPBX database as the table owner or a superuser.
BEGIN;

ALTER TABLE public.roles OWNER TO echopbx_migrator;
ALTER TABLE public.role_permissions OWNER TO echopbx_migrator;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.roles, public.role_permissions TO echopbx_app;

COMMIT;
