# Multi-stage Dockerfile for ShelfBox (ultra-lean static Go binary + embedded UI)
FROM docker.io/library/golang:1.26-alpine AS builder
ARG TARGETARCH=amd64

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /build/shelfbox ./cmd/shelfbox \
    && mkdir -p /build/data/covers /build/data/shared/covers /build/data/scans /build/tmp \
    && chmod 1777 /build/tmp

FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=builder /build/shelfbox /app/shelfbox
COPY --from=builder --chown=65532:65532 /build/data /data
COPY --from=builder --chown=65532:65532 /build/tmp /tmp

WORKDIR /app
USER 65532:65532

ENV PORT=8080
ENV HOST=0.0.0.0
ENV DATA_DIR=/data
EXPOSE 8080
VOLUME ["/data"]

ENTRYPOINT ["/app/shelfbox"]
