-- Persist per-extension SIP credentials in the canonical EchoPBX database.
-- Passwords are AES-GCM ciphertext here; Asterisk's ps_auths table needs the
-- plaintext userpass credential to validate SIP Digest authentication.
BEGIN;

ALTER TABLE public.extensions
    ADD COLUMN IF NOT EXISTS sip_auth_username TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS sip_password_ciphertext BYTEA;

-- Previously active records were only EchoPBX records; they are not ready for
-- browser calling until a real SIP credential has been projected to Asterisk.
UPDATE public.extensions
   SET provisioning_state = 'pending',
       sip_endpoint_id = 'echopbx_' || extension,
       sip_auth_username = 'echopbx_' || extension
 WHERE sip_password_ciphertext IS NULL OR sip_auth_username = '' OR sip_endpoint_id = extension;

COMMIT;
