-- Each extension has two devices with their own credentials: the EchoPBX
-- softphone and an external SIP account. Existing extensions keep the softphone
-- only. sip_password_external_issued_to is who was last shown the external
-- password; their loss of access replaces it.
-- Apply once after 012, as echopbx_migrator or a superuser:
-- psql -v ON_ERROR_STOP=1 -f 013_extension_devices.sql
BEGIN;

ALTER TABLE public.extensions
    ADD COLUMN softphone_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN sip_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN sip_password_external_ciphertext BYTEA,
    ADD COLUMN sip_password_external_issued_to UUID REFERENCES public.users(id) ON DELETE SET NULL;

COMMIT;
