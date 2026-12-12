# Managed PostgreSQL root CA bundle

`compose.production.yaml` mounts this directory read-only at
`/etc/symmetry/postgres-ca` inside `control` and `control-migrate`. Place the
root CA bundle published by the managed PostgreSQL provider here (for example
Azure Database for PostgreSQL, AWS RDS, Google Cloud SQL, Alibaba Cloud ApsaraDB
RDS, or Snowflake Postgres), then set `PGSSLROOTCERT` in `.env.production` to the
container path of that file.

The directory is empty by default so the checkout stays free of vendored cloud
certificates. `PGSSLMODE=verify-ca` and `verify-full` refuse to start when the
configured bundle is missing or unreadable.
