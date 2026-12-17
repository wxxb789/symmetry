# syntax=docker/dockerfile:1

ARG ELIXIR_IMAGE=elixir:1.20.4-otp-29-slim
ARG RUNTIME_IMAGE=debian:trixie-slim

FROM node:24-bookworm-slim AS frontend
# The staged release assets are published by `bun scripts/stage-assets.ts`, so the stage carries
# the static bun binary while Node keeps running pnpm and vite.
COPY --from=oven/bun:1.4.5-slim /usr/local/bin/bun /usr/local/bin/bun
WORKDIR /workspace
RUN npm install --global pnpm@12.29.0
# The frozen install below reads the workspace root's registry declaration; the image needs its own
# copy of it, or that install resolves from pnpm's built-in default instead of the repository's.
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml .npmrc ./
COPY contracts/package.json ./contracts/package.json
COPY frontend/package.json ./frontend/package.json
RUN pnpm install --frozen-lockfile
COPY contracts/ ./contracts/
COPY frontend/ ./frontend/
RUN pnpm --filter @symmetry/frontend build

FROM ${ELIXIR_IMAGE} AS build

RUN apt-get update -y \
    && apt-get install --no-install-recommends -y build-essential ca-certificates git \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
ENV MIX_ENV=prod

RUN mix local.hex --force && mix local.rebar --force

COPY control/mix.exs control/mix.lock ./
RUN mix deps.get --only $MIX_ENV

COPY control/config/ config/
RUN mix deps.compile

COPY control/ ./
COPY contracts/ /app/contracts/
ENV SYMMETRY_CONTRACTS_DIR=/app/contracts
COPY --from=frontend /workspace/control/priv/static/portal/ ./priv/static/portal/
RUN mix compile \
    && mix release

FROM ${RUNTIME_IMAGE} AS runtime

RUN apt-get update -y \
    && apt-get install --no-install-recommends -y ca-certificates curl libncurses6 libstdc++6 openssl \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 65532 symmetry \
    && useradd --uid 65532 --gid 65532 --create-home --home-dir /home/symmetry \
       --shell /usr/sbin/nologin symmetry

WORKDIR /app
ENV HOME=/home/symmetry \
    LANG=C.UTF-8 \
    MIX_ENV=prod \
    PHX_SERVER=true \
    RELEASE_TMP=/tmp \
    ERL_CRASH_DUMP=/tmp/erl_crash.dump \
    SYMMETRY_CONTRACTS_DIR=/app/contracts

COPY --from=build --chown=root:root /app/_build/prod/rel/symmetry_control /app
COPY --from=build --chown=root:root /app/contracts /app/contracts

# The release and contracts are immutable to the runtime user; only $HOME (ERTS cookie
# and console) and RELEASE_TMP=/tmp stay writable.
RUN chmod -R a-w /app

USER 65532:65532
EXPOSE 4000
HEALTHCHECK --interval=10s --timeout=3s --start-period=30s --retries=6 \
    CMD ["sh", "-c", "curl -fsS -o /dev/null http://127.0.0.1:${PORT:-4000}/healthz"]
ENTRYPOINT ["/app/bin/symmetry_control"]
CMD ["start"]
