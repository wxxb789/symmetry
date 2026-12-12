package main

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// databaseSettings are owned by the supervisor; an operator value would either be silently
// overridden or make runtime.exs refuse to boot, so both are rejected before PostgreSQL starts.
var databaseSettings = []string{
	"DATABASE_URL",
	"PGHOST",
	"PGPORT",
	"PGDATABASE",
	"PGUSER",
	"PGPASSWORD",
	"PGSSLMODE",
	"PGSSLROOTCERT",
	"PGPASSFILE",
	"PGSERVICE",
	"PGSERVICEFILE",
	"SYMMETRY_DB_AUTH_PROVIDER",
	"SYMMETRY_DB_TOKEN_FILE",
	"SYMMETRY_DB_TOKEN_URL",
	"SYMMETRY_DB_AZURE_TENANT_ID",
	"SYMMETRY_DB_AZURE_CLIENT_ID",
	"SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE",
	"SYMMETRY_DB_AZURE_IMDS_URL",
	"SYMMETRY_DB_AZURE_AUTHORITY_URL",
	"AWS_ACCESS_KEY_ID",
	"AWS_SECRET_ACCESS_KEY",
	"AWS_SESSION_TOKEN",
	"AWS_REGION",
	"SYMMETRY_DB_GCP_METADATA_URL",
	"SYMMETRY_DB_GCP_SERVICE_ACCOUNT",
}

type config struct {
	VolumeRoot string
	PGDataDir  string
	SocketDir  string
	Port       string
}

func loadConfig(env map[string]string) (config, error) {
	for _, name := range databaseSettings {
		if strings.TrimSpace(env[name]) != "" {
			return config{}, fmt.Errorf(
				"%s must stay unset: symmetry-solo owns its bundled PostgreSQL %s and supplies the connection itself",
				name, pgMajor,
			)
		}
	}
	port := strings.TrimSpace(env["PORT"])
	if port == "" {
		port = "4000"
	}
	if _, err := parsePort(port); err != nil {
		return config{}, err
	}
	return config{
		VolumeRoot: volumeRoot,
		PGDataDir:  filepath.Join(volumeRoot, "pgdata", pgMajor),
		SocketDir:  filepath.Join(volumeRoot, "run"),
		Port:       port,
	}, nil
}

func envMap(environ []string) map[string]string {
	values := make(map[string]string, len(environ))
	for _, entry := range environ {
		name, value, found := strings.Cut(entry, "=")
		if found {
			values[name] = value
		}
	}
	return values
}

func parsePort(value string) (int, error) {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("PORT %q is not an integer between 1 and 65535", value)
	}
	return port, nil
}
