defmodule SymmetryControl.DatabaseConfig do
  @moduledoc false

  defmodule Error do
    @moduledoc false
    defexception [:message]
  end

  @tls_modes %{
    "disable" => :disable,
    "prefer" => :prefer,
    "require" => :require,
    "verify-ca" => :verify_ca,
    "verify-full" => :verify_full
  }

  @split_vars ["PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD"]
  @url_query_integers ["timeout", "pool_size", "idle_interval"]

  @providers %{
    "static" => :static,
    "token_file" => :token_file,
    "http" => :http,
    "azure" => :azure,
    "aws" => :aws,
    "gcp" => :gcp
  }

  @provider_vars %{
    token_file: ["SYMMETRY_DB_TOKEN_FILE"],
    http: ["SYMMETRY_DB_TOKEN_URL"],
    azure: [
      "SYMMETRY_DB_AZURE_TENANT_ID",
      "SYMMETRY_DB_AZURE_CLIENT_ID",
      "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE",
      "SYMMETRY_DB_AZURE_IMDS_URL",
      "SYMMETRY_DB_AZURE_AUTHORITY_URL"
    ],
    aws: ["AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION"],
    gcp: ["SYMMETRY_DB_GCP_METADATA_URL", "SYMMETRY_DB_GCP_SERVICE_ACCOUNT"]
  }

  @doc """
  Resolves production `SymmetryControl.Repo` options from an environment map.

  Raises `SymmetryControl.DatabaseConfig.Error` with a secret-free diagnostic when
  the environment is contradictory, malformed, or names an unreadable CA bundle.
  """
  @spec repo_options(map(), atom()) :: keyword()
  def repo_options(environment, config_env \\ :prod) when is_map(environment) do
    env = normalize(environment)
    connection = connection!(env)
    tls = tls!(connection, env, config_env)
    auth = auth!(connection, env)
    build(connection, tls, auth)
  end

  @doc """
  Returns a secret-free one-line summary of resolved Repo options for diagnostics.
  """
  @spec describe(keyword()) :: String.t()
  def describe(options) when is_list(options) do
    "host=#{option(options, :hostname)} port=#{option(options, :port)} database=#{option(options, :database)} " <>
      "tls=#{tls_label(options)} auth=#{auth_label(options)}"
  end

  defp normalize(environment) do
    Map.new(environment, fn {name, raw} -> {name, blank_to_nil(raw)} end)
  end

  defp blank_to_nil(nil), do: nil

  defp blank_to_nil(value) when is_binary(value) do
    case String.trim(value) do
      "" -> nil
      trimmed -> trimmed
    end
  end

  defp blank_to_nil(value), do: value

  defp connection!(env) do
    url = env["DATABASE_URL"]
    split = Enum.filter(@split_vars, &env[&1])

    cond do
      url && split != [] ->
        fail!(
          "DATABASE_URL cannot be combined with #{Enum.join(split, ", ")}; " <>
            "set exactly one PostgreSQL connection source"
        )

      url ->
        from_url!(url)

      split != [] ->
        from_split!(env)

      true ->
        fail!("set DATABASE_URL or the split PGHOST, PGDATABASE and PGUSER variables")
    end
  end

  defp from_url!(url) do
    info = parse_url!(url)

    if info.scheme not in ["postgres", "postgresql"] do
      fail!("DATABASE_URL must use the postgres or postgresql scheme")
    end

    if is_nil(info.host) or info.host == "" do
      fail!("DATABASE_URL must name a host")
    end

    if is_nil(info.path) or not Regex.match?(~r{^/[^/]+$}, info.path) do
      fail!("DATABASE_URL must name exactly one database in its path")
    end

    {username, password} = userinfo!(info.userinfo)

    if username in [nil, ""] do
      fail!("DATABASE_URL must include a username")
    end

    {extra, ssl} = query!(info.query)
    port = info.port || 5432

    if port < 1 or port > 65_535 do
      fail!("DATABASE_URL port must be an integer between 1 and 65535")
    end

    %{
      source: :url,
      hostname: info.host,
      port: port,
      database: decode!(String.trim_leading(info.path, "/")),
      username: username,
      password: password,
      extra: extra,
      sslmode: ssl.sslmode,
      sslrootcert: ssl.sslrootcert
    }
  end

  defp parse_url!(url) do
    URI.parse(url)
  rescue
    _error -> fail!("DATABASE_URL is malformed")
  end

  defp decode!(value) do
    URI.decode(value)
  rescue
    _error -> fail!("DATABASE_URL contains malformed percent encoding")
  end

  defp userinfo!(nil), do: {nil, nil}

  defp userinfo!(userinfo) do
    case String.split(userinfo, ":", parts: 2) do
      [user] -> {decode!(user), nil}
      [user, password] -> {decode!(user), decode!(password)}
    end
  end

  defp query!(nil), do: {[], %{sslmode: nil, sslrootcert: nil}}

  defp query!(query) do
    parse_query!(query)
  rescue
    _error in [ArgumentError] -> fail!("DATABASE_URL has a malformed query string")
  end

  defp parse_query!(query) do
    {extra, ssl, _seen} =
      query
      |> URI.query_decoder()
      |> Enum.reduce({[], %{sslmode: nil, sslrootcert: nil}, []}, fn {key, value}, {extra, ssl, seen} ->
        if key in seen do
          fail!("DATABASE_URL repeats the query parameter #{safe_key(key)}")
        end

        seen = [key | seen]

        case key do
          "sslmode" ->
            {extra, %{ssl | sslmode: value}, seen}

          "sslrootcert" ->
            {extra, %{ssl | sslrootcert: value}, seen}

          "ssl" ->
            fail!("DATABASE_URL must use the standard sslmode query parameter instead of ssl")

          key when key in @url_query_integers ->
            {[{String.to_atom(key), integer!(key, value)} | extra], ssl, seen}

          other ->
            fail!("DATABASE_URL has an unsupported query parameter: #{safe_key(other)}")
        end
      end)

    {Enum.reverse(extra), ssl}
  end

  defp integer!(key, value) do
    case Integer.parse(value) do
      {integer, ""} when integer > 0 -> integer
      _ -> fail!("DATABASE_URL query parameter #{key} must be a positive integer")
    end
  end

  defp safe_key(key) do
    if Regex.match?(~r/^[A-Za-z0-9_]+$/, key), do: key, else: "unrecognized"
  end

  defp from_split!(env) do
    missing = Enum.reject(["PGHOST", "PGDATABASE", "PGUSER"], &env[&1])

    if missing != [] do
      fail!("set #{Enum.join(missing, ", ")} for split PostgreSQL configuration")
    end

    %{
      source: :split,
      hostname: env["PGHOST"],
      port: split_port!(env["PGPORT"]),
      database: env["PGDATABASE"],
      username: env["PGUSER"],
      password: env["PGPASSWORD"],
      extra: [],
      sslmode: nil,
      sslrootcert: nil
    }
  end

  defp split_port!(nil), do: 5432

  defp split_port!(value) do
    case Integer.parse(value) do
      {port, ""} when port > 0 and port <= 65_535 -> port
      _ -> fail!("PGPORT must be an integer between 1 and 65535")
    end
  end

  defp tls!(connection, env, config_env) do
    env_mode = env["PGSSLMODE"]
    url_mode = connection.sslmode

    mode_name =
      cond do
        env_mode && url_mode && env_mode != url_mode ->
          fail!("PGSSLMODE and the DATABASE_URL sslmode disagree; set exactly one value")

        env_mode ->
          env_mode

        url_mode ->
          url_mode

        config_env == :prod ->
          "verify-full"

        true ->
          "disable"
      end

    mode = Map.get(@tls_modes, mode_name) || fail!(invalid_mode_message(mode_name))

    ca = ssl_rootcert!(connection, env)

    if mode in [:verify_ca, :verify_full] do
      if is_nil(ca) do
        fail!(
          "PGSSLMODE #{mode_name} requires PGSSLROOTCERT (or the DATABASE_URL sslrootcert query parameter) " <>
            "naming a readable PEM CA bundle"
        )
      end

      validate_pem_ca!(ca)
    end

    if ca && mode not in [:verify_ca, :verify_full] do
      fail!("PGSSLROOTCERT is only valid with PGSSLMODE verify-ca or verify-full")
    end

    %{mode: mode, cacertfile: ca, hostname: connection.hostname, port: connection.port}
  end

  defp validate_pem_ca!(path) do
    case File.read(path) do
      {:ok, pem} when byte_size(pem) > 0 ->
        if Enum.any?(:public_key.pem_decode(pem), &match?({:Certificate, _der, :not_encrypted}, &1)) do
          :ok
        else
          fail!("PGSSLROOTCERT does not contain any PEM-encoded X.509 certificates")
        end

      _ ->
        fail!("PGSSLROOTCERT is not a readable, non-empty PEM bundle")
    end
  end

  defp invalid_mode_message(mode_name) do
    "PGSSLMODE #{inspect(mode_name)} is invalid; use disable, prefer, require, verify-ca or verify-full"
  end

  defp ssl_rootcert!(connection, env) do
    env_ca = env["PGSSLROOTCERT"]
    url_ca = connection.sslrootcert

    cond do
      env_ca && url_ca && env_ca != url_ca ->
        fail!("PGSSLROOTCERT and the DATABASE_URL sslrootcert query parameter disagree; set exactly one value")

      env_ca ->
        env_ca

      url_ca ->
        url_ca

      true ->
        nil
    end
  end

  defp auth!(connection, env) do
    provider_name = env["SYMMETRY_DB_AUTH_PROVIDER"] || "static"
    provider = Map.get(@providers, provider_name) || fail!(invalid_provider_message(provider_name))

    for {other, variables} <- @provider_vars, other != provider, variable <- variables, env[variable] do
      fail!("#{variable} requires SYMMETRY_DB_AUTH_PROVIDER=#{Atom.to_string(other)}")
    end

    case provider do
      :static -> static!(connection)
      :token_file -> token_file!(connection, env)
      :http -> http!(connection, env)
      :azure -> azure!(connection, env)
      :aws -> aws!(connection, env)
      :gcp -> gcp!(connection, env)
    end
  end

  defp invalid_provider_message(provider_name) do
    "SYMMETRY_DB_AUTH_PROVIDER #{inspect(provider_name)} is invalid; " <>
      "use static, token_file, http, azure, aws or gcp"
  end

  defp static!(connection) do
    if connection.password in [nil, ""] do
      fail!(
        "a static database password is required; set the DATABASE_URL password or PGPASSWORD, " <>
          "or configure a dynamic SYMMETRY_DB_AUTH_PROVIDER"
      )
    end

    :static
  end

  defp token_file!(connection, env) do
    reject_url_password!(connection, "token_file")
    path = required!(env, "SYMMETRY_DB_TOKEN_FILE", "a PostgreSQL token file")

    case File.read(path) do
      {:ok, _token} -> :ok
      {:error, _reason} -> fail!("SYMMETRY_DB_TOKEN_FILE is not a readable file")
    end

    %{provider: :token_file, path: path}
  end

  defp http!(connection, env) do
    reject_url_password!(connection, "http")
    url = required!(env, "SYMMETRY_DB_TOKEN_URL", "a PostgreSQL token endpoint")
    validate_http_url!(url, "SYMMETRY_DB_TOKEN_URL")
    %{provider: :http, url: url}
  end

  defp azure!(connection, env) do
    reject_url_password!(connection, "azure")
    federated_token_file = env["SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE"]
    tenant_id = env["SYMMETRY_DB_AZURE_TENANT_ID"]
    client_id = env["SYMMETRY_DB_AZURE_CLIENT_ID"]

    if federated_token_file do
      required!(env, "SYMMETRY_DB_AZURE_TENANT_ID", "Azure workload identity")
      required!(env, "SYMMETRY_DB_AZURE_CLIENT_ID", "Azure workload identity")

      if not readable_file?(federated_token_file) do
        fail!("SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE is not a readable file")
      end
    end

    authority_url = env["SYMMETRY_DB_AZURE_AUTHORITY_URL"] || "https://login.microsoftonline.com"
    imds_url = env["SYMMETRY_DB_AZURE_IMDS_URL"] || "http://169.254.169.254"

    validate_http_url!(authority_url, "SYMMETRY_DB_AZURE_AUTHORITY_URL")
    validate_http_url!(imds_url, "SYMMETRY_DB_AZURE_IMDS_URL")

    %{
      provider: :azure,
      tenant_id: tenant_id,
      client_id: client_id,
      federated_token_file: federated_token_file,
      authority_url: authority_url,
      imds_url: imds_url
    }
  end

  defp aws!(connection, env) do
    reject_url_password!(connection, "aws")
    region = required!(env, "AWS_REGION", "AWS RDS IAM authentication")
    _access_key = required!(env, "AWS_ACCESS_KEY_ID", "AWS RDS IAM authentication")
    _secret_key = required!(env, "AWS_SECRET_ACCESS_KEY", "AWS RDS IAM authentication")
    %{provider: :aws, region: region}
  end

  defp gcp!(connection, env) do
    reject_url_password!(connection, "gcp")
    metadata_url = env["SYMMETRY_DB_GCP_METADATA_URL"] || "http://metadata.google.internal"
    service_account = env["SYMMETRY_DB_GCP_SERVICE_ACCOUNT"] || "default"

    validate_http_url!(metadata_url, "SYMMETRY_DB_GCP_METADATA_URL")

    if not Regex.match?(~r/^[A-Za-z0-9._@-]+$/, service_account) do
      fail!("SYMMETRY_DB_GCP_SERVICE_ACCOUNT contains unsupported characters")
    end

    %{provider: :gcp, metadata_url: metadata_url, service_account: service_account}
  end

  defp reject_url_password!(connection, provider) do
    if connection.password not in [nil, ""] do
      source = if connection.source == :split, do: "PGPASSWORD", else: "DATABASE_URL"

      fail!(
        "#{source} must not supply a static password when SYMMETRY_DB_AUTH_PROVIDER=#{provider}; " <>
          "the provider supplies the password"
      )
    end
  end

  defp required!(env, name, purpose) do
    env[name] || fail!("set #{name} to configure #{purpose}")
  end

  defp validate_http_url!(url, name) do
    info = URI.parse(url)

    if info.scheme not in ["http", "https"] or is_nil(info.host) or info.host == "" do
      fail!("#{name} must be an http or https URL")
    end
  end

  defp readable_file?(path) do
    case File.open(path, [:read]) do
      {:ok, device} ->
        File.close(device)
        true

      {:error, _reason} ->
        false
    end
  end

  defp build(connection, tls, auth) do
    options = [
      hostname: connection.hostname,
      port: connection.port,
      database: connection.database,
      username: connection.username,
      show_sensitive_data_on_connection_error: false
    ]

    options = connection.extra ++ options
    options = if auth == :static, do: [{:password, connection.password} | options], else: options

    options =
      case tls_options(tls) do
        nil -> options
        ssl_options -> [{:ssl, ssl_options} | options]
      end

    case configure(tls, auth) do
      nil -> options
      configure -> [{:configure, configure} | options]
    end
  end

  defp tls_options(%{mode: :disable}), do: nil
  defp tls_options(%{mode: mode}) when mode in [:prefer, :require], do: [verify: :verify_none]

  defp tls_options(%{mode: :verify_ca, cacertfile: cacertfile}) do
    [verify: :verify_peer, cacertfile: cacertfile, server_name_indication: :disable]
  end

  defp tls_options(%{mode: :verify_full, cacertfile: cacertfile, hostname: hostname}) do
    [
      verify: :verify_peer,
      cacertfile: cacertfile,
      server_name_indication: String.to_charlist(hostname),
      customize_hostname_check: [match_fun: :public_key.pkix_verify_hostname_match_fun(:https)]
    ]
  end

  defp configure(%{mode: :prefer} = tls, auth) do
    {SymmetryControl.DatabaseConnection, :configure, [%{tls: tls, auth: auth}]}
  end

  defp configure(_tls, :static), do: nil

  defp configure(tls, auth) do
    {SymmetryControl.DatabaseConnection, :configure, [%{tls: tls, auth: auth}]}
  end

  defp tls_label(options) do
    case Keyword.get(options, :configure) do
      {_, _, [%{tls: %{mode: mode}}]} -> Atom.to_string(mode)
      _ -> infer_tls_label(Keyword.get(options, :ssl))
    end
  end

  defp infer_tls_label(nil), do: "disable"
  defp infer_tls_label(false), do: "disable"

  defp infer_tls_label(ssl) when is_list(ssl) do
    cond do
      ssl[:server_name_indication] == :disable -> "verify_ca"
      Keyword.has_key?(ssl, :customize_hostname_check) -> "verify_full"
      ssl[:verify] == :verify_none -> "require"
      true -> "verify_full"
    end
  end

  defp auth_label(options) do
    case Keyword.get(options, :configure) do
      {_, _, [%{auth: :static}]} -> "static"
      {_, _, [%{auth: %{provider: provider}}]} -> Atom.to_string(provider)
      _ -> "static"
    end
  end

  defp option(options, key), do: Keyword.get(options, key, "-")

  defp fail!(message), do: raise(Error, message: message)
end
