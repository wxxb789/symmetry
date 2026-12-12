defmodule SymmetryControl.DatabaseAuth.TokenResponse do
  @moduledoc false

  alias SymmetryControl.DatabaseAuth

  @token_keys ["access_token", "token"]

  @doc """
  Extracts a bearer token and its absolute expiry (milliseconds) from a token endpoint
  JSON object. Only the token fields and the expiry hints are read; response bodies are
  never included in error messages.
  """
  @spec parse(map(), integer()) ::
          {:ok, %{token: binary(), expires_at: integer() | nil}} | {:error, String.t()}
  def parse(body, now) when is_map(body) do
    with {:ok, token} <- token(body),
         {:ok, expires_at} <- expiry(body, now) do
      {:ok, %{token: token, expires_at: expires_at}}
    end
  end

  def parse(_body, _now), do: {:error, "token endpoint response is not a JSON object"}

  defp token(body) do
    case Enum.find_value(@token_keys, fn key -> body[key] end) do
      token when is_binary(token) and token != "" -> {:ok, token}
      _other -> {:error, "token endpoint response has no bearer token"}
    end
  end

  defp expiry(body, now) do
    cond do
      Map.has_key?(body, "expires_in") -> relative_expiry(body["expires_in"], now)
      Map.has_key?(body, "expires_on") -> absolute_expiry(body["expires_on"])
      true -> {:ok, DatabaseAuth.jwt_expiry_ms(Map.get(body, "access_token") || Map.get(body, "token"))}
    end
  end

  defp relative_expiry(seconds, now) when is_integer(seconds) and seconds > 0, do: {:ok, now + seconds * 1_000}

  defp relative_expiry(seconds, now) when is_binary(seconds) do
    case Integer.parse(seconds) do
      {value, ""} when value > 0 -> {:ok, now + value * 1_000}
      _other -> {:error, "token endpoint expires_in is not a positive integer"}
    end
  end

  defp relative_expiry(_seconds, _now), do: {:error, "token endpoint expires_in is not a positive integer"}

  defp absolute_expiry(seconds) when is_integer(seconds) and seconds > 0, do: {:ok, seconds * 1_000}

  defp absolute_expiry(seconds) when is_binary(seconds) do
    case Integer.parse(seconds) do
      {value, ""} when value > 0 -> {:ok, value * 1_000}
      _other -> {:error, "token endpoint expires_on is not a positive integer"}
    end
  end

  defp absolute_expiry(_seconds), do: {:error, "token endpoint expires_on is not a positive integer"}
end
