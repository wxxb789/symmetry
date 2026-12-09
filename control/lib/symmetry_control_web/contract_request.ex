defmodule SymmetryControlWeb.ContractRequest do
  @moduledoc false

  import Plug.Conn

  alias SymmetryControl.Contracts
  alias SymmetryControl.Settings

  def decode(conn, schema) do
    body = conn.assigns[:raw_body] || ""

    case Contracts.decode(schema, body, Settings.contracts_dir()) do
      {:ok, data} -> {:ok, data}
      {:error, code, message} -> {:error, code, message}
    end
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
