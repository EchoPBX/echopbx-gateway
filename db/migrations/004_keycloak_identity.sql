-- Link pre-provisioned EchoPBX accounts to the immutable OIDC subject.
-- Apply only to the EchoPBX application database, not the Asterisk Realtime DB.
BEGIN;

ALTER TABLE users ADD COLUMN IF NOT EXISTS oidc_subject TEXT;
CREATE UNIQUE INDEX IF NOT EXISTS users_oidc_subject_unique ON users(oidc_subject) WHERE oidc_subject IS NOT NULL;

COMMIT;
