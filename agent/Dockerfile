# Build stage
FROM golang:1.27-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o agent ./cmd/agent

# Final stage
FROM alpine:latest

RUN apk --no-cache add ca-certificates

WORKDIR /app

COPY --from=builder /app/agent .

# Amortize GC/madvise overhead from pion's ~14 MB/MB short-lived buffer churn while bounding RSS.
ENV GOGC=400 GOMEMLIMIT=256MiB

EXPOSE 7878

CMD ["./agent", "daemon"]
