defmodule SymmetryControl.Accounts.Token do
  @moduledoc """
  Random credential minting and one-way storage.

  Raw tokens exist only in the response that mints them; Control stores SHA-256
  digests so a database disclosure cannot replay an active credential.
  """

  @spec random(String.t(), pos_integer()) :: String.t()
  def random(prefix, bytes \\ 32) when is_binary(prefix) do
    prefix <> Base.url_encode64(:crypto.strong_rand_bytes(bytes), padding: false)
  end

  @spec hash(String.t()) :: binary()
  def hash(token) when is_binary(token), do: :crypto.hash(:sha256, token)

  @spec csrf_token(String.t()) :: String.t()
  def csrf_token(session_token) when is_binary(session_token) do
    :hmac
    |> :crypto.mac(:sha256, SymmetryControl.Settings.secret_key_base(), session_token)
    |> Base.url_encode64(padding: false)
  end

  @spec secure_compare(binary(), binary()) :: boolean()
  def secure_compare(left, right) when is_binary(left) and is_binary(right), do: Plug.Crypto.secure_compare(left, right)
end
