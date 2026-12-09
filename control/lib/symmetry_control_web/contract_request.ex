defmodule SymmetryControlWeb.ContractRequest do
  @moduledoc false

  import Plug.Conn

  alias SymmetryControl.Contracts
  alias SymmetryControl.Settings

  def decode(conn, schema) do
    Contracts.decode(schema, conn.assigns[:raw_body] || "", Settings.contracts_dir())
  end

  def malformed(conn, code, message) do
    conn
    |> put_status(:bad_request)
    |> Phoenix.Controller.json(%{
      "error" => "malformed_wire_json",
      "code" => Atom.to_string(code),
      "detail" => message
    })
    |> halt()
  end
end
