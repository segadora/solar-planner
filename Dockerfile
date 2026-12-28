# syntax=docker/dockerfile:1

# ---- web: React/Recharts chart bundle --------------------------------------
FROM node:26-alpine AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# ---- build: the web server and the job commands -----------------------------
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
# The version shown in the app: the commit in CI builds. A release sets
# APP_VERSION on top of the commit's image instead of building again.
ARG VERSION=dev
# Pure Go (pgx, and modernc SQLite for migrate-sqlite), so a static build
# works on Alpine.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/ . ./cmd/... && mkdir /bridge /zaptec /foxess /skoda && mv /out/mercedes-bridge /bridge/ && mv /out/zaptec-bridge /zaptec/ && mv /out/foxess-bridge /foxess/ && mv /out/skoda-bridge /skoda/

# ---- the Mercedes bridge: its own image (--target mercedes-bridge) -------------
FROM alpine:3.25 AS mercedes-bridge
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata
COPY --from=build /bridge/ /usr/local/bin/
RUN adduser -D -H -u 1000 app && mkdir /data && chown app /data
USER app
VOLUME /data
ENV TZ=Europe/Copenhagen
CMD ["mercedes-bridge", "run"]

# ---- the Zaptec bridge: its own image (--target zaptec-bridge) -----------------
FROM alpine:3.25 AS zaptec-bridge
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata
COPY --from=build /zaptec/ /usr/local/bin/
RUN adduser -D -H -u 1000 app
USER app
ENV TZ=Europe/Copenhagen
CMD ["zaptec-bridge"]

# ---- the Fox ESS bridge: its own image (--target foxess-bridge) -----------------
FROM alpine:3.25 AS foxess-bridge
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata
COPY --from=build /foxess/ /usr/local/bin/
RUN adduser -D -H -u 1000 app
USER app
ENV TZ=Europe/Copenhagen
EXPOSE 8887
CMD ["foxess-bridge"]

# ---- the Skoda bridge: its own image (--target skoda-bridge) -------------------
FROM alpine:3.25 AS skoda-bridge
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata
COPY --from=build /skoda/ /usr/local/bin/
RUN adduser -D -H -u 1000 app
USER app
ENV TZ=Europe/Copenhagen
CMD ["skoda-bridge"]

# ---- runtime -------------------------------------------------------------------
FROM alpine:3.25
# The base tag can lag behind security fixes in the Alpine repos (CVE scans
# flag the stale libcrypto3/libssl3/zlib otherwise), so upgrade on every build.
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata

COPY --from=build /out/ /usr/local/bin/

RUN adduser -D -H -u 1000 app
USER app
WORKDIR /tmp
# The database is PostgreSQL: DATABASE_URL, or POSTGRES_HOST/_PORT/_DB/_USER/
# _PASSWORD/_SSLMODE (see internal/db).
ENV LISTEN_ADDR=:8080 \
    DISPLAY_TZ=Europe/Copenhagen \
    TZ=Europe/Copenhagen
EXPOSE 8080

# Default: the web server. The recorder service runs `recorder`.
CMD ["solar-planner"]
