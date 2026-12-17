defmodule SymmetryControlWeb.Plugs.ProtocolOperation do
  @moduledoc """
  Resolves the routed request to its compiled protocol operation and rejects malformed
  declared path parameters before any controller or domain code observes them.
  """

  @behaviour Plug

  import Plug.Conn

  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  @impl true
  def init(opts), do: opts

  @impl true
  def call(conn, _opts) do
    case Protocol.operation(conn) do
      {:ok, operation} ->
        case Protocol.validate_path_params(operation, conn.path_params) do
          :ok ->
            case Protocol.validate_query_params(operation, conn.query_params) do
              :ok ->
                put_private(conn, :protocol_operation, operation)

              {:error, :invalid_param, context} ->
                WireErrors.error(conn, :invalid_param, status: 400, context: context)
            end

          {:error, :invalid_param, context} ->
            WireErrors.error(conn, :invalid_param, context: context)
        end

      :error ->
        conn
    end
  end
end
