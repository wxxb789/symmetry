# syntax=docker/dockerfile:1

ARG GO_IMAGE=golang:1.27.4-bookworm

FROM ${GO_IMAGE} AS build

WORKDIR /src

COPY daemon/go.* ./
RUN go mod download

COPY daemon/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags='-s -w -buildid=' \
    -o /out/symmetryd ./cmd/symmetryd

FROM alpine:3.23

RUN apk add --no-cache ca-certificates tini \
    && adduser -D -u 65532 symmetry \
    && mkdir -p /var/lib/symmetry \
    && chown 65532:65532 /var/lib/symmetry

COPY --from=build /out/symmetryd /usr/local/bin/symmetryd

USER 65532:65532
ENV XDG_STATE_HOME=/var/lib/symmetry

ENTRYPOINT ["/sbin/tini", "--", "symmetryd"]
CMD ["status"]
