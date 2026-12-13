defmodule SymmetryControlWeb.WebhookController do
  @moduledoc false

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Webhooks
  alias SymmetryControlWeb.WireErrors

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

  defp respond(conn, {:ok, result}) do
    conn |> put_status(:accepted) |> json(stringify(result))
  end

  defp respond(conn, {:error, {:oban_insert_failed, reason}}) do
    WireErrors.error(conn, :enqueue_failed, context: %{code: error_detail(reason)})
  end

  defp respond(conn, {:error, reason}) when is_atom(reason) do
    WireErrors.error(conn, reason, status: webhook_status(reason))
  end

  defp respond(conn, {:error, _reason}) do
    WireErrors.error(conn, :rejected, status: 400)
  end

  defp webhook_status(:invalid_signature), do: 401
  defp webhook_status(:https_required), do: 426
  defp webhook_status(:unknown_subscription), do: 404
  defp webhook_status(:repository_mismatch), do: 403
  defp webhook_status(:payload_too_large), do: 413
  defp webhook_status(_reason), do: 400

  defp error_detail(:invalid_signature), do: "invalid_signature"
  defp error_detail(:https_required), do: "https_required"
  defp error_detail(:unknown_subscription), do: "unknown_subscription"
  defp error_detail(:repository_mismatch), do: "repository_mismatch"
  defp error_detail(:payload_too_large), do: "payload_too_large"
  defp error_detail(_reason), do: "enqueue_failed"

  defp stringify(result) do
    Map.new(result, fn {key, value} -> {Atom.to_string(key), value} end)
  end
end
