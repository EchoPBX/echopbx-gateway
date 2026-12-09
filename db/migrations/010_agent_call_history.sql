-- The built-in agent role can see its own call history.
BEGIN;
INSERT INTO role_permissions(role_name, permission)
VALUES ('agent', 'calls.history.view')
ON CONFLICT DO NOTHING;
COMMIT;
