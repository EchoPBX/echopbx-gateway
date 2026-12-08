module github.com/EchoPBX/echopbx-gateway

go 1.24.6

require (
	github.com/EchoPBX/echopbx-sdk v1.0.0
	github.com/go-chi/chi/v5 v5.0.12
	github.com/go-chi/cors v1.2.1
	github.com/golang-jwt/jwt/v5 v5.2.2
	github.com/gorilla/websocket v1.5.1
	github.com/lib/pq v1.12.3
	go.uber.org/zap v1.27.0
	gopkg.in/yaml.v3 v3.0.1
)

require golang.org/x/sys v0.13.0 // indirect

require (
	go.uber.org/multierr v1.10.0 // indirect
	golang.org/x/crypto v0.14.0
	golang.org/x/net v0.17.0 // indirect
	golang.org/x/term v0.13.0
)
