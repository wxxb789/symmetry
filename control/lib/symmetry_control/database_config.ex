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
    Map.new(environment, fn
      {"PGPASSWORD", raw} -> {"PGPASSWORD", empty_to_nil(raw)}
      {name, raw} -> {name, blank_to_nil(raw)}
    end)
  end

  defp empty_to_nil(nil), do: nil
  defp empty_to_nil(""), do: nil
  defp empty_to_nil(value), do: value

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

    if info.fragment != nil do
      fail!("DATABASE_URL must not contain a fragment")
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
    case URI.new(url) do
      {:ok, info} -> info
      {:error, _reason} -> fail!("DATABASE_URL is malformed")
    end
  end

  # `URI.decode/1` passes an invalid escape through verbatim instead of raising.
  defp decode!(value) do
    if Regex.match?(~r/%(?![0-9A-Fa-f]{2})/, value),
      do: fail!("DATABASE_URL contains malformed percent encoding"),
      else: URI.decode(value)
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
            {extra, %{ssl | sslmode: query_value!(key, value)}, seen}

          "sslrootcert" ->
            {extra, %{ssl | sslrootcert: query_value!(key, value)}, seen}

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

  defp query_value!(key, value) do
    case String.trim(value) do
      "" -> fail!("DATABASE_URL query parameter #{key} must not be blank")
      trimmed -> trimmed
    end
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
        if decodable_certificate?(pem) do
          :ok
        else
          fail!("PGSSLROOTCERT does not contain any PEM-encoded X.509 certificates")
        end

      _ ->
        fail!("PGSSLROOTCERT is not a readable, non-empty PEM bundle")
    end
  end

  defp decodable_certificate?(pem) do
    pem
    |> :public_key.pem_decode()
    |> Enum.any?(fn
      {:Certificate, der, :not_encrypted} -> decodes_as_certificate?(der)
      _other -> false
    end)
  rescue
    _error -> false
  end

  defp decodes_as_certificate?(der) do
    case :public_key.pkix_decode_cert(der, :otp) do
      certificate when is_tuple(certificate) -> true
      _other -> false
    end
  rescue
    _error -> false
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
    secret_file!(path, "SYMMETRY_DB_TOKEN_FILE")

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
    authority_url = env["SYMMETRY_DB_AZURE_AUTHORITY_URL"]
    imds_url = env["SYMMETRY_DB_AZURE_IMDS_URL"]

    tenant_id =
      if federated_token_file,
        do: required!(env, "SYMMETRY_DB_AZURE_TENANT_ID", "Azure workload identity"),
        else: tenant_id

    if federated_token_file do
      required!(env, "SYMMETRY_DB_AZURE_CLIENT_ID", "Azure workload identity")

      if imds_url do
        fail!("SYMMETRY_DB_AZURE_IMDS_URL is only valid for Azure managed identity")
      end

      validate_azure_tenant!(tenant_id)
      secret_file!(federated_token_file, "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE")
    else
      if tenant_id do
        fail!(
          "SYMMETRY_DB_AZURE_TENANT_ID requires SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE " <>
            "for Azure workload identity"
        )
      end

      if authority_url do
        fail!(
          "SYMMETRY_DB_AZURE_AUTHORITY_URL requires SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE " <>
            "for Azure workload identity"
        )
      end
    end

    authority_url = authority_url || "https://login.microsoftonline.com"
    imds_url = imds_url || "http://169.254.169.254"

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

  defp validate_azure_tenant!(tenant_id) do
    if not Regex.match?(~r/^[A-Za-z0-9._-]+$/, tenant_id) do
      fail!("SYMMETRY_DB_AZURE_TENANT_ID contains unsupported characters")
    end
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
    case URI.new(url) do
      {:ok, info} ->
        valid_port = is_nil(info.port) or (is_integer(info.port) and info.port > 0 and info.port <= 65_535)

        if info.scheme not in ["http", "https"] or is_nil(info.host) or info.host == "" or
             not valid_port or info.fragment != nil do
          fail!("#{name} must be an http or https URL")
        end

      {:error, _reason} ->
        fail!("#{name} must be an http or https URL")
    end
  end

  defp secret_file!(path, name) do
    case File.read(path) do
      {:ok, contents} ->
        if String.trim(contents) == "" do
          fail!("#{name} is empty")
        else
          path
        end

      {:error, _reason} ->
        fail!("#{name} is not a readable file")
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

  defp tls_options(%{mode: :verify_ca, cacertfile: cacertfile, hostname: hostname}) do
    [
      verify: :verify_peer,
      cacertfile: cacertfile,
      server_name_indication: server_name_indication(hostname),
      customize_hostname_check: [match_fun: &accept_any_hostname?/2]
    ]
  end

  defp tls_options(%{mode: :verify_full, cacertfile: cacertfile, hostname: hostname}) do
    case ip_address(hostname) do
      {:ok, address} ->
        [
          verify: :verify_peer,
          cacertfile: cacertfile,
          server_name_indication: :disable,
          customize_hostname_check: [match_fun: &accept_any_hostname?/2],
          verify_fun: {&verify_ip_hostname/3, address}
        ]

      :error ->
        [
          verify: :verify_peer,
          cacertfile: cacertfile,
          server_name_indication: String.to_charlist(hostname),
          customize_hostname_check: [match_fun: :public_key.pkix_verify_hostname_match_fun(:https)]
        ]
    end
  end

  defp server_name_indication(hostname) do
    case ip_address(hostname) do
      {:ok, _address} -> :disable
      :error -> String.to_charlist(hostname)
    end
  end

  defp ip_address(hostname) do
    case :inet.parse_strict_address(String.to_charlist(hostname)) do
      {:ok, address} -> {:ok, address}
      {:error, _reason} -> :error
    end
  end

  defp accept_any_hostname?(_hostname, _pattern), do: true

  defp verify_ip_hostname(_cert, {:bad_cert, reason}, _address), do: {:fail, reason}
  defp verify_ip_hostname(_cert, {:extension, _extension}, address), do: {:unknown, address}
  defp verify_ip_hostname(_cert, :valid, address), do: {:valid, address}

  defp verify_ip_hostname(cert, :valid_peer, address) do
    if :public_key.pkix_verify_hostname(cert, ip: address) do
      {:valid, address}
    else
      {:fail, :hostname_check_failed}
    end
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
      {_, _, [%{tls: %{mode: mode}}]} -> mode_label(mode)
      _ -> infer_tls_label(Keyword.get(options, :ssl))
    end
  end

  defp infer_tls_label(nil), do: "disable"
  defp infer_tls_label(false), do: "disable"

  defp infer_tls_label(ssl) when is_list(ssl) do
    cond do
      ssl[:verify] == :verify_none -> "require"
      Keyword.has_key?(ssl, :verify_fun) -> "verify-full"
      ssl[:customize_hostname_check] == [match_fun: :public_key.pkix_verify_hostname_match_fun(:https)] -> "verify-full"
      Keyword.has_key?(ssl, :customize_hostname_check) -> "verify-ca"
      true -> "verify-full"
    end
  end

  defp mode_label(mode) do
    mode
    |> Atom.to_string()
    |> String.replace("_", "-")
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
