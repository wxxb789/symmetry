defmodule SymmetryControl.DatabaseAuth.Aws do
  @moduledoc false
  @behaviour SymmetryControl.DatabaseAuth.Provider

  alias SymmetryControl.DatabaseAuth
  alias SymmetryControl.DatabaseAuth.AwsSigV4

  @expires_seconds 900
  @rds_service "rds-db"

  @impl true
  def fetch(%{region: region} = auth, connection) when is_binary(region) and region != "" do
    with {:ok, hostname} <- connection_field(connection, :hostname),
         {:ok, username} <- connection_field(connection, :username),
         {:ok, port} <- connection_port(connection),
         {:ok, credentials} <- credentials(auth) do
      now_ms = DatabaseAuth.now(auth)
      host = hostname <> ":" <> Integer.to_string(port)

      query =
        AwsSigV4.presign(%{
          host: host,
          path: "/",
          query: [{"Action", "connect"}, {"DBUser", username}],
          service: @rds_service,
          region: region,
          access_key_id: credentials.access_key_id,
          secret_access_key: credentials.secret_access_key,
          session_token: credentials.session_token,
          datetime: DateTime.from_unix!(div(now_ms, 1_000)),
          expires: @expires_seconds
        })

      {:ok, %{token: "https://" <> host <> "/?" <> query, expires_at: now_ms + @expires_seconds * 1_000}}
    end
  end

  def fetch(_auth, _connection), do: {:error, "AWS RDS IAM region is not configured"}

  @spec connection_field(keyword(), atom()) :: {:ok, binary()} | {:error, String.t()}
  defp connection_field(connection, key) do
    case Keyword.get(connection, key) do
      value when is_binary(value) and value != "" ->
        {:ok, value}

      _other ->
        {:error, "AWS RDS IAM authentication needs a resolved database #{key}"}
    end
  end

  @spec connection_port(keyword()) :: {:ok, pos_integer()} | {:error, String.t()}
  defp connection_port(connection) do
    case Keyword.get(connection, :port, 5432) do
      port when is_integer(port) and port > 0 -> {:ok, port}
      _other -> {:error, "AWS RDS IAM authentication needs a resolved database port"}
    end
  end

  @spec credentials(map()) ::
          {:ok, %{access_key_id: binary(), secret_access_key: binary(), session_token: binary() | nil}}
          | {:error, String.t()}
  defp credentials(auth) do
    access_key_id = credential(auth, :access_key_id, "AWS_ACCESS_KEY_ID")
    secret_access_key = credential(auth, :secret_access_key, "AWS_SECRET_ACCESS_KEY")
    session_token = credential(auth, :session_token, "AWS_SESSION_TOKEN")

    if is_binary(access_key_id) and is_binary(secret_access_key) do
      {:ok,
       %{
         access_key_id: access_key_id,
         secret_access_key: secret_access_key,
         session_token: session_token
       }}
    else
      {:error, "AWS RDS IAM credentials are not configured (set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY)"}
    end
  end

  @spec credential(map(), atom(), String.t()) :: binary() | nil
  defp credential(auth, key, environment_name) do
    case Map.get(auth, key) do
      value when is_binary(value) and value != "" -> value
      _other -> System.get_env(environment_name)
    end
  end
end
