defmodule SymmetryControl.DatabaseAuth.Error do
  @moduledoc false
  defexception [:message]
end

defmodule SymmetryControl.DatabaseAuth do
  @moduledoc false

  alias SymmetryControl.DatabaseAuth.Error

  @default_margin_ms 300_000
  @aws_credential_vars [
    access_key_id: "AWS_ACCESS_KEY_ID",
    secret_access_key: "AWS_SECRET_ACCESS_KEY",
    session_token: "AWS_SESSION_TOKEN"
  ]
  @providers %{
    token_file: SymmetryControl.DatabaseAuth.TokenFile,
    http: SymmetryControl.DatabaseAuth.Http,
    azure: SymmetryControl.DatabaseAuth.Azure,
    aws: SymmetryControl.DatabaseAuth.Aws,
    gcp: SymmetryControl.DatabaseAuth.Gcp
  }

  @doc """
  Resolves the password for one connection attempt from the configured provider.

  Static authentication leaves the Repo options untouched. Dynamic providers cache
  tokens until shortly before expiry and fetch a fresh token afterwards, so pool churn
  and reconnects never reuse an expired credential.
  """
  @spec apply_auth(keyword(), :static | map()) :: keyword() | {:error, Exception.t()}
  def apply_auth(options, :static), do: options

  def apply_auth(options, %{provider: provider} = auth) do
    case token(provider, auth, options) do
      {:ok, token} -> Keyword.put(options, :password, token)
      {:error, message} -> {:error, %Error{message: message}}
    end
  end

  @doc false
  @spec token(atom(), map(), keyword()) :: {:ok, binary()} | {:error, String.t()}
  def token(provider, auth, options) do
    module = Map.get(@providers, provider) || raise ArgumentError, "unknown database auth provider"

    key = cache_key(auth, options)

    case cached(key, auth, now(auth)) do
      {:ok, token} ->
        {:ok, token}

      :miss ->
        locked_fetch(module, auth, options, key)
    end
  end

  defp locked_fetch(module, auth, options, key) do
    case :global.trans(
           {{__MODULE__, node(), key}, self()},
           fn ->
             case cached(key, auth, now(auth)) do
               {:ok, token} ->
                 {:ok, token}

               :miss ->
                 with {:ok, %{token: token, expires_at: expires_at}} <- module.fetch(auth, options) do
                   cache(key, token, expires_at, now(auth))
                   {:ok, token}
                 end
             end
           end,
           [node()],
           10
         ) do
      :aborted -> {:error, "database token cache lock timed out"}
      result -> result
    end
  end

  @doc false
  @spec jwt_expiry_ms(binary()) :: integer() | nil
  def jwt_expiry_ms(token) when is_binary(token) do
    with [_, payload, _] <- String.split(token, "."),
         {:ok, decoded} <- Base.url_decode64(payload, padding: false),
         {:ok, %{"exp" => exp}} when is_integer(exp) <- Jason.decode(decoded) do
      exp * 1_000
    else
      _other -> nil
    end
  end

  @doc false
  @spec now(map()) :: integer()
  def now(auth) do
    case Map.get(auth, :clock) do
      clock when is_function(clock, 0) ->
        case clock.() do
          milliseconds when is_integer(milliseconds) -> milliseconds
          _other -> System.system_time(:millisecond)
        end

      _other ->
        System.system_time(:millisecond)
    end
  end

  @doc false
  @spec refresh_margin_ms(map()) :: non_neg_integer()
  def refresh_margin_ms(auth) do
    case Map.get(auth, :refresh_margin_ms, @default_margin_ms) do
      margin when is_integer(margin) and margin >= 0 -> margin
      _other -> @default_margin_ms
    end
  end

  defp cached(key, auth, now) do
    case lookup(key) do
      [{^key, token, expires_at}] when is_integer(expires_at) ->
        if now < expires_at - refresh_margin_ms(auth), do: {:ok, token}, else: :miss

      _other ->
        :miss
    end
  end

  defp cache(key, token, expires_at, now) do
    if is_integer(expires_at) and expires_at > now do
      store(key, token, expires_at)
    end

    :ok
  end

  defp cache_key(%{provider: :aws} = auth, options) do
    {base_cache_key(auth, options), aws_credentials_digest(auth)}
  end

  defp cache_key(auth, options), do: base_cache_key(auth, options)

  defp base_cache_key(auth, options) do
    auth = Map.drop(auth, [:clock, :refresh_margin_ms, :access_key_id, :secret_access_key, :session_token])

    {auth, Keyword.get(options, :hostname), Keyword.get(options, :port), Keyword.get(options, :username)}
  end

  defp aws_credentials_digest(auth) do
    credentials =
      Enum.map(@aws_credential_vars, fn {key, environment_name} ->
        case Map.get(auth, key) do
          value when is_binary(value) and value != "" -> value
          _other -> System.get_env(environment_name) || ""
        end
      end)

    :sha256 |> :crypto.hash(Enum.join(credentials, <<0>>)) |> Base.encode16(case: :lower)
  end

  defp lookup(key) do
    :ets.lookup(table(), key)
  rescue
    ArgumentError -> []
  end

  defp store(key, token, expires_at) do
    :ets.insert(table(), {key, token, expires_at})
  rescue
    ArgumentError -> :ok
  end

  defp table do
    SymmetryControl.DatabaseAuth.Cache.ensure_table()
  end
end
