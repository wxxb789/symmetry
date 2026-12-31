defmodule SymmetryControlWeb.Plugs.ProtocolVersion do
  @moduledoc """
  Explicit protocol_version handshake for every v2 HTTP request.

  A request that carries `X-Symmetry-Protocol-Version` is accepted only for the
  exact compiled protocol version: there is no multi-version projection, so a
  mismatch fails closed with the catalogued `protocol_version_mismatch` envelope.
  A request without the header is rejected for every operation the manifest marks
  `protocol_version_required`; health, webhook and portal shell operations accept it.
  """

  @behaviour Plug

  import Plug.Conn

  alias SymmetryControl.Contracts
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  @header "x-symmetry-protocol-version"

  @impl true
  def init(opts), do: opts

  @impl true
  def call(conn, _opts) do
    case get_req_header(conn, @header) do
      [] ->
        if version_required?(conn), do: reject(conn, "missing"), else: conn

      [version] ->
        if version == Contracts.protocol_version(), do: conn, else: reject(conn, version)

      versions ->
        reject(conn, Enum.join(versions, ","))
    end
  end

  defp version_required?(conn) do
    case Protocol.operation(conn) do
      {:ok, %{"protocol_version_required" => true}} -> true
      _ -> false
    end
  end

  defp reject(conn, version) do
    WireErrors.error(conn, :protocol_version_mismatch,
      status: 422,
      context: %{expected: Contracts.protocol_version(), received: version}
    )
  end
end
