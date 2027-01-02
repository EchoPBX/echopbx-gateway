package config

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalDefaultsAndARIEnvironment(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	for key, value := range map[string]string{
		"ECHOPBX_HTTP_BIND":            "",
		"ECHOPBX_HTTP_PORT":            "",
		"ECHOPBX_DEV_MODE":             "",
		"ECHOPBX_DB_HOST":              "",
		"ECHOPBX_DB_PORT":              "",
		"ECHOPBX_DB_NAME":              "",
		"ECHOPBX_DB_USER":              "",
		"ECHOPBX_DB_PASSWORD":          "",
		"ECHOPBX_DB_SSLMODE":           "",
		"ASTERISK_RT_DB_HOST":          "",
		"ASTERISK_RT_DB_PORT":          "",
		"ASTERISK_RT_DB_NAME":          "",
		"ASTERISK_RT_DB_USER":          "",
		"ASTERISK_RT_DB_PASSWORD":      "",
		"ASTERISK_RT_DB_SSLMODE":       "",
		"ASTERISK_ARI_BASE_URL":        "http://192.168.1.33:8088/ari",
		"ASTERISK_ARI_USERNAME":        "echopbx-dev",
		"ASTERISK_ARI_PASSWORD":        "test-secret",
		"ASTERISK_ARI_APP":             "echopbx-dev",
		"ASTERISK_SIP_WS_UPSTREAM_URL": "",
	} {
		t.Setenv(key, value)
	}
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTP.Bind != "127.0.0.1" || c.HTTP.Port != 8080 || !c.HTTP.DevMode {
		t.Fatalf("unexpected local defaults: bind=%s port=%d dev=%v", c.HTTP.Bind, c.HTTP.Port, c.HTTP.DevMode)
	}
	if c.ARI.URL != "http://192.168.1.33:8088/ari" || c.ARI.Username != "echopbx-dev" || c.ARI.App != "echopbx-dev" {
		t.Fatal("ARI environment was not applied")
	}
	if c.Database.Port != 5432 || c.Database.SSLMode != "verify-full" {
		t.Fatalf("unexpected database defaults: port=%d sslmode=%s", c.Database.Port, c.Database.SSLMode)
	}
}

func TestEncryptionKeyMustBeBase64Encoded32Bytes(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ECHOPBX_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(c.SecretEncryptionKey, bytes.Repeat([]byte{7}, 32)) {
		t.Fatal("decoded encryption key does not match configured key")
	}
	t.Setenv("ECHOPBX_ENCRYPTION_KEY", "not-base64")
	if _, err := Load(""); err == nil {
		t.Fatal("invalid encryption key should be rejected")
	}
}

func TestDevelopmentModeRejectsNonLoopbackBind(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ECHOPBX_HTTP_BIND", "0.0.0.0")
	t.Setenv("ECHOPBX_DEV_MODE", "true")
	if _, err := Load(""); err == nil {
		t.Fatal("expected dev mode to reject a non-loopback bind")
	}
}

func TestTrustedProxyCIDRsAreValidated(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ECHOPBX_TRUSTED_PROXY_CIDRS", "10.20.0.0/16, 192.0.2.10/32")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.HTTP.TrustedProxyCIDRs) != 2 || c.HTTP.TrustedProxyCIDRs[0] != "10.20.0.0/16" {
		t.Fatalf("trusted proxy CIDRs were not loaded: %#v", c.HTTP.TrustedProxyCIDRs)
	}
	t.Setenv("ECHOPBX_TRUSTED_PROXY_CIDRS", "10.20.0.999/16")
	if _, err := Load(""); err == nil {
		t.Fatal("invalid trusted proxy CIDR should be rejected")
	}
}

func TestKeycloakOIDCConfigurationRequiresAllClientSettings(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ECHOPBX_OIDC_ISSUER", "https://identity.example.test/realms/EchoPBX")
	t.Setenv("ECHOPBX_OIDC_CLIENT_ID", "echopbx-gateway")
	t.Setenv("ECHOPBX_OIDC_CLIENT_SECRET", "a-long-local-client-secret")
	t.Setenv("ECHOPBX_OIDC_REDIRECT_URL", "http://127.0.0.1:8080/v1/auth/callback")
	t.Setenv("ECHOPBX_OIDC_CONSOLE_URL", "http://127.0.0.1:5173")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Auth.OIDCIssuer != "https://identity.example.test/realms/EchoPBX" || c.Auth.OIDCClientID != "echopbx-gateway" {
		t.Fatalf("Keycloak settings were not loaded: issuer=%q client=%q", c.Auth.OIDCIssuer, c.Auth.OIDCClientID)
	}
	t.Setenv("ECHOPBX_OIDC_CLIENT_SECRET", "")
	if _, err := Load(""); err == nil {
		t.Fatal("partial Keycloak configuration should be rejected")
	}
}

func TestDatabaseConfigurationLoadsCredentialsAndTLSMode(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ECHOPBX_DB_HOST", "192.168.1.20")
	t.Setenv("ECHOPBX_DB_PORT", "5433")
	t.Setenv("ECHOPBX_DB_NAME", "echopbx")
	t.Setenv("ECHOPBX_DB_USER", "echopbx_app")
	t.Setenv("ECHOPBX_DB_PASSWORD", "private-test-value")
	t.Setenv("ECHOPBX_DB_SSLMODE", "disable")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Database.Host != "192.168.1.20" || c.Database.Port != 5433 || c.Database.Name != "echopbx" || c.Database.User != "echopbx_app" || c.Database.SSLMode != "disable" {
		t.Fatalf("database environment was not applied (host=%s port=%d name=%s user=%s sslmode=%s)", c.Database.Host, c.Database.Port, c.Database.Name, c.Database.User, c.Database.SSLMode)
	}
}

func TestDatabaseConfigurationRejectsPartialCredentials(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ECHOPBX_DB_HOST", "192.168.1.20")
	t.Setenv("ECHOPBX_DB_PORT", "5432")
	t.Setenv("ECHOPBX_DB_NAME", "")
	t.Setenv("ECHOPBX_DB_USER", "")
	t.Setenv("ECHOPBX_DB_PASSWORD", "")
	if _, err := Load(""); err == nil {
		t.Fatal("expected incomplete database settings to be rejected")
	}
}

func TestAsteriskRealtimeDatabaseConfigurationIsSeparate(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	for key, value := range map[string]string{
		"ECHOPBX_DB_HOST": "192.0.2.10", "ECHOPBX_DB_PORT": "5432", "ECHOPBX_DB_NAME": "echopbx", "ECHOPBX_DB_USER": "echo", "ECHOPBX_DB_PASSWORD": "echo-secret", "ECHOPBX_DB_SSLMODE": "require",
		"ASTERISK_RT_DB_HOST": "192.0.2.10", "ASTERISK_RT_DB_PORT": "5432", "ASTERISK_RT_DB_NAME": "asterisk_realtime", "ASTERISK_RT_DB_USER": "rt_writer", "ASTERISK_RT_DB_PASSWORD": "rt-secret", "ASTERISK_RT_DB_SSLMODE": "require",
	} {
		t.Setenv(key, value)
	}
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.AsteriskRealtimeDatabase.Name != "asterisk_realtime" || c.AsteriskRealtimeDatabase.User != "rt_writer" || c.AsteriskRealtime.PJSIPTransport != "transport-ws" || c.AsteriskRealtime.PJSIPContext != "echopbx-internal" {
		t.Fatalf("Asterisk Realtime config/defaults not loaded: %#v", c.AsteriskRealtimeDatabase)
	}
	t.Setenv("ASTERISK_RT_DB_NAME", "echopbx")
	if _, err := Load(""); err == nil {
		t.Fatal("same PostgreSQL database must not be used for app and Asterisk Realtime")
	}
}

func TestAsteriskRealtimeRejectsPartialDatabaseSettings(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ASTERISK_RT_DB_HOST", "192.0.2.10")
	t.Setenv("ASTERISK_RT_DB_PORT", "5432")
	t.Setenv("ASTERISK_RT_DB_NAME", "")
	t.Setenv("ASTERISK_RT_DB_USER", "")
	t.Setenv("ASTERISK_RT_DB_PASSWORD", "")
	if _, err := Load(""); err == nil {
		t.Fatal("expected incomplete Asterisk Realtime DB settings to be rejected")
	}
}

func TestLoadEnvFileParsesQuotedSecretWithoutShellEvaluation(t *testing.T) {
	key := "ECHOPBX_TEST_SECRET_VALUE"
	t.Setenv(key, "")
	path := filepath.Join(t.TempDir(), "test.env")
	if err := os.WriteFile(path, []byte("# comment\n"+key+"=\"value with $dollar and # hash\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	if got, want := os.Getenv(key), "value with $dollar and # hash"; got != want {
		t.Fatalf("value = %q, want %q", got, want)
	}
}

func TestSoftphoneConfigurationRequiresWSSAndTURN(t *testing.T) {
	for key, value := range map[string]string{
		"ECHOPBX_ENV_FILE":                    "",
		"ECHOPBX_DEV_MODE":                    "true",
		"ECHOPBX_HTTP_BIND":                   "127.0.0.1",
		"ASTERISK_SIP_WS_UPSTREAM_URL":        "ws://192.0.2.10:8088/ws",
		"ECHOPBX_SOFTPHONE_WSS_URL":           "wss://console.example.test/v1/softphone/ws",
		"ECHOPBX_SOFTPHONE_SIP_DOMAIN":        "sip.example.test",
		"ECHOPBX_SOFTPHONE_TURN_SERVERS_JSON": `[{"urls":["turns:turn.example.test:5349"],"username":"echo","credential":"turn-secret"}]`,
		"ECHOPBX_SOFTPHONE_CREDENTIALS_JSON":  `{"1001":{"username":"1001","password":"a-long-random-secret"}}`,
	} {
		t.Setenv(key, value)
	}
	c, err := Load("")
	if err != nil {
		t.Fatalf("valid softphone config was rejected: %v", err)
	}
	if c.Softphone.Credentials["1001"].Username != "1001" || len(c.Softphone.TURNServers) != 1 {
		t.Fatal("softphone environment config was not decoded")
	}
	if c.Asterisk.SIPWebSocketURL != "ws://192.0.2.10:8088/ws" {
		t.Fatalf("Asterisk SIP upstream = %q", c.Asterisk.SIPWebSocketURL)
	}
	t.Setenv("ECHOPBX_SOFTPHONE_CREDENTIALS_JSON", "")
	if _, err := Load(""); err != nil {
		t.Fatalf("dynamic DB-backed credentials should not require a static env map: %v", err)
	}

	t.Setenv("ECHOPBX_SOFTPHONE_WSS_URL", "ws://sip.example.test/ws")
	if _, err := Load(""); err == nil {
		t.Fatal("non-loopback or non-EchoPBX ws:// softphone URL should be rejected")
	}
	t.Setenv("ECHOPBX_SOFTPHONE_WSS_URL", "ws://localhost:8080/v1/softphone/ws")
	if _, err := Load(""); err != nil {
		t.Fatalf("loopback WS should be allowed in local development: %v", err)
	}
	t.Setenv("ECHOPBX_DEV_MODE", "false")
	if _, err := Load(""); err == nil {
		t.Fatal("loopback ws:// softphone URL must not be allowed outside development")
	}
	t.Setenv("ECHOPBX_DEV_MODE", "true")

	t.Setenv("ECHOPBX_SOFTPHONE_WSS_URL", "wss://console.example.test/v1/softphone/ws")
	t.Setenv("ECHOPBX_SOFTPHONE_TURN_SERVERS_JSON", "[]")
	if _, err := Load(""); err == nil {
		t.Fatal("softphone config without TURN relay should be rejected")
	}
}

func TestProductionSoftphoneUsesShortLivedTURNRESTCredentials(t *testing.T) {
	for key, value := range map[string]string{
		"ECHOPBX_ENV_FILE":                     "",
		"ECHOPBX_DEV_MODE":                     "false",
		"ECHOPBX_HTTP_BIND":                    "0.0.0.0",
		"ASTERISK_SIP_WS_UPSTREAM_URL":         "wss://asterisk.internal:8089/ws",
		"ECHOPBX_SOFTPHONE_WSS_URL":            "wss://console.example.test/v1/softphone/ws",
		"ECHOPBX_SOFTPHONE_SIP_DOMAIN":         "sip.example.test",
		"ECHOPBX_SOFTPHONE_TURN_SERVERS_JSON":  `[{"urls":["turns:turn.example.test:5349"]}]`,
		"ECHOPBX_SOFTPHONE_TURN_SHARED_SECRET": "0123456789abcdef0123456789abcdef",
		"ECHOPBX_SOFTPHONE_TURN_TTL_SECONDS":   "28800",
		"ECHOPBX_SOFTPHONE_CREDENTIALS_JSON":   "",
		"ECHOPBX_TRUSTED_PROXY_CIDRS":          "",
	} {
		t.Setenv(key, value)
	}
	c, err := Load("")
	if err != nil {
		t.Fatalf("valid production TURN REST configuration rejected: %v", err)
	}
	if c.Softphone.TURNCredentialTTLSeconds != 28800 || c.Softphone.TURNServers[0].Username != "" || c.Softphone.TURNServers[0].Credential != "" {
		t.Fatalf("expected URL-only ICE servers with an eight-hour TURN credential lifetime: %#v", c.Softphone)
	}
	t.Setenv("ECHOPBX_SOFTPHONE_CREDENTIALS_JSON", `{"1001":{"username":"1001","password":"a-long-static-secret"}}`)
	if _, err := Load(""); err == nil {
		t.Fatal("static SIP credentials must not be allowed outside development mode")
	}
	t.Setenv("ECHOPBX_SOFTPHONE_CREDENTIALS_JSON", "")

	t.Setenv("ECHOPBX_SOFTPHONE_TURN_SHARED_SECRET", "too-short")
	if _, err := Load(""); err == nil {
		t.Fatal("weak production TURN secret should be rejected")
	}
	t.Setenv("ECHOPBX_SOFTPHONE_TURN_SHARED_SECRET", "0123456789abcdef0123456789abcdef")
	t.Setenv("ECHOPBX_SOFTPHONE_TURN_TTL_SECONDS", "60")
	if _, err := Load(""); err == nil {
		t.Fatal("TURN credentials that expire too quickly should be rejected")
	}
	t.Setenv("ECHOPBX_SOFTPHONE_TURN_TTL_SECONDS", "28800")
	t.Setenv("ECHOPBX_SOFTPHONE_TURN_SERVERS_JSON", `[{"urls":["turns:turn.example.test:5349"],"username":"static","credential":"static-secret"}]`)
	if _, err := Load(""); err == nil {
		t.Fatal("static TURN credentials must not be mixed with shared-secret mode")
	}
	t.Setenv("ECHOPBX_SOFTPHONE_TURN_SHARED_SECRET", "")
	if _, err := Load(""); err == nil {
		t.Fatal("production must not use static TURN credentials")
	}
}

func TestTenantContextsFlagIsOffByDefaultAndParsesEnvironment(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ASTERISK_TENANT_CONTEXTS", "")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.AsteriskRealtime.TenantContexts {
		t.Fatal("tenant contexts must be off by default")
	}
	for value, want := range map[string]bool{"true": true, "TRUE": true, "1": true, "false": false, "0": false, "yes": false} {
		t.Setenv("ASTERISK_TENANT_CONTEXTS", value)
		c, err := Load("")
		if err != nil {
			t.Fatal(err)
		}
		if c.AsteriskRealtime.TenantContexts != want {
			t.Fatalf("ASTERISK_TENANT_CONTEXTS=%q: got %v, want %v", value, c.AsteriskRealtime.TenantContexts, want)
		}
	}
}

func TestTenantContextsFlagLoadsFromYAML(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ASTERISK_TENANT_CONTEXTS", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("asterisk_realtime:\n  tenant_contexts: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !c.AsteriskRealtime.TenantContexts {
		t.Fatal("tenant_contexts from YAML was not loaded")
	}
}

func TestSIPAccountSettings(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ASTERISK_SIP_TRANSPORT", "")
	t.Setenv("ASTERISK_SIP_ADDRESS", "")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.AsteriskRealtime.SIPTransport != "transport-udp" || c.AsteriskRealtime.SIPAddress != "" {
		t.Fatalf("defaults %q %q", c.AsteriskRealtime.SIPTransport, c.AsteriskRealtime.SIPAddress)
	}
	t.Setenv("ASTERISK_SIP_TRANSPORT", "transport-tls")
	t.Setenv("ASTERISK_SIP_ADDRESS", "pbx.example.test:5061")
	if c, err = Load(""); err != nil || c.AsteriskRealtime.SIPTransport != "transport-tls" || c.AsteriskRealtime.SIPAddress != "pbx.example.test:5061" {
		t.Fatalf("environment not loaded: %v", err)
	}
	t.Setenv("ASTERISK_SIP_TRANSPORT", "bad name")
	if _, err = Load(""); err == nil {
		t.Fatal("an invalid transport name was accepted")
	}
}

func TestAMIIsAllOrNothing(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	names := []string{"ASTERISK_AMI_ADDRESS", "ASTERISK_AMI_USERNAME", "ASTERISK_AMI_PASSWORD"}
	values := []string{"192.0.2.10:5038", "echopbx", "ami-secret"}
	for _, name := range names {
		t.Setenv(name, "")
	}
	if c, err := Load(""); err != nil || c.AMI.Address != "" {
		t.Fatalf("AMI must be optional: %v", err)
	}
	for set := 1; set < 7; set++ {
		for i, name := range names {
			value := ""
			if set&(1<<i) != 0 {
				value = values[i]
			}
			t.Setenv(name, value)
		}
		_, err := Load("")
		if err == nil {
			t.Fatalf("partial AMI settings %03b were accepted", set)
		}
		if strings.Contains(err.Error(), "ami-secret") {
			t.Fatalf("error leaks the secret: %v", err)
		}
	}
	for i, name := range names {
		t.Setenv(name, values[i])
	}
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.AMI.Address != values[0] || c.AMI.Username != values[1] || c.AMI.Password != values[2] {
		t.Fatal("AMI environment was not applied")
	}
	t.Setenv("ASTERISK_AMI_ADDRESS", "no-port")
	if _, err := Load(""); err == nil {
		t.Fatal("an address without a port was accepted")
	}
}

func TestSyncTokenMustBeAtLeast32Bytes(t *testing.T) {
	t.Setenv("ECHOPBX_ENV_FILE", "")
	t.Setenv("ECHOPBX_SYNC_TOKEN", strings.Repeat("a", 32))
	cfg, err := Load("")
	if err != nil || cfg.Sync.Token != strings.Repeat("a", 32) {
		t.Fatalf("32 bytes: %v", err)
	}
	t.Setenv("ECHOPBX_SYNC_TOKEN", strings.Repeat("s", 31))
	if _, err := Load(""); err == nil || strings.Contains(err.Error(), "sss") {
		t.Fatalf("31 bytes: %v", err)
	}
}
