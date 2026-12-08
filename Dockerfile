FROM --platform=$BUILDPLATFORM golang:1.24.13-alpine AS build

ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/echopbx-gateway ./cmd/echopbx-gateway

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/echopbx-gateway /echopbx-gateway

ENV ECHOPBX_HTTP_BIND=0.0.0.0
EXPOSE 8080

ENTRYPOINT ["/echopbx-gateway"]
