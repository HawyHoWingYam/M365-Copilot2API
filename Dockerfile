# Stage 1: Build the React SPA embedded into internal/web/web/webapp
FROM node:22-alpine AS web-build
WORKDIR /src/webapp
COPY webapp/package.json webapp/package-lock.json ./
RUN npm ci
COPY webapp/ ./
RUN npm run build

# Stage 2: Build the static Go server binary (arch-agnostic: supports amd64 & arm64)
FROM golang:1.23-alpine AS go-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web-build /src/internal/web/web/webapp ./internal/web/web/webapp
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags="-s -w -X m365-copilot2api/internal/web.Version=${VERSION} -X m365-copilot2api/internal/web.Commit=${COMMIT} -X m365-copilot2api/internal/web.BuildTime=${BUILD_TIME}" \
    -o /out/m365-copilot2api ./cmd/server

# Stage 3: Minimal non-root runtime image with TLS CA roots and timezone data
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -g 1000 -S m365 \
    && adduser -u 1000 -S -G m365 -h /home/m365 m365 \
    && mkdir -p /data /app \
    && chown -R 1000:1000 /app /data /home/m365
WORKDIR /app
COPY --from=go-build --chown=1000:1000 /out/m365-copilot2api /app/m365-copilot2api
USER 1000:1000
EXPOSE 4141
ENV TZ=Asia/Taipei \
    M365_LISTEN=0.0.0.0:4141 \
    M365_DATA_DIR=/data \
    M365_CONFIG=/data/accounts.json \
    M365_TOKEN_CACHE=/data/accounts.json \
    M365_SESSION_CACHE=/data/sessions.json \
    M365_LEGACY_SESSION_CACHE=/data/legacy-sessions.json \
    M365_USER_SESSION_CACHE=/data/user-sessions.json \
    M365_CONVERSATION_CACHE=/data/conversations.json \
    M365_API_KEYS=/data/api-keys.json \
    M365_STATS_FILE=/data/stats.json \
    M365_ADMIN_PASSWORD_FILE=/data/admin-password.json \
    M365_AUTO_MASTER_KEY=1 \
    M365_FORCE_IPV4=
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- http://127.0.0.1:4141/healthz >/dev/null 2>&1 || exit 1
ENTRYPOINT ["/app/m365-copilot2api"]
