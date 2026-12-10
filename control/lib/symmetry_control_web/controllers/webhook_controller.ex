defmodule SymmetryControlWeb.WebhookController do
  @moduledoc false

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Webhooks

  def github(conn, _params), do: respond(conn, Webhooks.ingest(:github, raw_body(conn), conn.req_headers))

  def azure_devops(conn, _params) do
    opts = [scheme: conn.scheme, remote_ip: conn.remote_ip]
    respond(conn, Webhooks.ingest(:azure_devops, raw_body(conn), conn.req_headers, opts))
  end

  defp raw_body(conn), do: conn.assigns[:raw_body] || ""

  defp respond(conn, {:ok, %{status: :accepted} = result}) do
    conn |> put_status(:accepted) |> json(stringify(result))
  end

  defp respond(conn, {:ok, %{status: :duplicate} = result}) do
    conn |> put_status(:ok) |> json(Map.put(stringify(result), "duplicate", true))
  end

  defp respond(conn, {:ok, %{status: :ignored} = result}) do
    conn |> put_status(:accepted) |> json(stringify(result))
  end

  defp respond(conn, {:error, reason}) do
    status =
      case reason do
        :invalid_signature -> :unauthorized
        :https_required -> :upgrade_required
        :unknown_subscription -> :not_found
        :repository_mismatch -> :forbidden
        :payload_too_large -> :request_entity_too_large
        {:oban_insert_failed, _reason} -> :internal_server_error
        _other -> :bad_request
      end

    conn
    |> put_status(status)
    |> json(%{"error" => error_code(reason)})
  end

  defp error_code({:oban_insert_failed, _reason}), do: "enqueue_failed"
  defp error_code(reason) when is_atom(reason), do: Atom.to_string(reason)
  defp error_code(_reason), do: "rejected"

  defp stringify(result) do
    Map.new(result, fn {key, value} -> {Atom.to_string(key), value} end)
  end
end
