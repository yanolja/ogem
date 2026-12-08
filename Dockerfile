FROM golang:1.26-alpine AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Explicitly disables CGO and builds for better portability.
RUN CGO_ENABLED=0 go build -o ogem cmd/main.go

# Same version used in the Golang image.
FROM alpine:3.21

RUN apk --no-cache add ca-certificates && \
    adduser -D -H -u 10001 ogem && \
    mkdir -p /app/data/files && \
    chown -R ogem:ogem /app/data/files

WORKDIR /app
COPY --from=builder /app/ogem .
COPY config.yaml .

USER ogem

ENV PORT=8080
EXPOSE ${PORT}

CMD ["/app/ogem"]