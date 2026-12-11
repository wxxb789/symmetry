# syntax=docker/dockerfile:1
#
# E2E-only layer over the production symmetryd image. The daemon needs `git` to resolve the
# physical worktree and capture diffs, and it supervises the deterministic fake agent, which
# runs as strict TypeScript under Bun. docker/daemon.Dockerfile itself stays untouched.
ARG DAEMON_IMAGE=symmetryd:ci
ARG BUN_IMAGE=oven/bun:1.4.5-alpine

FROM ${BUN_IMAGE} AS bun

FROM ${DAEMON_IMAGE}

USER 0:0

RUN apk add --no-cache git libstdc++ \
    && mkdir -p /opt/e2e /srv/e2e \
    && chown 65532:65532 /srv/e2e

COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
COPY fake-agent.ts config.ts /opt/e2e/
RUN chmod 0755 /usr/local/bin/bun \
    && chmod 0644 /opt/e2e/fake-agent.ts /opt/e2e/config.ts

USER 65532:65532
