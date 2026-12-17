# syntax=docker/dockerfile:1

ARG ELIXIR_IMAGE=elixir:1.20.4-otp-29-slim
ARG GO_IMAGE=golang:1.27.4-bookworm
ARG RUNTIME_IMAGE=debian:trixie-slim
ARG PG_MAJOR=18
ARG PGDG_SUITE=trixie-pgdg
ARG PGDG_KEY_FILE=ACCC4CF8.asc
ARG PGDG_RING_SHA256=0144068502a1eddd2a0280ede10ef607d1ec592ce819940991203941564e8e76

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

FROM ${ELIXIR_IMAGE} AS control-build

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

FROM ${GO_IMAGE} AS supervisor-build
WORKDIR /src
COPY docker/solo/supervisor/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -buildvcs=false \
    -ldflags="-s -w -buildid=" \
    -o /out/symmetry-solo .

FROM ${RUNTIME_IMAGE} AS runtime
ARG PG_MAJOR
ARG PGDG_SUITE
ARG PGDG_KEY_FILE
ARG PGDG_RING_SHA256

ENV DEBIAN_FRONTEND=noninteractive

# PostgreSQL 18 comes from the PGDG repository: Debian trixie ships 17, and the solo image must run
# the exact engine generation production uses. create_main_cluster stays off so the image owns its
# own PGDATA instead of a Debian-managed cluster that cannot inherit the runtime volume.
RUN apt-get update -y \
    && apt-get install --no-install-recommends -y ca-certificates curl \
    && install -d -m 0755 /usr/share/keyrings \
    && curl --fail --silent --show-error --location \
       "https://www.postgresql.org/media/keys/${PGDG_KEY_FILE}" \
       --output /usr/share/keyrings/pgdg.asc \
    && echo "${PGDG_RING_SHA256}  /usr/share/keyrings/pgdg.asc" | sha256sum -c - \
    && echo "deb [signed-by=/usr/share/keyrings/pgdg.asc] https://apt.postgresql.org/pub/repos/apt ${PGDG_SUITE} main" \
       > /etc/apt/sources.list.d/pgdg.list \
    && apt-get update -y \
    && apt-get install --no-install-recommends -y postgresql-common \
    && sed -ri 's/^#?create_main_cluster.*/create_main_cluster = false/' /etc/postgresql-common/createcluster.conf \
    && apt-get install --no-install-recommends -y \
       libncurses6 libstdc++6 openssl procps \
       "postgresql-${PG_MAJOR}" "postgresql-client-${PG_MAJOR}" \
    && apt-get purge --auto-remove -y curl \
    && rm -rf /var/lib/apt/lists/* \
    && /usr/lib/postgresql/${PG_MAJOR}/bin/postgres --version | grep -Eq "^postgres \(PostgreSQL\) ${PG_MAJOR}\." \
    && /usr/lib/postgresql/${PG_MAJOR}/bin/initdb --version | grep -Eq "^initdb \(PostgreSQL\) ${PG_MAJOR}\." \
    && groupadd --gid 65532 symmetry \
    && useradd --uid 65532 --gid 65532 --create-home --home-dir /home/symmetry \
       --shell /usr/sbin/nologin symmetry \
    && install -d -o 65532 -g 65532 -m 0750 /var/lib/symmetry \
    && install -d -o 65532 -g 65532 -m 0700 \
       /var/lib/symmetry/pgdata \
       /var/lib/symmetry/pgdata/${PG_MAJOR} \
       /var/lib/symmetry/run

WORKDIR /app
# The solo release runs without Erlang distribution: no epmd is started, nothing listens on 4369,
# the release cookie grants no remote shell, and no reparented epmd daemon delays shutdown.
ENV HOME=/home/symmetry \
    LANG=C.UTF-8 \
    MIX_ENV=prod \
    PHX_SERVER=true \
    PGDATA=/var/lib/symmetry/pgdata/${PG_MAJOR} \
    PATH=/usr/lib/postgresql/${PG_MAJOR}/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    RELEASE_DISTRIBUTION=none \
    RELEASE_TMP=/tmp \
    ERL_CRASH_DUMP=/tmp/erl_crash.dump \
    SYMMETRY_CONTRACTS_DIR=/app/contracts

COPY --from=control-build --chown=root:root /app/_build/prod/rel/symmetry_control /app
COPY --from=control-build --chown=root:root /app/contracts /app/contracts
COPY --from=supervisor-build --chown=root:root /out/symmetry-solo /usr/local/bin/symmetry-solo

# The release, contracts and supervisor are immutable to the runtime user; only $HOME (ERTS cookie
# and console) and RELEASE_TMP=/tmp stay writable.
RUN chmod -R a-w /app && chmod a-w /usr/local/bin/symmetry-solo

USER 65532:65532
VOLUME ["/var/lib/symmetry"]
EXPOSE 4000
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=10s --timeout=5s --start-period=90s --retries=6 \
    CMD ["/usr/local/bin/symmetry-solo", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/symmetry-solo"]
CMD ["run"]
