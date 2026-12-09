defmodule SymmetryControlWeb.ContractRequest do
  @moduledoc false

  import Plug.Conn

  alias SymmetryControl.Contracts
  alias SymmetryControl.Settings

  def decode(conn, schema) do
    Contracts.decode(schema, conn.assigns[:raw_body] || "", Settings.contracts_dir())
  end

  def decode_map(conn) do
    body = conn.assigns[:raw_body] || ""

    with :ok <- Contracts.RawJson.scan(body),
         {:ok, payload} when is_map(payload) <- Jason.decode(body) do
      {:ok, payload}
    else
      {:error, {code, message}} -> {:error, code, message}
      {:error, %Jason.DecodeError{} = error} -> {:error, :invalid_json, Exception.message(error)}
      {:ok, _not_map} -> {:error, :invalid_json, "body must be a JSON object"}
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
