# syntax=docker/dockerfile:1
FROM golang:1.23-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/holt ./cmd/holt

FROM alpine:3.21

RUN adduser -D -u 10001 holt && mkdir -p /data && chown holt:holt /data
COPY --from=builder /out/holt /usr/local/bin/holt

USER holt
VOLUME ["/data"]
EXPOSE 8790

ENV MEMORY_SERVICE_HOST=0.0.0.0 \
    MEMORY_SERVICE_PORT=8790 \
    MEMORY_SERVICE_DB=/data/memory.db \
    HOLT_TENANTS_DIR=/data/tenants

ENTRYPOINT ["/usr/local/bin/holt"]
CMD ["serve"]
