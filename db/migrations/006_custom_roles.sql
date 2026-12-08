-- Replace the fixed role enum with tenant-managed roles and permission grants.
BEGIN;
ALTER TABLE users DROP CONSTRAINT IF EXISTS users_role_check;
CREATE TABLE IF NOT EXISTS roles (
    name TEXT PRIMARY KEY,
    description TEXT NOT NULL DEFAULT '',
    system_role BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS role_permissions (
    role_name TEXT NOT NULL REFERENCES roles(name) ON UPDATE CASCADE ON DELETE CASCADE,
    permission TEXT NOT NULL,
    PRIMARY KEY (role_name, permission)
);
INSERT INTO roles(name,description,system_role) VALUES
 ('owner','Full system access',TRUE), ('admin','System administration',TRUE),
 ('supervisor','Call desk supervision',TRUE), ('agent','Phone-only access',TRUE)
ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions(role_name,permission)
SELECT r.name,p.permission FROM roles r CROSS JOIN (VALUES
 ('calls.use'),('history.view'),('users.manage'),('extensions.manage'),('dialplan.manage'),
 ('system.roles.manage'),('system.state.view'),('trunks.manage')
) AS p(permission) WHERE r.name IN ('owner','admin') ON CONFLICT DO NOTHING;
INSERT INTO role_permissions(role_name,permission) VALUES ('supervisor','calls.use'),('supervisor','history.view'),('agent','calls.use') ON CONFLICT DO NOTHING;
-- The application role reads and writes these tables at runtime. The migration
-- runner owns them, so it can grant that access.
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE roles, role_permissions TO echopbx_app;
COMMIT;
