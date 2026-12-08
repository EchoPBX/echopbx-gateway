-- Keep the OIDC ID token with the application session so logout can send
-- id_token_hint. A browser cookie cannot reliably hold the full token.
-- Apply only to the EchoPBX application database, not Asterisk Realtime.
BEGIN;

ALTER TABLE auth_sessions ADD COLUMN IF NOT EXISTS oidc_id_token TEXT;

COMMIT;
