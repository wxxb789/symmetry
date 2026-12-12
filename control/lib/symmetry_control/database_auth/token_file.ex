defmodule SymmetryControl.DatabaseAuth.TokenFile do
  @moduledoc false
  @behaviour SymmetryControl.DatabaseAuth.Provider

  alias SymmetryControl.DatabaseAuth

  @impl true
  def fetch(%{path: path}, _connection) when is_binary(path) do
    case File.read(path) do
      {:ok, raw} ->
        case String.trim(raw) do
          "" -> {:error, "database token file is empty"}
          token -> {:ok, %{token: token, expires_at: DatabaseAuth.jwt_expiry_ms(token)}}
        end

      {:error, _reason} ->
        {:error, "database token file is unreadable"}
    end
  end

  def fetch(_auth, _connection), do: {:error, "database token file is not configured"}
end
