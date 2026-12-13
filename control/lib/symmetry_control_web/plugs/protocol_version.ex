defmodule SymmetryControlWeb.Plugs.ProtocolVersion do
  @moduledoc """
  Explicit protocol_version handshake for every v2 HTTP request.

  A request that carries `X-Symmetry-Protocol-Version` is accepted only for the
  exact compiled protocol version: there is no multi-version projection, so a
  mismatch is rejected as `422 protocol_version_mismatch` instead of being served a
  shape the caller cannot parse. Requests without the header keep working for
  same-origin browser traffic, which the SPA pins from the generated contract.
  """

  @behaviour Plug

  import Plug.Conn

  alias SymmetryControl.Contracts

  @header "x-symmetry-protocol-version"

  @impl true
  def init(opts), do: opts

  @impl true
  def call(conn, _opts) do
    case get_req_header(conn, @header) do
      [] ->
        conn

      [version] ->
        if version == Contracts.protocol_version(), do: conn, else: reject(conn, version)

      versions ->
        reject(conn, Enum.join(versions, ","))
    end
  end

  defp reject(conn, version) do
    conn
    |> put_status(:unprocessable_entity)
    |> Phoenix.Controller.json(%{
      "error" => "protocol_version_mismatch",
      "retry" => "never",
      "context" => %{"expected" => Contracts.protocol_version(), "received" => version}
    })
    |> halt()
  end
end
