# syntax=docker/dockerfile:1

FROM golang:alpine AS builder
WORKDIR /src
ENV GOTOOLCHAIN=auto \
    CGO_ENABLED=0

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY db ./db
COPY internal ./internal
COPY web ./web

RUN mkdir -p /out && \
    go build -trimpath -ldflags="-s -w" -o /out/web ./cmd/web && \
    go build -trimpath -ldflags="-s -w" -o /out/worker ./cmd/worker && \
    go build -trimpath -ldflags="-s -w" -o /out/migrate ./cmd/migrate && \
    go build -trimpath -ldflags="-s -w" -o /out/import-m1 ./cmd/import-m1 && \
    go build -trimpath -ldflags="-s -w" -o /out/seedbench ./cmd/seedbench

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata postgresql16-client python3 && \
    adduser -D -H -u 10001 teras
WORKDIR /app

COPY --from=builder /out/ /usr/local/bin/
COPY scripts ./scripts

USER teras
EXPOSE 8080
CMD ["/usr/local/bin/web"]
