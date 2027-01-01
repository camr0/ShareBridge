# Build stage
FROM golang:1.27-alpine AS builder

# Install build dependencies for SQLite (CGO)
RUN apk add --no-cache gcc musl-dev

WORKDIR /app

# Copy go mod files
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

# Build the server (CGO required for SQLite)
RUN CGO_ENABLED=1 GOOS=linux go build -o server ./cmd/server

# Final stage
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e

RUN apk --no-cache add ca-certificates sqlite su-exec && \
    addgroup -g 10001 -S sharebridge && \
    adduser -u 10001 -S -G sharebridge -s /sbin/nologin sharebridge && \
    mkdir /data && chown sharebridge:sharebridge /data

WORKDIR /app

COPY --from=builder /app/server .
COPY --from=builder /app/web ./web

COPY --chmod=0755 docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh

ENV DATA_DIR=/data/pb_data
EXPOSE 8080

ENTRYPOINT ["docker-entrypoint.sh"]
CMD ["./server", "serve"]
