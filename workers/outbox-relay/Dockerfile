# syntax=docker/dockerfile:1
# Build from the monorepo root so go.work and pkg/ are in context:
#   docker build -f workers/outbox-relay/Dockerfile -t galaxify-outbox-relay:latest .

FROM golang:1.26-alpine AS builder
WORKDIR /src

COPY go.work go.work.sum ./
COPY pkg/go.mod pkg/go.sum ./pkg/
COPY workers/outbox-relay/go.mod ./workers/outbox-relay/

COPY pkg/ ./pkg/
COPY workers/outbox-relay/ ./workers/outbox-relay/

RUN cd workers/outbox-relay && CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/outbox-relay .

FROM alpine:3.21
RUN adduser -D -H -u 10001 relay
USER relay
COPY --from=builder /out/outbox-relay /usr/local/bin/outbox-relay
ENTRYPOINT ["/usr/local/bin/outbox-relay"]
