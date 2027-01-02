package config

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Database struct {
		Host     string `yaml:"host"`
		Port     int    `yaml:"port"`
		Name     string `yaml:"name"`
		User     string `yaml:"user"`
		Password string `yaml:"password"`
		SSLMode  string `yaml:"sslmode"`
	} `yaml:"database"`
	AsteriskRealtimeDatabase struct {
		Host     string `yaml:"host"`
		Port     int    `yaml:"port"`
		Name     string `yaml:"name"`
		User     string `yaml:"user"`
		Password string `yaml:"password"`
		SSLMode  string `yaml:"sslmode"`
	} `yaml:"asterisk_realtime_database"`
	AsteriskRealtime struct {
		PJSIPTransport string `yaml:"pjsip_transport"`
		PJSIPContext   string `yaml:"pjsip_context"`
		// SIPTransport is the PJSIP transport of external SIP accounts and
		// SIPAddress the server their owners are told to use.
		SIPTransport string `yaml:"sip_transport"`
		SIPAddress   string `yaml:"sip_address"`
		// TenantContexts lets extensions of tenants 2+ register and call in their
		// own Asterisk contexts. Off by default: only tenant 1 is written to Asterisk.
		TenantContexts bool `yaml:"tenant_contexts"`
	} `yaml:"asterisk_realtime"`
	Asterisk struct {
		SIPWebSocketURL string `yaml:"sip_websocket_url"`
	} `yaml:"asterisk"`
	HTTP struct {
		Bind              string   `yaml:"bind"`
		Port              int      `yaml:"port"`
		DevMode           bool     `yaml:"dev_mode"`
		AllowedOrigins    []string `yaml:"allowed_origins"`
		TrustedProxyCIDRs []string `yaml:"trusted_proxy_cidrs"`
		TLS               struct {
			Enabled bool   `yaml:"enabled"`
			Cert    string `yaml:"cert"`
			Key     string `yaml:"key"`
		} `yaml:"tls"`
	} `yaml:"http"`
	Auth struct {
		JWTPublicKeys []string `yaml:"jwt_public_keys"` // rutas a PEM
		Issuer        string   `yaml:"issuer"`
		Audience      string   `yaml:"audience"`
		OIDCIssuer    string   `yaml:"oidc_issuer"`
		OIDCClientID  string   `yaml:"oidc_client_id"`
		OIDCSecret    string   `yaml:"oidc_client_secret"`
		OIDCRedirect  string   `yaml:"oidc_redirect_url"`
		OIDCConsole   string   `yaml:"oidc_console_url"`
	} `yaml:"auth"`
	Logging struct {
		Level string `yaml:"level"`
		JSON  bool   `yaml:"json"`
	} `yaml:"logging"`
	ARI struct {
		URL      string `yaml:"url"` // HTTP(S) base URL, e.g. http://192.168.1.33:8088
		App      string `yaml:"app"`
		Username string `yaml:"username"`
		Password string `yaml:"password"`
		Fake     bool   `yaml:"fake_ari"`
	} `yaml:"ari"`
	// AMI is only used to pull a queued caller back out of a flow block. All
	// three or none.
	AMI struct {
		Address  string `yaml:"address"` // host:port
		Username string `yaml:"username"`
		Password string `yaml:"password"`
	} `yaml:"ami"`
	Softphone struct {
		WebSocketURL             string                   `yaml:"websocket_url"`
		SIPDomain                string                   `yaml:"sip_domain"`
		TURNServers              []ICEServer              `yaml:"turn_servers"`
		TURNSharedSecret         string                   `yaml:"turn_shared_secret"`
		TURNCredentialTTLSeconds int                      `yaml:"turn_credential_ttl_seconds"`
		Credentials              map[string]SIPCredential `yaml:"credentials"`
	} `yaml:"softphone"`
	// Sync is for the program that copies the sounds to the Asterisk machine.
	// Without a token the gateway does not serve it.
	Sync struct {
		Token string `yaml:"token"`
	} `yaml:"sync"`
	SecretEncryptionKey []byte `yaml:"-"`
}

// MinSyncToken is the fewest bytes a sync token may have.
const MinSyncToken = 32

// ICEServer is the subset of RTCPeerConnection ICE server config sent to the browser.
type ICEServer struct {
	URLs       []string `json:"urls" yaml:"urls"`
	Username   string   `json:"username,omitempty" yaml:"username,omitempty"`
	Credential string   `json:"credential,omitempty" yaml:"credential,omitempty"`
}

// SIPCredential is returned only to an authenticated user assigned to its extension.
type SIPCredential struct {
	Username string `json:"username" yaml:"username"`
	Password string `json:"password" yaml:"password"`
}

func Load(path string) (*Config, error) {
	if envPath := os.Getenv("ECHOPBX_ENV_FILE"); envPath != "" {
		if err := loadEnvFile(envPath); err != nil {
			return nil, err
		}
	}
	var c Config
	c.HTTP.DevMode = true
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := yaml.Unmarshal(b, &c); err != nil {
			return nil, err
		}
	}
	if v := os.Getenv("ECHOPBX_HTTP_BIND"); v != "" {
		c.HTTP.Bind = v
	}
	if v := os.Getenv("ECHOPBX_HTTP_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid ECHOPBX_HTTP_PORT")
		}
		c.HTTP.Port = p
	}
	if v := os.Getenv("ECHOPBX_DEV_MODE"); v != "" {
		c.HTTP.DevMode = strings.EqualFold(v, "true") || v == "1"
	}
	if v := os.Getenv("ECHOPBX_OIDC_ISSUER"); v != "" {
		c.Auth.OIDCIssuer = v
	}
	if v := os.Getenv("ECHOPBX_OIDC_CLIENT_ID"); v != "" {
		c.Auth.OIDCClientID = v
	}
	if v := os.Getenv("ECHOPBX_OIDC_CLIENT_SECRET"); v != "" {
		c.Auth.OIDCSecret = v
	}
	if v := os.Getenv("ECHOPBX_OIDC_REDIRECT_URL"); v != "" {
		c.Auth.OIDCRedirect = v
	}
	if v := os.Getenv("ECHOPBX_OIDC_CONSOLE_URL"); v != "" {
		c.Auth.OIDCConsole = v
	}
	if v := os.Getenv("ASTERISK_ARI_BASE_URL"); v != "" {
		c.ARI.URL = v
	}
	if v := os.Getenv("ASTERISK_ARI_USERNAME"); v != "" {
		c.ARI.Username = v
	}
	if v := os.Getenv("ASTERISK_ARI_PASSWORD"); v != "" {
		c.ARI.Password = v
	}
	if v := os.Getenv("ASTERISK_ARI_APP"); v != "" {
		c.ARI.App = v
	}
	if v := os.Getenv("ASTERISK_AMI_ADDRESS"); v != "" {
		c.AMI.Address = v
	}
	if v := os.Getenv("ASTERISK_AMI_USERNAME"); v != "" {
		c.AMI.Username = v
	}
	if v := os.Getenv("ASTERISK_AMI_PASSWORD"); v != "" {
		c.AMI.Password = v
	}
	if v := os.Getenv("ASTERISK_SIP_WS_UPSTREAM_URL"); v != "" {
		c.Asterisk.SIPWebSocketURL = v
	}
	if v := os.Getenv("ECHOPBX_DB_HOST"); v != "" {
		c.Database.Host = v
	}
	if v := os.Getenv("ECHOPBX_DB_NAME"); v != "" {
		c.Database.Name = v
	}
	if v := os.Getenv("ECHOPBX_DB_USER"); v != "" {
		c.Database.User = v
	}
	if v := os.Getenv("ECHOPBX_DB_PASSWORD"); v != "" {
		c.Database.Password = v
	}
	if v := os.Getenv("ECHOPBX_DB_SSLMODE"); v != "" {
		c.Database.SSLMode = v
	}
	if v := os.Getenv("ASTERISK_RT_DB_HOST"); v != "" {
		c.AsteriskRealtimeDatabase.Host = v
	}
	if v := os.Getenv("ASTERISK_RT_DB_NAME"); v != "" {
		c.AsteriskRealtimeDatabase.Name = v
	}
	if v := os.Getenv("ASTERISK_RT_DB_USER"); v != "" {
		c.AsteriskRealtimeDatabase.User = v
	}
	if v := os.Getenv("ASTERISK_RT_DB_PASSWORD"); v != "" {
		c.AsteriskRealtimeDatabase.Password = v
	}
	if v := os.Getenv("ASTERISK_RT_DB_SSLMODE"); v != "" {
		c.AsteriskRealtimeDatabase.SSLMode = v
	}
	if v := os.Getenv("ASTERISK_RT_PJSIP_TRANSPORT"); v != "" {
		c.AsteriskRealtime.PJSIPTransport = v
	}
	if v := os.Getenv("ASTERISK_RT_PJSIP_CONTEXT"); v != "" {
		c.AsteriskRealtime.PJSIPContext = v
	}
	if v := os.Getenv("ASTERISK_SIP_TRANSPORT"); v != "" {
		c.AsteriskRealtime.SIPTransport = v
	}
	if v := os.Getenv("ASTERISK_SIP_ADDRESS"); v != "" {
		c.AsteriskRealtime.SIPAddress = v
	}
	if v := os.Getenv("ASTERISK_TENANT_CONTEXTS"); v != "" {
		c.AsteriskRealtime.TenantContexts = strings.EqualFold(v, "true") || v == "1"
	}
	if v := os.Getenv("ECHOPBX_DB_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid ECHOPBX_DB_PORT")
		}
		c.Database.Port = p
	}
	if v := os.Getenv("ASTERISK_RT_DB_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid ASTERISK_RT_DB_PORT")
		}
		c.AsteriskRealtimeDatabase.Port = p
	}
	if v := os.Getenv("ASTERISK_ARI_FAKE"); v != "" {
		c.ARI.Fake = strings.EqualFold(v, "true") || v == "1"
	}
	if v := os.Getenv("ECHOPBX_ALLOWED_ORIGINS"); v != "" {
		for _, origin := range strings.Split(v, ",") {
			origin = strings.TrimSpace(origin)
			if origin != "" {
				c.HTTP.AllowedOrigins = append(c.HTTP.AllowedOrigins, origin)
			}
		}
	}
	if v := os.Getenv("ECHOPBX_TRUSTED_PROXY_CIDRS"); v != "" {
		for _, cidr := range strings.Split(v, ",") {
			cidr = strings.TrimSpace(cidr)
			if cidr != "" {
				c.HTTP.TrustedProxyCIDRs = append(c.HTTP.TrustedProxyCIDRs, cidr)
			}
		}
	}
	if v := os.Getenv("ECHOPBX_SOFTPHONE_WSS_URL"); v != "" {
		c.Softphone.WebSocketURL = v
	}
	if v := os.Getenv("ECHOPBX_SOFTPHONE_SIP_DOMAIN"); v != "" {
		c.Softphone.SIPDomain = v
	}
	if v := os.Getenv("ECHOPBX_SOFTPHONE_TURN_SHARED_SECRET"); v != "" {
		c.Softphone.TURNSharedSecret = v
	}
	if v := os.Getenv("ECHOPBX_SOFTPHONE_TURN_TTL_SECONDS"); v != "" {
		seconds, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("invalid ECHOPBX_SOFTPHONE_TURN_TTL_SECONDS")
		}
		c.Softphone.TURNCredentialTTLSeconds = seconds
	}
	if v := os.Getenv("ECHOPBX_SOFTPHONE_TURN_SERVERS_JSON"); v != "" {
		if err := json.Unmarshal([]byte(v), &c.Softphone.TURNServers); err != nil {
			return nil, fmt.Errorf("invalid ECHOPBX_SOFTPHONE_TURN_SERVERS_JSON")
		}
	}
	if v := os.Getenv("ECHOPBX_SOFTPHONE_CREDENTIALS_JSON"); v != "" {
		if err := json.Unmarshal([]byte(v), &c.Softphone.Credentials); err != nil {
			return nil, fmt.Errorf("invalid ECHOPBX_SOFTPHONE_CREDENTIALS_JSON")
		}
	}
	if v := os.Getenv("ECHOPBX_ENCRYPTION_KEY"); v != "" {
		key, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("ECHOPBX_ENCRYPTION_KEY must be a base64-encoded 32-byte key")
		}
		c.SecretEncryptionKey = key
	}
	if v := os.Getenv("ECHOPBX_SYNC_TOKEN"); v != "" {
		c.Sync.Token = v
	}
	if c.Sync.Token != "" && len(c.Sync.Token) < MinSyncToken {
		return nil, fmt.Errorf("ECHOPBX_SYNC_TOKEN must be at least %d bytes", MinSyncToken)
	}
	if c.HTTP.Bind == "" {
		c.HTTP.Bind = "127.0.0.1"
	}
	if c.HTTP.Port == 0 {
		c.HTTP.Port = 8080
	}
	if c.Database.Port == 0 {
		c.Database.Port = 5432
	}
	if c.AsteriskRealtimeDatabase.Port == 0 {
		c.AsteriskRealtimeDatabase.Port = 5432
	}
	if c.Database.SSLMode == "" {
		c.Database.SSLMode = "verify-full"
	}
	if c.AsteriskRealtimeDatabase.SSLMode == "" {
		c.AsteriskRealtimeDatabase.SSLMode = "verify-full"
	}
	if c.AsteriskRealtime.PJSIPTransport == "" {
		// Browser SIP-over-WSS terminates at the EchoPBX gateway. The gateway
		// proxies SIP over the private Asterisk /ws endpoint in development.
		c.AsteriskRealtime.PJSIPTransport = "transport-ws"
	}
	if c.AsteriskRealtime.SIPTransport == "" {
		c.AsteriskRealtime.SIPTransport = "transport-udp"
	}
	if c.AsteriskRealtime.PJSIPContext == "" {
		c.AsteriskRealtime.PJSIPContext = "echopbx-internal"
	}
	if c.Logging.Level == "" {
		c.Logging.Level = "info"
	}
	if c.ARI.App == "" {
		c.ARI.App = "echopbx-dev"
	}
	if len(c.HTTP.AllowedOrigins) == 0 && c.HTTP.DevMode {
		c.HTTP.AllowedOrigins = []string{"http://localhost:5173", "http://127.0.0.1:5173"}
	}
	oidcValues := []string{c.Auth.OIDCIssuer, c.Auth.OIDCClientID, c.Auth.OIDCSecret, c.Auth.OIDCRedirect, c.Auth.OIDCConsole}
	oidcSet := 0
	for _, value := range oidcValues {
		if value != "" {
			oidcSet++
		}
	}
	if oidcSet != 0 && oidcSet != len(oidcValues) {
		return nil, fmt.Errorf("Keycloak OIDC issuer, client ID, secret, callback URL, and console URL must all be configured")
	}
	if oidcSet == len(oidcValues) {
		issuer, issuerErr := url.Parse(c.Auth.OIDCIssuer)
		callback, callbackErr := url.Parse(c.Auth.OIDCRedirect)
		console, consoleErr := url.Parse(c.Auth.OIDCConsole)
		if issuerErr != nil || issuer == nil || issuer.Scheme != "https" || issuer.Host == "" || issuer.User != nil || issuer.RawQuery != "" || issuer.Fragment != "" {
			return nil, fmt.Errorf("ECHOPBX_OIDC_ISSUER must be an HTTPS issuer URL")
		}
		if callbackErr != nil || callback == nil || callback.Host == "" || callback.User != nil || callback.RawQuery != "" || callback.Fragment != "" || callback.Path != "/v1/auth/callback" || (callback.Scheme != "https" && !(c.HTTP.DevMode && callback.Scheme == "http" && isLoopbackHost(callback.Hostname()))) {
			return nil, fmt.Errorf("ECHOPBX_OIDC_REDIRECT_URL must be an HTTPS callback at /v1/auth/callback (or loopback HTTP in development)")
		}
		if consoleErr != nil || console == nil || console.Host == "" || console.User != nil || console.RawQuery != "" || console.Fragment != "" || console.Path != "" && console.Path != "/" || (console.Scheme != "https" && !(c.HTTP.DevMode && console.Scheme == "http" && isLoopbackHost(console.Hostname()))) {
			return nil, fmt.Errorf("ECHOPBX_OIDC_CONSOLE_URL must be an HTTPS console origin (or loopback HTTP in development)")
		}
		consoleOrigin := console.Scheme + "://" + console.Host
		originAllowed := false
		for _, origin := range c.HTTP.AllowedOrigins {
			if origin == consoleOrigin {
				originAllowed = true
				break
			}
		}
		if !originAllowed {
			return nil, fmt.Errorf("OIDC console URL origin must also be listed in ECHOPBX_ALLOWED_ORIGINS")
		}
		if len(c.Auth.OIDCClientID) > 200 || len(c.Auth.OIDCSecret) < 16 {
			return nil, fmt.Errorf("OIDC client ID or secret is invalid")
		}
	}
	for _, cidr := range c.HTTP.TrustedProxyCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return nil, fmt.Errorf("invalid trusted proxy CIDR %q", cidr)
		}
	}
	if c.HTTP.DevMode {
		ip := net.ParseIP(c.HTTP.Bind)
		if ip == nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("development mode requires a loopback HTTP bind address")
		}
	}
	if c.ARI.URL != "" {
		u, err := url.Parse(c.ARI.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
			return nil, fmt.Errorf("invalid ARI base URL")
		}
		if c.ARI.Username == "" || c.ARI.Password == "" {
			return nil, fmt.Errorf("ARI username and password are required when ARI URL is configured")
		}
	}
	if ami := c.AMI; ami.Address != "" || ami.Username != "" || ami.Password != "" {
		if ami.Address == "" || ami.Username == "" || ami.Password == "" {
			return nil, fmt.Errorf("AMI address, username, and password must all be configured")
		}
		if _, port, err := net.SplitHostPort(ami.Address); err != nil || port == "" {
			return nil, fmt.Errorf("ASTERISK_AMI_ADDRESS must be host:port")
		}
	}
	dbConfigured := c.Database.Host != "" || c.Database.Name != "" || c.Database.User != "" || c.Database.Password != ""
	if dbConfigured && (c.Database.Host == "" || c.Database.Name == "" || c.Database.User == "" || c.Database.Password == "") {
		return nil, fmt.Errorf("PostgreSQL host, database name, user, and password must all be configured")
	}
	rtDB := c.AsteriskRealtimeDatabase
	rtDBConfigured := rtDB.Host != "" || rtDB.Name != "" || rtDB.User != "" || rtDB.Password != ""
	if rtDBConfigured && (rtDB.Host == "" || rtDB.Name == "" || rtDB.User == "" || rtDB.Password == "") {
		return nil, fmt.Errorf("Asterisk Realtime PostgreSQL host, database name, user, and password must all be configured")
	}
	if c.Database.SSLMode != "disable" && c.Database.SSLMode != "require" && c.Database.SSLMode != "verify-ca" && c.Database.SSLMode != "verify-full" {
		return nil, fmt.Errorf("invalid ECHOPBX_DB_SSLMODE")
	}
	if rtDB.SSLMode != "disable" && rtDB.SSLMode != "require" && rtDB.SSLMode != "verify-ca" && rtDB.SSLMode != "verify-full" {
		return nil, fmt.Errorf("invalid ASTERISK_RT_DB_SSLMODE")
	}
	if !validPJSIPName(c.AsteriskRealtime.PJSIPTransport) || !validPJSIPName(c.AsteriskRealtime.SIPTransport) || !validPJSIPName(c.AsteriskRealtime.PJSIPContext) || !strings.HasPrefix(c.AsteriskRealtime.PJSIPContext, "echopbx-") {
		return nil, fmt.Errorf("Asterisk Realtime PJSIP transport must be a valid object name and context must start with echopbx-")
	}
	if rtDBConfigured && c.Database.Host != "" && rtDB.Host == c.Database.Host && rtDB.Port == c.Database.Port && rtDB.Name == c.Database.Name {
		return nil, fmt.Errorf("EchoPBX and Asterisk Realtime must use separate databases")
	}
	if c.Softphone.WebSocketURL != "" || c.Softphone.SIPDomain != "" || len(c.Softphone.TURNServers) > 0 || c.Softphone.TURNSharedSecret != "" || c.Softphone.TURNCredentialTTLSeconds != 0 || len(c.Softphone.Credentials) > 0 || c.Asterisk.SIPWebSocketURL != "" {
		if c.Softphone.TURNCredentialTTLSeconds == 0 {
			c.Softphone.TURNCredentialTTLSeconds = 8 * 60 * 60
		}
		if c.Softphone.TURNCredentialTTLSeconds < 300 || c.Softphone.TURNCredentialTTLSeconds > 24*60*60 {
			return nil, fmt.Errorf("softphone TURN credential TTL must be between 300 and 86400 seconds")
		}
		wss, err := url.Parse(c.Softphone.WebSocketURL)
		validSecureURL := err == nil && wss.Scheme == "wss"
		validLocalDevURL := err == nil && c.HTTP.DevMode && wss.Scheme == "ws" && isLoopbackHost(wss.Hostname())
		if err != nil || (!validSecureURL && !validLocalDevURL) || wss.Host == "" || wss.User != nil || wss.Path != "/v1/softphone/ws" || wss.RawQuery != "" || wss.Fragment != "" {
			return nil, fmt.Errorf("softphone websocket URL must be a WSS EchoPBX endpoint at /v1/softphone/ws (or loopback WS in development)")
		}
		upstream, err := url.Parse(c.Asterisk.SIPWebSocketURL)
		if err != nil || (upstream.Scheme != "ws" && upstream.Scheme != "wss") || upstream.Host == "" || upstream.User != nil || upstream.Path != "/ws" || upstream.RawQuery != "" || upstream.Fragment != "" {
			return nil, fmt.Errorf("Asterisk SIP WebSocket upstream must use ws:// or wss:// at /ws")
		}
		if c.Softphone.SIPDomain == "" {
			return nil, fmt.Errorf("softphone SIP domain is required")
		}
		if len(c.Softphone.TURNServers) == 0 {
			return nil, fmt.Errorf("at least one TURN server is required for browser media relay")
		}
		for _, server := range c.Softphone.TURNServers {
			if len(server.URLs) == 0 {
				return nil, fmt.Errorf("each softphone ICE server must include at least one URL")
			}
			for _, iceURL := range server.URLs {
				if !strings.HasPrefix(iceURL, "turn:") && !strings.HasPrefix(iceURL, "turns:") {
					return nil, fmt.Errorf("softphone ICE server URLs must use turn: or turns:")
				}
			}
		}
		if c.Softphone.TURNSharedSecret != "" {
			if len(c.Softphone.TURNSharedSecret) < 32 {
				return nil, fmt.Errorf("softphone TURN shared secret must be at least 32 bytes")
			}
			for _, server := range c.Softphone.TURNServers {
				if server.Username != "" || server.Credential != "" {
					return nil, fmt.Errorf("configure either static TURN credentials or a TURN shared secret, not both")
				}
			}
		} else {
			if !c.HTTP.DevMode {
				return nil, fmt.Errorf("softphone TURN shared secret is required outside development mode")
			}
			for _, server := range c.Softphone.TURNServers {
				if strings.TrimSpace(server.Username) == "" || server.Credential == "" {
					return nil, fmt.Errorf("static TURN username and credential are required in development mode without a shared secret")
				}
			}
		}
		for _, credential := range c.Softphone.Credentials {
			if !c.HTTP.DevMode {
				return nil, fmt.Errorf("static softphone SIP credentials are only allowed in development mode")
			}
			if strings.TrimSpace(credential.Username) == "" || len(credential.Password) < 12 {
				return nil, fmt.Errorf("each softphone credential requires a username and password of at least 12 bytes")
			}
		}
	}
	return &c, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validPJSIPName(value string) bool {
	if value == "" || len(value) > 80 {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}
