# syntax=docker/dockerfile:1

ARG GO_IMAGE=golang:1.27.4-bookworm
ARG VERSION=0.2.0-dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown

FROM ${GO_IMAGE} AS build
ARG VERSION
ARG COMMIT
ARG BUILD_DATE

WORKDIR /src

COPY daemon/go.* ./
RUN go mod download

COPY daemon/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -buildvcs=false \
    -ldflags="-s -w -buildid= -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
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
