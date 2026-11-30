# syntax=docker/dockerfile:1

ARG ELIXIR_IMAGE=elixir:1.20.4-otp-29-slim
ARG RUNTIME_IMAGE=debian:trixie-slim

FROM node:24-bookworm-slim AS frontend
WORKDIR /workspace
RUN npm install --global pnpm@12.17.0
# The frozen install below reads the workspace root's registry declaration; the image needs its own
# copy of it, or that install resolves from pnpm's built-in default instead of the repository's.
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml .npmrc ./
COPY contracts/package.json ./contracts/package.json
COPY frontend/package.json ./frontend/package.json
COPY browser/package.json ./browser/package.json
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
COPY --from=frontend /workspace/control/priv/static/portal/ ./priv/static/portal/
RUN mix compile \
    && mix release

FROM ${RUNTIME_IMAGE} AS runtime

RUN apt-get update -y \
    && apt-get install --no-install-recommends -y ca-certificates curl gh git gnupg libncurses6 libstdc++6 openssl \
    && mkdir -p /etc/apt/keyrings \
    && curl -sLS https://packages.microsoft.com/keys/microsoft.asc \
      | gpg --dearmor -o /etc/apt/keyrings/microsoft.gpg \
    && chmod go+r /etc/apt/keyrings/microsoft.gpg \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/microsoft.gpg] https://packages.microsoft.com/repos/azure-cli/ bookworm main" \
      > /etc/apt/sources.list.d/azure-cli.list \
    && apt-get update -y \
    && apt-get install --no-install-recommends -y azure-cli \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
ENV HOME=/app \
    GIT_CONFIG_GLOBAL=/app/.config/gh/gitconfig \
    LANG=C.UTF-8 \
    MIX_ENV=prod \
    PHX_SERVER=true \
    SYMMETRY_CONTRACTS_DIR=/app/contracts

COPY --from=build --chown=nobody:root /app/_build/prod/rel/symmetry_control /app
COPY --from=build --chown=nobody:root /app/contracts /app/contracts

RUN mkdir -p /app/.config/gh /app/.azure \
    && chmod -R a-w /app/contracts \
    && chown -R nobody:root /app/.config /app/.azure

USER nobody
EXPOSE 4000
ENTRYPOINT ["/app/bin/symmetry_control"]
CMD ["start"]
