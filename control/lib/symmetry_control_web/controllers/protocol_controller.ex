defmodule SymmetryControlWeb.ProtocolController do
  use SymmetryControlWeb, :controller

  def retired(conn, _params) do
    conn
    |> put_status(:gone)
    |> json(%{"error" => "protocol_retired"})
  end
end
