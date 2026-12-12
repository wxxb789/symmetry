defmodule SymmetryControl.DatabaseAuth.Error do
  @moduledoc false
  defexception [:message]
end

defmodule SymmetryControl.DatabaseAuth do
  @moduledoc false

  alias SymmetryControl.DatabaseAuth.Error

  @table :symmetry_database_auth_cache
  @default_margin_ms 300_000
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

    now = now(auth)
    key = cache_key(auth, options)

    case cached(key, auth, now) do
      {:ok, token} ->
        {:ok, token}

      :miss ->
        :global.trans({__MODULE__, key}, fn ->
          case cached(key, auth, now) do
            {:ok, token} ->
              {:ok, token}

            :miss ->
              with {:ok, %{token: token, expires_at: expires_at}} <- module.fetch(auth, options) do
                cache(key, token, expires_at, now)
                {:ok, token}
              end
          end
        end)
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
    if is_integer(expires_at) do
      store(key, token, max(expires_at, now))
    end

    :ok
  end

  defp cache_key(auth, options) do
    {Map.drop(auth, [:clock, :refresh_margin_ms]), Keyword.get(options, :hostname), Keyword.get(options, :port),
     Keyword.get(options, :username)}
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
    if :ets.whereis(@table) == :undefined do
      try do
        :ets.new(@table, [:named_table, :public, :set, read_concurrency: true, write_concurrency: true])
      rescue
        ArgumentError -> @table
      end
    else
      @table
    end
  end
end
