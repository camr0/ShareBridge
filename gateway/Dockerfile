# Build stage
FROM golang:1.27-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o gateway ./cmd/gateway

# Final stage
FROM alpine:3.25

RUN apk --no-cache add ca-certificates su-exec && \
    addgroup -g 10001 -S sharebridge && \
    adduser -u 10001 -S -G sharebridge -h /home/sharebridge -s /sbin/nologin sharebridge && \
    mkdir -p /home/sharebridge/.sharebridge && \
    chown -R sharebridge:sharebridge /home/sharebridge && \
    chmod 0711 /root

WORKDIR /app

COPY --from=builder /app/gateway .
COPY --chmod=0755 docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh

# Amortize GC/madvise overhead from pion's ~14 MB/MB short-lived buffer churn while bounding RSS.
ENV GOGC=400 GOMEMLIMIT=256MiB HOME=/home/sharebridge

EXPOSE 7878

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD if [ "$(id -u)" -eq 0 ] && su-exec sharebridge true 2>/dev/null; then exec su-exec sharebridge env HOME="${HOME:-/home/sharebridge}" /app/gateway healthcheck; else exec /app/gateway healthcheck; fi

ENTRYPOINT ["docker-entrypoint.sh"]
CMD ["./gateway", "daemon"]
