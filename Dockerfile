# syntax=docker/dockerfile:1
FROM golang:1.24-alpine AS build

ARG GOPROXY=https://proxy.golang.org,direct
ARG GOSUMDB=sum.golang.org
ARG VERSION=dev
ARG COMMIT=unknown
ENV GOPROXY=${GOPROXY} \
    GOSUMDB=${GOSUMDB}

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY cmd/ cmd/
COPY internal/ internal/

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
    -o /out/bsb-mirror ./cmd/bsb-mirror

FROM alpine:3.21

RUN addgroup -S bsb \
    && adduser -S -G bsb bsb \
    && mkdir -p /data \
    && chown bsb:bsb /data

COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/bsb-mirror /usr/local/bin/bsb-mirror

USER bsb

ENV HOST=:: \
    PORT=9867 \
    DATA_DIR=/data \
    LOG_LEVEL=info \
    SERVE_STRATEGY=local-first

EXPOSE 9867

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -q -O /dev/null "http://127.0.0.1:${PORT}/api/ready" || exit 1

ENTRYPOINT ["bsb-mirror"]
CMD ["serve"]
