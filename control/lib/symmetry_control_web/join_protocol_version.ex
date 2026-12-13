defmodule SymmetryControlWeb.JoinProtocolVersion do
  @moduledoc """
  The WebSocket `phx_join` half of the protocol_version handshake.

  A join that names a `protocol_version` is accepted only for the exact compiled version,
  mirroring the HTTP header plug, so a mismatched client cannot join a Channel and receive
  frames it cannot decode. A join without the key keeps working for same-origin clients
  that pin the version from the generated contract.
  """

  alias SymmetryControl.Contracts

  @spec check(map()) :: :ok | {:error, map()}
  def check(payload) when is_map(payload) do
    case Map.get(payload, "protocol_version") do
      nil ->
        :ok

      version ->
        if version == Contracts.protocol_version(), do: :ok, else: {:error, mismatch(version)}
    end
  end

  def check(_payload), do: :ok

  defp mismatch(received) do
    %{
      error: "protocol_version_mismatch",
      retry: "never",
      context: %{expected: Contracts.protocol_version(), received: describe(received)}
    }
  end

  defp describe(received) when is_binary(received), do: received
  defp describe(received), do: inspect(received, limit: 8)
end
