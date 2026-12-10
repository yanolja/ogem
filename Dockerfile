FROM --platform=$BUILDPLATFORM node:22-alpine AS ui-builder

WORKDIR /ui
COPY web/backoffice/package.json web/backoffice/package-lock.json ./
RUN npm ci
COPY web/backoffice/ ./
ARG VITE_OGEM_BASE_URL=
ARG VITE_CONSOLE_ORIGINS=
ARG VITE_NEXTHUB_API_URL=
ARG VITE_SERVICE_NAME=ogem
ARG VITE_CONSOLE_URL=
ENV VITE_OGEM_BASE_URL=${VITE_OGEM_BASE_URL} \
    VITE_CONSOLE_ORIGINS=${VITE_CONSOLE_ORIGINS} \
    VITE_NEXTHUB_API_URL=${VITE_NEXTHUB_API_URL} \
    VITE_SERVICE_NAME=${VITE_SERVICE_NAME} \
    VITE_CONSOLE_URL=${VITE_CONSOLE_URL}
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG BUILD_VERSION=dev
ARG BUILD_COMMIT=none
# Explicitly disable CGO and strip debug info for a smaller, portable binary.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X main.version=${BUILD_VERSION} -X main.commit=${BUILD_COMMIT}" -o ogem ./cmd/

FROM alpine:3.22

RUN apk --no-cache add ca-certificates && \
    adduser -D -H -u 10001 ogem && \
    mkdir -p /app/data/files /app/data/keys /app/web/dist && \
    chown -R ogem:ogem /app/data /app/web

WORKDIR /app
COPY --from=builder /app/ogem .
COPY --from=ui-builder /ui/dist ./web/dist
COPY config.yaml .

USER 10001

ENV PORT=8080 \
    OGEM_UI_DIR=/app/web/dist
EXPOSE ${PORT}

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- http://127.0.0.1:${PORT:-8080}/healthz || exit 1

CMD ["/app/ogem"]
