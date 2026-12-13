defmodule SymmetryControlWeb.PrReviewController do
  @moduledoc false

  use SymmetryControlWeb, :controller

  alias SymmetryControl.PrReview
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def pending(conn, params) do
    limit =
      case Integer.parse(to_string(Map.get(params, "limit", "20"))) do
        {n, ""} when n >= 1 and n <= 100 -> n
        _other -> 20
      end

    prefer =
      case Map.get(params, "prefer") do
        p when p in ["fresh", "readback"] -> p
        _other -> nil
      end

    opts = if prefer, do: [limit: limit, prefer: prefer], else: [limit: limit]

    case PrReview.list_pending_for_poster(conn.assigns.credential, opts) do
      {:ok, requests} ->
        conn |> put_status(:ok) |> json(%{"requests" => requests})

      {:error, reason} ->
        WireErrors.error(conn, reason)
    end
  end

  def admit(conn, %{"request_id" => request_id}) do
    case PrReview.admit(request_id, conn.assigns.credential) do
      {:ok, submission, _outcome} ->
        conn
        |> put_status(:ok)
        |> json(submission)

      {:error, reason} ->
        WireErrors.error(conn, reason)
    end
  end

  def receipt(conn, %{"action_key" => action_key}) do
    case Protocol.decode(conn) do
      {:ok, %{"action_key" => ^action_key} = body} ->
        case PrReview.record_receipt(action_key, conn.assigns.credential, body) do
          {:ok, receipt} -> conn |> put_status(:ok) |> json(receipt)
          {:error, reason} -> WireErrors.error(conn, reason)
        end

      {:ok, _other} ->
        WireErrors.error(conn, :action_key_mismatch, status: 400)

      {:error, code, message} ->
        malformed(conn, code, message)
    end
  end

  defp malformed(conn, code, message) do
    WireErrors.error(conn, Protocol.malformed_code(code),
      status: 400,
      context: %{class: to_string(code)},
      detail: message
    )
  end
end
