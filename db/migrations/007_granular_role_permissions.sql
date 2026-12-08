-- Expand call permissions into actions and normalize dialplan/history names.
BEGIN;
INSERT INTO role_permissions(role_name,permission)
SELECT rp.role_name,m.new_permission
FROM role_permissions rp
CROSS JOIN LATERAL (VALUES
  ('calls.use','calls.register_extension'),
  ('calls.use','calls.make_call'),
  ('history.view','calls.history.view'),
  ('dialplan.manage','dialplans.manage')
) AS m(old_permission,new_permission)
WHERE rp.permission=m.old_permission
ON CONFLICT DO NOTHING;

-- Preserve full access for the built-in administrative roles regardless of
-- whether their older permission rows had already been customized.
INSERT INTO role_permissions(role_name,permission)
SELECT r.name,p.permission FROM roles r CROSS JOIN (VALUES
 ('calls.register_extension'),('calls.make_call'),('calls.history.view'),
 ('users.manage'),('extensions.manage'),('dialplans.manage'),('trunks.manage'),
 ('system.roles.manage'),('system.state.view')
) AS p(permission)
WHERE r.name IN ('owner','admin') ON CONFLICT DO NOTHING;

DELETE FROM role_permissions WHERE permission IN ('calls.use','history.view','dialplan.manage');
COMMIT;
